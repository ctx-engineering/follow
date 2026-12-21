package follow

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const managedCommandProtocol = "managed-argv-v1"
const managedCommandLimit = 4096

// A worker re-polls the recorder immediately after every poll or return. When it
// has not polled for this long it is parked, killed or starved, and admitting a
// command would record a start that nothing can ever deliver.
const managedPollGrace = 30 * time.Second

// The recorder holds each poll for 10 s; the client waits much longer so a
// starved host does not turn a slow answer into a failed worker.
const managedPollTimeout = 30 * time.Second

type managedRequest struct {
	ID         string                 `json:"request_id,omitempty"`
	Argv       []string               `json:"argv,omitempty"`
	Cwd        string                 `json:"cwd,omitempty"`
	Status     int                    `json:"status,omitempty"`
	Repository *RepositoryObservation `json:"repository,omitempty"`
}
type ManagedExecution struct {
	SessionID    string     `json:"session_id"`
	ShellID      string     `json:"shell_id"`
	Shell        string     `json:"shell"`
	RequestID    string     `json:"request_id"`
	CommandID    int64      `json:"command_id"`
	State        string     `json:"state"`
	Argv         []string   `json:"argv"`
	Cwd          string     `json:"cwd"`
	ReturnedCwd  string     `json:"returned_cwd,omitempty"`
	Submitted    time.Time  `json:"submitted_at"`
	Returned     *time.Time `json:"returned_at,omitempty"`
	ExitStatus   *int       `json:"exit_status,omitempty"`
	WaitTimedOut bool       `json:"wait_timed_out,omitempty"`
	Reason       string     `json:"reason,omitempty"`
}
type managedRecorder struct {
	ready, delivered bool
	polled           time.Time
	pending          string
	cwd              string
	repository       *RepositoryObservation
	results          map[string]ManagedExecution
}

// live reports that a worker is waiting for work. Callers hold the writer mutex.
func (m *managedRecorder) live() bool {
	return m.ready && now().Sub(m.polled) <= managedPollGrace
}

func managedText(argv []string) string {
	words := make([]string, len(argv))
	for i, s := range argv {
		words[i] = shellQuote(s)
	}
	return strings.Join(words, " ")
}
func validateManagedArgv(argv []string) error {
	size := 0
	if len(argv) == 0 || len(argv) > 128 || argv[0] == "" {
		return errors.New("provide 1..128 command arguments")
	}
	for _, s := range argv {
		size += len(s) + 1
		if strings.ContainsRune(s, 0) || !utf8.ValidString(s) {
			return errors.New("command arguments must be UTF-8 without NUL")
		}
	}
	if size > 8192 {
		return errors.New("command arguments exceed 8 KiB")
	}
	return nil
}

// managedShellScript is the worker loop. It parks (keeping the shell alive until
// explicit termination) only when the recorder says the recording is closed or
// has been unreachable for an hour. Any other failure, such as a starved
// recorder missing a poll deadline, is retried: parking forever on a transient
// error leaves the recorder admitting commands that nothing will run.
func managedShellScript(runtime, retry string) string {
	return `__follow_runtime=` + shellQuote(runtime) + `
__follow_failed=
while :; do
    __follow_command=()
    mapfile -d '' -t __follow_command < <("$__follow_runtime/recorder" _managed-next "$__follow_runtime" 2>/dev/null)
    if [[ ${__follow_command[0]-} == idle ]]; then __follow_failed=; continue; fi
    if [[ ${__follow_command[0]-} == closed ]]; then
        # Capture cannot resume. Keep the shell alive until explicit termination.
        while :; do /bin/sleep 3600; done
    fi
    if [[ ${__follow_command[0]-} != command || ${#__follow_command[@]} -lt 3 ]]; then
        : "${__follow_failed:=$SECONDS}"
        if (( SECONDS - __follow_failed > 3600 )); then
            while :; do /bin/sleep 3600; done
        fi
        /bin/sleep ` + retry + `
        continue
    fi
    __follow_failed=
    __follow_request=${__follow_command[1]}
    "${__follow_command[@]:2}" </dev/null
    __follow_status=$?
    for __follow_try in 1 2 3 4 5; do
        "$__follow_runtime/recorder" _managed-return "$__follow_runtime" "$__follow_request" "$__follow_status" >/dev/null 2>&1 && break
        /bin/sleep ` + retry + `
    done
done
`
}

