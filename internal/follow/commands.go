package follow

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"
)

const commandProtocol = "bash-prompt-v1"
const commandByteLimit = 16 << 20

//go:embed bash_hook.sh
var bashHook string

type hookRequest struct {
	Repository     *RepositoryObservation `json:"repository,omitempty"`
	Invocation     int64                  `json:"invocation"`
	Phase          string                 `json:"phase"`
	Cwd            string                 `json:"cwd"`
	History        string                 `json:"history,omitempty"`
	HistoryEnabled bool                   `json:"history_enabled"`
	Status         int                    `json:"status"`
}

type CommandEvent struct {
	RequestID  string                 `json:"request_id,omitempty"`
	Argv       []string               `json:"argv,omitempty"`
	Repository *RepositoryObservation `json:"repository,omitempty"`
	Invocation int64                  `json:"invocation,omitempty"`
	ID         int64                  `json:"id,omitempty"`
	Text       string                 `json:"text,omitempty"`
	TextBasis  string                 `json:"text_basis,omitempty"`
	Cwd        string                 `json:"cwd,omitempty"`
	ExitStatus *int                   `json:"exit_status,omitempty"`
}

type CommandObservation struct {
	RequestID        string                 `json:"request_id,omitempty"`
	Argv             []string               `json:"argv,omitempty"`
	RepositoryBefore *RepositoryObservation `json:"repository_before,omitempty"`
	RepositoryAfter  *RepositoryObservation `json:"repository_after,omitempty"`
	ID               int64                  `json:"id"`
	Text             string                 `json:"text,omitempty"`
	TextBasis        string                 `json:"text_basis"`
	Cwd              string                 `json:"cwd"`
	ReturnedCwd      string                 `json:"returned_cwd,omitempty"`
	Started          time.Time              `json:"start_received_at"`
	Returned         *time.Time             `json:"return_received_at,omitempty"`
	ExitStatus       *int                   `json:"exit_status,omitempty"`
	State            string                 `json:"state"`
}

type CommandSummary struct {
	Coverage        string `json:"coverage"`
	Reason          string `json:"reason"`
	Started         int    `json:"started"`
	Returned        int    `json:"returned"`
	Unresolved      int    `json:"unresolved"`
	TextUnavailable int    `json:"text_unavailable"`
	Gaps            int    `json:"gaps"`
}

// prepareBash preserves the requested command in metadata. Only a deliberately
// small, unambiguous interactive invocation set is wrapped; other commands run
// unchanged, with unavailable command metadata rather than changed semantics.
func prepareBash(s *Session) ([]string, error) {
	s.RepositoryProtocol = repositoryProtocol
	s.InitialRepository = observeRepository(s.Cwd)
	if s.Managed {
		return prepareManagedShell(s)
	}
	args := s.Command
	if len(args) == 0 || filepath.Base(args[0]) != "bash" {
		return args, nil
	}
	interactive, noRC := false, false
	rc := ""
	for index := 1; index < len(args); index++ {
		switch args[index] {
		case "-i":
			interactive = true
		case "--norc":
			noRC = true
		case "--noprofile":
		case "--rcfile", "--init-file":
			index++
			if index == len(args) {
				return args, nil
			}
			rc = args[index]
		default:
			return args, nil
		}
	}
	if !interactive {
		return args, nil
	}
	runtime := captureRuntime(*s)
	if err := privateDir(runtime); err != nil {
		return nil, err
	}
	startup := ""
	if !noRC {
		if rc == "" {
			startup = `if [[ -r ~/.bashrc ]]; then builtin source ~/.bashrc; fi` + "\n"
		} else {
			startup = "if [[ -r " + shellQuote(rc) + " ]]; then builtin source " + shellQuote(rc) + "; fi\n"
		}
	}
	startup += "__follow_runtime=" + shellQuote(runtime) + "\n__follow_session_runtime=" + shellQuote(s.Runtime) + "\n" + bashHook + "\n" + bashEnvironment
	if len(s.IgnoreCommands) > 0 {
		startup += "\nexport PATH=" + shellQuote(filepath.Join(runtime, "ignore-bin")) + ":\"$PATH\"\nhash -r\n"
	}
	s.EnvironmentProtocol = "bash-env-v1"
	path := filepath.Join(runtime, "bashrc")
	if err := os.WriteFile(path, []byte(startup), 0600); err != nil {
		return nil, err
	}
	s.CommandProtocol = commandProtocol
	if noRC {
		// --rcfile alone would re-enable a distribution's system bashrc even
		// when the caller explicitly requested --norc. Bootstrap at the first
		// prompt instead, then remove the exported bootstrap from child shells.
		bootstrap := filepath.Join(runtime, "bash-bootstrap")
		body := "PROMPT_COMMAND=${__follow_saved_prompt-}\nunset __follow_saved_prompt\nexport -n PROMPT_COMMAND\n" +
			"if [[ -n $PROMPT_COMMAND ]]; then builtin eval \"$PROMPT_COMMAND\"; fi\n" +
			"builtin source " + shellQuote(path) + "\n" +
			"if declare -F __follow_ready >/dev/null; then __follow_ready 0; fi\n"
		if err := os.WriteFile(bootstrap, []byte(body), 0600); err != nil {
			return nil, err
		}
		launcher := `export __follow_saved_prompt="${PROMPT_COMMAND-}"; export PROMPT_COMMAND="builtin source '$1'"; shift; exec "$@"`
		return []string{args[0], "--noprofile", "--norc", "-c", launcher, "follow-bootstrap", bootstrap, args[0], "--noprofile", "--norc", "-i"}, nil
	}
	return []string{args[0], "--noprofile", "--rcfile", path, "-i"}, nil
}