// The worker never reads keystrokes as commands. argv is NUL-framed data from a
// private socket, and is invoked as an array, without eval or shell re-parsing.
func prepareManagedShell(s *Session) ([]string, error) {
	runtime := captureRuntime(*s)
	if err := privateDir(runtime); err != nil {
		return nil, err
	}
	s.CommandProtocol = managedCommandProtocol
	body := managedShellScript(runtime, "2")
	path := filepath.Join(runtime, "managed-shell.sh")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		return nil, err
	}
	return []string{"bash", "--noprofile", "--norc", path}, nil
}

// Called with the writer mutex. All command metadata shares the existing quota
// and synced event stream; there is no separate task ledger or result file.
func (w *evidenceWriter) managedEvent(e Event) error {
	e.Schema, e.Seq = schemaVersion, w.seq+1
	if e.Time.IsZero() {
		e.Time = now()
	}
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if len(b) > 60<<10 || w.commands.bytes+len(b) > commandByteLimit {
		return errors.New("command metadata limit reached")
	}
	if err = w.event(e); err == nil {
		err = w.events.Sync()
	}
	if err != nil {
		w.commands.failure = "managed command metadata write failed"
		return err
	}
	w.commands.bytes += len(b)
	return nil
}
func managedResponse(v ManagedExecution) controlResponse {
	return controlResponse{State: "recording", Execution: &v}
}
func (w *evidenceWriter) submitManaged(s Session, r *managedRequest) controlResponse {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !s.Managed || r == nil || !idPattern.MatchString(r.ID) || validateManagedArgv(r.Argv) != nil {
		return controlResponse{Error: "invalid managed command request"}
	}
	m := &w.managed
	if v, ok := m.results[r.ID]; ok {
		if !reflect.DeepEqual(v.Argv, r.Argv) {
			return controlResponse{Error: "request ID already belongs to different argv"}
		}
		return managedResponse(v)
	}
	if w.admissionClosed.Load() || w.commands.closed || w.commands.failure != "" {
		return controlResponse{Error: "recording unavailable; command not admitted"}
	}
	if !m.ready || m.pending != "" {
		return controlResponse{Error: "managed shell is busy or not ready; command not admitted"}
	}
	if !m.live() {
		return controlResponse{Error: "managed shell worker is not polling (stopped or starved); command not admitted"}
	}
	if len(m.results) >= managedCommandLimit {
		return controlResponse{Error: "managed shell limit is 4096 commands"}
	}
	for _, name := range s.IgnoreCommands {
		if filepath.Base(r.Argv[0]) == name {
			return controlResponse{Error: "command is excluded by .followignore; it cannot be a recorded managed command"}
		}
	}
	argv := append([]string{}, r.Argv...)
	v := ManagedExecution{SessionID: recordingID(s), ShellID: s.ID, Shell: s.ShellName, RequestID: r.ID, CommandID: w.seq + 1, State: "submitted", Argv: argv, Cwd: m.cwd, Submitted: now()}
	invocation := w.commands.invocation + 1
	if err := w.managedEvent(Event{Kind: "command-start", Time: v.Submitted, Command: &CommandEvent{ID: v.CommandID, Invocation: invocation, Text: managedText(argv), TextBasis: "managed-argv", Argv: argv, RequestID: r.ID, Cwd: m.cwd, Repository: m.repository}}); err != nil {
		return controlResponse{Error: err.Error()}
	}
	if m.results == nil {
		m.results = map[string]ManagedExecution{}
	}
	m.results[r.ID] = v
	m.pending = r.ID
	m.ready = false
	m.delivered = false
	w.commands.invocation = invocation
	w.commands.pending = v.CommandID
	return managedResponse(v)
}
func (w *evidenceWriter) takeManaged(s Session, r *managedRequest) controlResponse {
	if !s.Managed || r == nil || !filepath.IsAbs(r.Cwd) || len(r.Cwd) > 4096 || r.Repository == nil || validateRepository(r.Repository) != nil {
		return controlResponse{Error: "invalid managed worker readiness"}
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		w.mu.Lock()
		m := &w.managed
		if w.admissionClosed.Load() || w.commands.closed || w.commands.failure != "" {
			w.mu.Unlock()
			return controlResponse{State: "stopped"}
		}
		if m.pending != "" {
			if m.delivered {
				w.mu.Unlock()
				return controlResponse{Error: "managed command is already dispatched"}
			}
			m.delivered = true
			m.polled = now()
			v := m.results[m.pending]
			w.mu.Unlock()
			return managedResponse(v)
		}
		if !w.commands.ready {
			if err := w.managedEvent(Event{Kind: "command-hooks-ready"}); err != nil {
				w.mu.Unlock()
				return controlResponse{Error: err.Error()}
			}
			w.commands.ready = true
		}
		m.ready, m.cwd, m.repository = true, r.Cwd, r.Repository
		m.polled = now()
		w.mu.Unlock()
		if time.Now().After(deadline) {
			return controlResponse{State: "idle"}
		}
		time.Sleep(50 * time.Millisecond)
	}
}
func (w *evidenceWriter) finishManaged(s Session, r *managedRequest) controlResponse {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !s.Managed || r == nil || r.Status < 0 || r.Status > 255 || !filepath.IsAbs(r.Cwd) || len(r.Cwd) > 4096 || r.Repository == nil || validateRepository(r.Repository) != nil {
		return controlResponse{Error: "invalid managed command return"}
	}
	if w.admissionClosed.Load() || w.commands.closed {
		return controlResponse{State: "stopped", Error: "recording stopped; command return was not recorded"}
	}
	m := &w.managed
	if m.pending != r.ID || !m.delivered {
		return controlResponse{Error: "command return does not match dispatched request"}
	}
	v := m.results[r.ID]
	stamp := now()
	status := r.Status
	if err := w.managedEvent(Event{Kind: "command-return", Time: stamp, Command: &CommandEvent{ID: v.CommandID, Invocation: w.commands.invocation, RequestID: r.ID, Cwd: r.Cwd, ExitStatus: &status, Repository: r.Repository}}); err != nil {
		return controlResponse{Error: err.Error()}
	}
	v.State, v.Returned, v.ExitStatus, v.ReturnedCwd = "returned", &stamp, &status, r.Cwd
	m.results[r.ID] = v
	m.pending = ""
	// The command has returned and its evidence is synced. Open admission now,
	// rather than making clients race the worker's next polling request. The
	// next command stays pending until that poll; it uses the returned context.
	m.ready, m.cwd, m.repository = true, r.Cwd, r.Repository
	m.polled = now()
	m.delivered = false
	w.commands.pending = 0
	return managedResponse(v)
}
func (w *evidenceWriter) queryManaged(s Session, r *managedRequest) controlResponse {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !s.Managed {
		return controlResponse{Error: "shell is not managed"}
	}
	if r == nil || r.ID == "" {
		return controlResponse{State: "recording", ManagedReady: w.managed.live() && !w.admissionClosed.Load() && w.managed.pending == "", ManagedBusy: w.managed.pending != ""}
	}
	v, ok := w.managed.results[r.ID]
	if !ok {
		return controlResponse{Error: "unknown command request ID"}
	}
	if v.State != "returned" && w.admissionClosed.Load() {
		v.State = "unresolved"
		v.Reason = "recording closed before command return"
	}
	return managedResponse(v)
}