// runHook never reads application input: its stdin is a pipe from the Bash
// callback containing NUL-separated fields. Missing/stopped recording is a
// bounded failure; the parent prompt can disable further callbacks.
func runHook(args []string, input io.Reader) error {
	if len(args) != 3 {
		return errors.New("invalid hook invocation")
	}
	data, err := io.ReadAll(io.LimitReader(input, (32<<10)+1))
	if err != nil {
		return err
	}
	fields := bytes.Split(data, []byte{0})
	if len(fields) != 5 || len(data) > 32<<10 {
		return errors.New("invalid hook payload")
	}
	status, err := strconv.Atoi(args[2])
	if err != nil {
		return err
	}
	req := hookRequest{Phase: args[1], Cwd: string(fields[0]), History: string(fields[1]), HistoryEnabled: string(fields[2]) == "1", Status: status}
	req.Invocation, err = strconv.ParseInt(string(fields[3]), 10, 64)
	if err != nil {
		return err
	}
	conn, err := net.DialTimeout("unix", filepath.Join(args[0], "recorder.sock"), 200*time.Millisecond)
	if err != nil {
		return err
	}
	defer conn.Close()
	// Probe in the helper, outside the recorder's event-writer lock. A slow or
	// failed Git command must not block terminal drainage or erase command data.
	if req.Phase == "start" || (req.Phase == "return" && req.Invocation > 0) {
		req.Repository = observeRepository(req.Cwd)
	}
	_ = conn.SetDeadline(time.Now().Add(750 * time.Millisecond))
	if err := json.NewEncoder(conn).Encode(controlRequest{Action: "hook", Hook: &req}); err != nil {
		return err
	}
	var result controlResponse
	if err := json.NewDecoder(io.LimitReader(conn, 8192)).Decode(&result); err != nil {
		return err
	}
	if result.Error != "" || result.State != "recording" {
		return errors.New("command recording unavailable")
	}
	return nil
}

type commandRecorder struct {
	closed, ready bool
	baseline      [32]byte
	pending       int64
	invocation    int64
	bytes         int
	failure       string
}

var historyLine = regexp.MustCompile(`(?s)^\s*([0-9]+)[ *][ \t]+(.*)$`)

func (w *evidenceWriter) recordHook(s Session, h *hookRequest) controlResponse {
	w.mu.Lock()
	defer w.mu.Unlock()
	c := &w.commands
	response := controlResponse{State: "recording"}
	if c.closed || w.admissionClosed.Load() {
		return controlResponse{State: "stopped"}
	}
	if c.failure != "" {
		return controlResponse{Error: c.failure}
	}
	if s.CommandProtocol != commandProtocol || h == nil || len(h.Cwd) > 4096 || len(h.History) > 16<<10 || h.Status < 0 || h.Status > 255 {
		return controlResponse{Error: "invalid command observation"}
	}
	if err := validateRepository(h.Repository); err != nil {
		return controlResponse{Error: "invalid repository observation"}
	}
	if s.RepositoryProtocol != "" && (h.Phase == "start" || (h.Phase == "return" && h.Invocation > 0)) && h.Repository == nil {
		return controlResponse{Error: "repository observation missing"}
	}
	var e Event
	switch h.Phase {
	case "ready":
		c.baseline = sha256.Sum256([]byte(h.History))
		if c.ready {
			return response
		}
		c.ready = true
		e = Event{Kind: "command-hooks-ready"}
	case "start":
		if h.Invocation <= c.invocation {
			return controlResponse{Error: "invalid command invocation"}
		}
		c.invocation = h.Invocation
		data := &CommandEvent{ID: w.seq + 1, Invocation: h.Invocation, Cwd: h.Cwd, TextBasis: "unavailable", Repository: h.Repository}
		match := historyLine.FindStringSubmatch(h.History)
		if c.ready && h.HistoryEnabled && len(match) == 3 && sha256.Sum256([]byte(h.History)) != c.baseline && len(match[2]) <= 8<<10 && utf8.ValidString(match[2]) {
			data.Text, data.TextBasis = match[2], "bash-history"
		}
		e = Event{Kind: "command-start", Command: data}
		c.pending = data.ID
	case "return":
		if c.pending == 0 {
			return response
		}
		if h.Invocation != c.invocation {
			e = Event{Kind: "command-gap", Reason: "prompt return has no matching submission"}
		} else {
			e = Event{Kind: "command-return", Command: &CommandEvent{ID: c.pending, Invocation: h.Invocation, Cwd: h.Cwd, ExitStatus: &h.Status, Repository: h.Repository}}
		}
		c.pending = 0
	case "gap":
		e = Event{Kind: "command-gap", Reason: "Bash hooks unavailable or changed"}
	default:
		return controlResponse{Error: "unknown hook phase"}
	}
	// Account for the complete event envelope and JSON escaping. Keep every
	// line within the reader's bound even for control-heavy commands and paths.
	e.Schema, e.Seq, e.Time = schemaVersion, w.seq+1, now()
	data, _ := json.Marshal(e)
	if len(data) > 60<<10 && e.Command != nil {
		e.Command.Text, e.Command.TextBasis = "", "unavailable"
		data, _ = json.Marshal(e)
	}
	if len(data) > 60<<10 && e.Command != nil {
		e.Command.Repository = &RepositoryObservation{State: "unavailable", Started: now(), Finished: now(), Reason: "repository observation exceeds event limit"}
		data, _ = json.Marshal(e)
	}
	if c.bytes+len(data) > commandByteLimit {
		c.failure = "command metadata byte limit reached"
		_ = w.event(Event{Kind: "command-gap", Reason: c.failure})
		_ = w.events.Sync()
		return controlResponse{Error: c.failure}
	}
	c.bytes += len(data)
	if err := w.event(e); err != nil {
		c.failure = "command metadata write failed: " + err.Error()
		return controlResponse{Error: c.failure}
	}
	if err := w.events.Sync(); err != nil {
		c.failure = "command metadata sync failed: " + err.Error()
		return controlResponse{Error: c.failure}
	}
	return response
}

type commandTimeline struct {
	requests   map[string]bool
	ready      bool
	pending    int
	rows       []CommandObservation
	gaps       int
	invocation int64
}

func (c *commandTimeline) accept(e Event) error {
	d := e.Command
	if d != nil {
		if err := validateRepository(d.Repository); err != nil {
			return err
		}
	}
	switch e.Kind {
	case "command-hooks-ready":
		if c.ready || d != nil {
			return errors.New("invalid command hook readiness")
		}
		c.ready = true
	case "command-start":
		if d == nil || d.ID != e.Seq || d.Invocation <= c.invocation || (d.TextBasis != "bash-history" && d.TextBasis != "unavailable" && d.TextBasis != "managed-argv") || d.ExitStatus != nil || d.Cwd == "" || (d.TextBasis == "unavailable" && d.Text != "") {
			return errors.New("invalid command start")
		}
		if d.TextBasis == "managed-argv" {
			if !idPattern.MatchString(d.RequestID) || validateManagedArgv(d.Argv) != nil || d.Text != managedText(d.Argv) || c.requests[d.RequestID] {
				return errors.New("invalid managed command submission")
			}
			if c.requests == nil {
				c.requests = map[string]bool{}
			}
			c.requests[d.RequestID] = true
		} else if d.RequestID != "" || len(d.Argv) != 0 {
			return errors.New("managed identity on ordinary command")
		}
		if c.pending != 0 {
			c.gaps++
		}
		c.rows = append(c.rows, CommandObservation{ID: d.ID, RequestID: d.RequestID, Argv: d.Argv, Text: d.Text, TextBasis: d.TextBasis, Cwd: d.Cwd, Started: e.Time, State: "unresolved", RepositoryBefore: d.Repository})
		c.pending = len(c.rows)
		c.invocation = d.Invocation
	case "command-return":
		if d == nil || c.pending == 0 || d.ID != c.rows[c.pending-1].ID || d.Invocation != c.invocation || d.ExitStatus == nil || *d.ExitStatus < 0 || *d.ExitStatus > 255 || d.Text != "" || d.TextBasis != "" {
			return errors.New("invalid command return")
		}
		r := &c.rows[c.pending-1]
		if d.RequestID != r.RequestID || len(d.Argv) != 0 {
			return errors.New("command return request differs")
		}
		r.Returned, r.ExitStatus, r.ReturnedCwd, r.State = &e.Time, d.ExitStatus, d.Cwd, "returned"
		r.RepositoryAfter = d.Repository
		c.pending = 0
	case "command-gap":
		if e.Reason == "" {
			return errors.New("missing command gap reason")
		}
		c.gaps++
		c.pending = 0
	}
	return nil
}