func managedRPC(s Session, action string, r *managedRequest, timeout time.Duration) (controlResponse, error) {
	var response controlResponse
	dial := time.Second
	if timeout > 10*time.Second {
		dial = 5 * time.Second
	}
	conn, err := net.DialTimeout("unix", filepath.Join(captureRuntime(s), "recorder.sock"), dial)
	if err != nil {
		return response, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if err = json.NewEncoder(conn).Encode(controlRequest{Action: action, Managed: r}); err != nil {
		return response, err
	}
	err = json.NewDecoder(io.LimitReader(conn, 128<<10)).Decode(&response)
	if err == nil && response.Error != "" {
		err = errors.New(response.Error)
	}
	return response, err
}

// managedWorkerCall prints nothing and fails for transient problems, which the
// worker loop retries. It prints closed only when no recorder can answer again.
func managedWorkerCall(args []string, out io.Writer) error {
	err := managedWorkerCallOnce(args, out)
	if err != nil && len(args) > 1 {
		logManagedWorker(args[1], args[0], err)
		if args[0] == "_managed-next" && (errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)) {
			_, _ = fmt.Fprint(out, "closed\x00")
			return nil
		}
	}
	return err
}

// Failure reasons are otherwise invisible: the worker discards stderr. The log
// is bounded because a long outage retries every few seconds.
func logManagedWorker(runtime, action string, err error) {
	path := filepath.Join(runtime, "worker.log")
	if fi, e := os.Stat(path); e == nil && fi.Size() > 64<<10 {
		return
	}
	f, e := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if e != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s: %v\n", now().Format(time.RFC3339), action, err)
}