func inspectCommands(dir string, s Session, state string) (CommandSummary, []CommandObservation, error) {
	summary := CommandSummary{Coverage: "unavailable", Reason: "command hooks are not enabled for this shell invocation"}
	if s.CommandProtocol == "" {
		return summary, nil, nil
	}
	if s.CommandProtocol != commandProtocol && s.CommandProtocol != managedCommandProtocol {
		return summary, nil, errors.New("unknown command protocol")
	}
	f, err := os.Open(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		return summary, nil, err
	}
	defer f.Close()
	c := commandTimeline{}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), 64<<10)
	for scanner.Scan() {
		var e Event
		if err := json.Unmarshal(scanner.Bytes(), &e); err != nil {
			return summary, c.rows, err
		}
		if err := c.accept(e); err != nil {
			return summary, c.rows, err
		}
	}
	if err := scanner.Err(); err != nil {
		return summary, c.rows, err
	}
	summary.Reason = "Bash hooks not observed; command coverage is unknown"
	if c.ready {
		summary.Coverage, summary.Reason = "observed", "Bash submission/prompt-return observations; not proof of complete command coverage or background-job completion"
		if s.Managed {
			summary.Reason = "Managed argv submissions and worker returns; not proof of application readiness or background-job completion"
		}
	}
	summary.Started, summary.Gaps = len(c.rows), c.gaps
	for index := range c.rows {
		r := &c.rows[index]
		if (r.TextBasis == "managed-argv") != s.Managed {
			return summary, c.rows, errors.New("command basis differs from shell protocol")
		}
		if s.RepositoryProtocol != "" && (r.RepositoryBefore == nil || (r.ExitStatus != nil && r.RepositoryAfter == nil)) {
			return summary, c.rows, errors.New("missing repository observation")
		}
		if r.ExitStatus != nil {
			summary.Returned++
		} else {
			summary.Unresolved++
			if state == "recording" && index == c.pending-1 {
				r.State = "open"
			}
		}
		if r.TextBasis == "unavailable" {
			summary.TextUnavailable++
		}
	}
	if c.gaps > 0 {
		summary.Coverage = "gapped"
	}
	return summary, c.rows, nil
}

func includeCommands(i *Inspection, dir string) error {
	var err error
	_, i.Commands, err = inspectCommands(dir, i.Session, i.State)
	if err != nil {
		return err
	}
	for index := range i.Shells {
		shell := &i.Shells[index]
		_, shell.Commands, err = inspectCommands(memberDir(dir, ShellRef{ID: shell.Session.ID}), shell.Session, shell.State)
		if err != nil {
			return err
		}
	}
	return nil
}

func printCommands(out io.Writer, i Inspection) {
	fmt.Fprintf(out, "Initial repository: %s\n", repositoryLabel(i.Session.InitialRepository))
	fmt.Fprintf(out, "Command metadata: %s; %d submissions, %d returns, %d unresolved, %d unavailable texts, %d gaps\n%s\n", i.CommandMetadata.Coverage, i.CommandMetadata.Started, i.CommandMetadata.Returned, i.CommandMetadata.Unresolved, i.CommandMetadata.TextUnavailable, i.CommandMetadata.Gaps, i.CommandMetadata.Reason)
	for _, c := range i.Commands {
		status := "unknown"
		if c.ExitStatus != nil {
			status = strconv.Itoa(*c.ExitStatus)
		}
		fmt.Fprintf(out, "  #%d %s status=%s cwd=%q text=%q (%s)\n", c.ID, c.State, status, c.Cwd, c.Text, c.TextBasis)
		fmt.Fprintf(out, "    repository before: %s\n", repositoryLabel(c.RepositoryBefore))
		if c.Returned != nil && !sameRepository(c.RepositoryBefore, c.RepositoryAfter) {
			fmt.Fprintf(out, "    repository after: %s\n", repositoryLabel(c.RepositoryAfter))
		}
	}
}