func managedWorkerCallOnce(args []string, out io.Writer) error {
	if (args[0] == "_managed-next" && len(args) != 2) || (args[0] == "_managed-return" && len(args) != 4) {
		return errors.New("invalid managed worker invocation")
	}
	dir, err := filepath.EvalSymlinks(filepath.Join(args[1], "evidence"))
	if err != nil {
		return err
	}
	s, err := loadSession(dir)
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	r := &managedRequest{Cwd: cwd, Repository: observeRepository(cwd)}
	action := "managed-next"
	if args[0] == "_managed-return" {
		action = "managed-return"
		r.ID = args[2]
		r.Status, err = strconv.Atoi(args[3])
		if err != nil {
			return err
		}
	}
	response, err := managedRPC(s, action, r, managedPollTimeout)
	if action == "managed-return" {
		return err
	}
	if err == nil && response.State == "stopped" {
		_, err = fmt.Fprint(out, "closed\x00")
		return err
	}
	if err != nil {
		return err
	}
	if response.State == "idle" {
		_, err = fmt.Fprint(out, "idle\x00")
		return err
	}
	if response.Execution == nil {
		return errors.New("worker response has no command")
	}
	fields := append([]string{"command", response.Execution.RequestID}, response.Execution.Argv...)
	for _, field := range fields {
		if _, err = fmt.Fprint(out, field, "\x00"); err != nil {
			return err
		}
	}
	return nil
}

func readManagedResult(s Session, dir, id string) (ManagedExecution, error) {
	if !idPattern.MatchString(id) {
		return ManagedExecution{}, errors.New("invalid request ID")
	}
	if r, e := managedRPC(s, "managed-result", &managedRequest{ID: id}, time.Second); e == nil && r.Execution != nil {
		return *r.Execution, nil
	}
	_, rows, err := inspectCommands(dir, s, "interrupted")
	if err != nil {
		return ManagedExecution{}, err
	}
	for _, v := range rows {
		if v.RequestID == id {
			state, reason := "returned", ""
			if v.ExitStatus == nil {
				state = "unresolved"
				reason = "no recorded command return; execution outcome is unknown"
			}
			return ManagedExecution{SessionID: recordingID(s), ShellID: s.ID, Shell: s.ShellName, RequestID: id, CommandID: v.ID, State: state, Argv: v.Argv, Cwd: v.Cwd, ReturnedCwd: v.ReturnedCwd, Submitted: v.Started, Returned: v.Returned, ExitStatus: v.ExitStatus, Reason: reason}, nil
		}
	}
	return ManagedExecution{}, errors.New("request ID has no retained submission; do not assume execution occurred")
}
func waitManagedResult(s Session, dir, id string, wait time.Duration) (ManagedExecution, error) {
	deadline := time.Now().Add(wait)
	for {
		v, err := readManagedResult(s, dir, id)
		if err != nil {
			return v, err
		}
		if v.State != "submitted" || wait == 0 {
			return v, nil
		}
		if time.Now().After(deadline) {
			v.WaitTimedOut = true
			return v, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func managedShellCommand(dir, action string, rest []string, id string, wait time.Duration, out io.Writer) error {
	if len(rest) < 1 {
		return errors.New("provide a managed shell name")
	}
	s, child, err := findShell(dir, rest[0])
	if err != nil {
		return err
	}
	if !s.Managed {
		return errors.New("shell is interactive; create a dedicated shell with follow shell new --managed --detach")
	}
	if action == "result" {
		if len(rest) != 2 {
			return errors.New("usage: follow shell result [options] NAME REQUEST_ID")
		}
		v, err := waitManagedResult(s, child, rest[1], wait)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(v)
	}
	argv := rest[1:]
	if len(argv) > 0 && argv[0] == "--" {
		argv = argv[1:]
	}
	if err = validateManagedArgv(argv); err != nil {
		return err
	}
	if id == "" {
		id, err = newID()
		if err != nil {
			return err
		}
	}
	if !idPattern.MatchString(id) {
		return errors.New("request-id must be 24 lowercase hex characters")
	}
	unlock, err := fileLock(filepath.Join(dir, ".session.lock"))
	if err != nil {
		return err
	}
	if _, err = os.Stat(filepath.Join(dir, "recording-stop.json")); !os.IsNotExist(err) {
		unlock()
		return errors.New("recording is stopping or stopped; use shell result to inspect existing requests")
	}
	response, err := managedRPC(s, "managed-exec", &managedRequest{ID: id, Argv: argv}, 3*time.Second)
	unlock()
	if err != nil {
		return fmt.Errorf("request %s: %w; query shell result before retrying an uncertain submission", id, err)
	}
	if response.Execution == nil {
		return fmt.Errorf("request %s: admission unconfirmed; query shell result", id)
	}
	v := *response.Execution
	if wait > 0 {
		v, err = waitManagedResult(s, child, id, wait)
		if err != nil {
			return fmt.Errorf("request %s: %w", id, err)
		}
	}
	return json.NewEncoder(out).Encode(v)
}
