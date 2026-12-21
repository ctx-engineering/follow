package follow

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func managedFixtureShell(t *testing.T, root, id, cwd, name string) Session {
	t.Helper()
	b := requireCLI(t, root, "shell", "new", "--session", id, "--managed", "--detach", "--cwd", cwd, name)
	var s Session
	if e := json.Unmarshal(b, &s); e != nil {
		t.Fatal(e, string(b))
	}
	return s
}
func managedReady(t *testing.T, s Session) {
	t.Helper()
	eventually(t, func() bool {
		r, e := managedRPC(s, "managed-result", nil, time.Second)
		return e == nil && r.ManagedReady
	})
}
func managedExec(t *testing.T, root string, s Session, argv ...string) ManagedExecution {
	t.Helper()
	managedReady(t, s)
	b := requireCLI(t, root, append([]string{"shell", "exec", "--session", s.ParentID, "--wait", "5s", s.ShellName, "--"}, argv...)...)
	var v ManagedExecution
	if e := json.Unmarshal(b, &v); e != nil {
		t.Fatal(e, string(b))
	}
	return v
}
func TestManagedCommandsAndOfflineResults(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	parent, dir, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	cwd := t.TempDir()
	s := managedFixtureShell(t, root, parent.ID, cwd, "checks")
	literal := "literal ' $(not-executed) `nope`\nλ"
	v := managedExec(t, root, s, "printf", "%s", literal)
	if v.State != "returned" || v.ExitStatus == nil || *v.ExitStatus != 0 || !reflectArgv(v.Argv, []string{"printf", "%s", literal}) {
		t.Fatal(v)
	}
	child := memberDir(dir, ShellRef{ID: s.ID, Name: s.ShellName})
	eventually(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(child, "output.bin"))
		return bytes.Contains(b, []byte("literal ' $(not-executed) `nope`"))
	})
	next := t.TempDir()
	if v := managedExec(t, root, s, "cd", next); v.ExitStatus == nil || *v.ExitStatus != 0 {
		t.Fatal(v)
	}
	managedExec(t, root, s, "export", "MANAGED_VALUE=kept literally")
	v = managedExec(t, root, s, "bash", "-c", `printf '%s:%s' "$PWD" "$MANAGED_VALUE"; exit 7`)
	if v.Cwd != next || v.ExitStatus == nil || *v.ExitStatus != 7 {
		t.Fatal(v)
	}
	retained := requireCLI(t, root, "shell", "result", "--session", parent.ID, s.ShellName, v.RequestID)
	var current ManagedExecution
	json.Unmarshal(retained, &current)
	if current.CommandID != v.CommandID {
		t.Fatal(current)
	}
	requireCLI(t, root, "stop", parent.ID)
	// Stop keeps worker alive and refuses further admissions.
	if shellProcess(s) != "running" {
		t.Fatal("stop terminated managed shell")
	}
	if b, e := cli(root, "shell", "exec", "--session", parent.ID, s.ShellName, "--", "true"); e == nil {
		t.Fatal("stopped admission", string(b))
	}
	b := requireCLI(t, root, "shell", "result", "--session", parent.ID, s.ShellName, v.RequestID)
	json.Unmarshal(b, &current)
	if current.State != "returned" || current.ExitStatus == nil || *current.ExitStatus != 7 {
		t.Fatal(current)
	}
	i, e := Inspect(dir, false)
	if e != nil || i.Integrity != "verified" {
		t.Fatal(i.State, e)
	}
	requireCLI(t, root, "terminate", parent.ID)
	b = requireCLI(t, root, "shell", "result", "--session", parent.ID, s.ShellName, v.RequestID)
	json.Unmarshal(b, &current)
	if current.State != "returned" || current.ExitStatus == nil || *current.ExitStatus != 7 {
		t.Fatal("offline result", current)
	}
}
func reflectArgv(a, b []string) bool { return strings.Join(a, "\x00") == strings.Join(b, "\x00") }

func TestManagedBusyRetryAndStop(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	parent, dir, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	cwd := t.TempDir()
	s := managedFixtureShell(t, root, parent.ID, cwd, "service")
	marker := filepath.Join(cwd, "count")
	id := "111111111111111111111111"
	argv := []string{"bash", "-c", "printf x >> " + shellQuote(marker) + "; sleep 1"}
	args := append([]string{"shell", "exec", "--session", parent.ID, "--request-id", id, "--wait", "100ms", s.ShellName, "--"}, argv...)
	b := requireCLI(t, root, args...)
	var v ManagedExecution
	json.Unmarshal(b, &v)
	if !v.WaitTimedOut || v.State != "submitted" || v.ExitStatus != nil {
		t.Fatal(v)
	}
	if _, e := cli(root, "shell", "exec", "--session", parent.ID, s.ShellName, "--", "false"); e == nil {
		t.Fatal("busy command accepted")
	}
	requireCLI(t, root, args...) // Same ID must not execute twice, even while busy.
	if _, e := cli(root, "shell", "exec", "--session", parent.ID, "--request-id", id, s.ShellName, "--", "true"); e == nil {
		t.Fatal("conflicting retry accepted")
	}
	b = requireCLI(t, root, "shell", "result", "--session", parent.ID, "--wait", "3s", s.ShellName, id)
	json.Unmarshal(b, &v)
	if v.State != "returned" || v.ExitStatus == nil || *v.ExitStatus != 0 {
		t.Fatal(v)
	}
	if b, _ := os.ReadFile(marker); string(b) != "x" {
		t.Fatal("retry executed again", string(b))
	}
	managedReady(t, s)
	survivor := filepath.Join(cwd, "survived")
	started := filepath.Join(cwd, "started")
	b = requireCLI(t, root, "shell", "exec", "--session", parent.ID, s.ShellName, "--", "bash", "-c", "printf started > "+shellQuote(started)+"; sleep 0.7; printf alive > "+shellQuote(survivor)+"; sleep 1")
	json.Unmarshal(b, &v)
	// Admission alone does not mean the worker has claimed the command yet.
	waitFile(t, started)
	requireCLI(t, root, "stop", parent.ID)
	child := memberDir(dir, ShellRef{ID: s.ID, Name: s.ShellName})
	before := map[string]string{}
	for _, name := range []string{"output.bin", "events.jsonl", "final.json"} {
		h, _, e := digest(filepath.Join(child, name))
		if e != nil {
			t.Fatal(e)
		}
		before[name] = h
	}
	waitFile(t, survivor)
	b = requireCLI(t, root, "shell", "result", "--session", parent.ID, s.ShellName, v.RequestID)
	var stopped ManagedExecution
	json.Unmarshal(b, &stopped)
	if stopped.State != "unresolved" || stopped.ExitStatus != nil {
		t.Fatal("stop invented completion", stopped)
	}
	for name, h := range before {
		got, _, e := digest(filepath.Join(child, name))
		if e != nil || got != h {
			t.Fatal("sealed evidence changed", name, e)
		}
	}
}

func TestManagedConcurrentAdmissionAndCapability(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	parent, _, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	if _, e := cli(root, "shell", "exec", "--session", parent.ID, "main", "--", "true"); e == nil {
		t.Fatal("interactive shell accepted automation")
	}
	s := managedFixtureShell(t, root, parent.ID, t.TempDir(), "commands")
	results := make(chan error, 2)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, e := cli(root, "shell", "exec", "--session", parent.ID, s.ShellName, "--", "sleep", "0.8")
			results <- e
		}()
	}
	wg.Wait()
	close(results)
	success := 0
	for e := range results {
		if e == nil {
			success++
		}
	}
	if success != 1 {
		t.Fatal("concurrent submissions", success)
	}
	// Any attachment is a viewer: tmux drops input to the managed pane.
	writer := terminalCLI(t, root, "attach", "--shell", s.ShellName, parent.ID)
	eventually(t, func() bool {
		cs, e := terminalClients(s)
		return e == nil && len(cs) == 1 && cs[0].Session == tmuxSession(s)
	})
	managedReady(t, s)
	_, _ = writer.master.WriteString("exit\r\x03")
	time.Sleep(300 * time.Millisecond)
	if v := managedExec(t, root, s, "true"); v.ExitStatus == nil || *v.ExitStatus != 0 {
		t.Fatalf("typed input disturbed the managed worker: %+v", v)
	}
	if out, _ := tmux(s, "capture-pane", "-p", "-t", s.Pane); strings.Contains(out, "exit") {
		t.Fatalf("typed input reached the managed pane:\n%s", out)
	}
	terminalCLI(t, root, "attach", "--shell", s.ShellName, "--read-only", parent.ID)
	eventually(t, func() bool {
		cs, e := terminalClients(s)
		if e != nil {
			return false
		}
		for _, c := range cs {
			if c.Session == tmuxSession(s) && c.ReadOnly {
				return true
			}
		}
		return false
	})
}

func TestManagedWorkerExitIsUnresolved(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	parent, _, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	s := managedFixtureShell(t, root, parent.ID, t.TempDir(), "exit-worker")
	b := requireCLI(t, root, "shell", "exec", "--session", parent.ID, s.ShellName, "--", "exit", "3")
	var v ManagedExecution
	json.Unmarshal(b, &v)
	b = requireCLI(t, root, "shell", "result", "--session", parent.ID, "--wait", "5s", s.ShellName, v.RequestID)
	json.Unmarshal(b, &v)
	if v.State != "unresolved" || v.ExitStatus != nil {
		t.Fatal("worker exit invented a return", v)
	}
}

func TestManagedValidation(t *testing.T) {
	for _, argv := range [][]string{nil, {""}, {"printf", string([]byte{0xff})}, {"printf", "a\x00b"}, {"echo", strings.Repeat("x", 8192)}} {
		if validateManagedArgv(argv) == nil {
			t.Fatal("accepted bad argv")
		}
	}
	c := commandTimeline{}
	e := Event{Kind: "command-start", Seq: 1, Command: &CommandEvent{ID: 1, Invocation: 1, TextBasis: "managed-argv", Cwd: "/", Text: "'true'", Argv: []string{"true"}, RequestID: "111111111111111111111111"}}
	if err := c.accept(e); err != nil {
		t.Fatal(err)
	}
	status := 0
	if err := c.accept(Event{Kind: "command-return", Command: &CommandEvent{ID: 1, Invocation: 1, ExitStatus: &status, RequestID: "222222222222222222222222"}}); err == nil {
		t.Fatal("accepted wrong return identity")
	}
}

func TestManagedReplayLogComparison(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	attempt := func(id, status string) string {
		parent, dir, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
		for _, name := range []string{"api", "worker"} {
			s := managedFixtureShell(t, root, parent.ID, t.TempDir(), name)
			text := "event=" + id + " " + name + " status=" + status + "\n"
			v := managedExec(t, root, s, "printf", "%s", text)
			if v.ExitStatus == nil || *v.ExitStatus != 0 {
				t.Fatal(v)
			}
			child := memberDir(dir, ShellRef{ID: s.ID, Name: name})
			eventually(t, func() bool {
				b, _ := os.ReadFile(filepath.Join(child, "output.bin"))
				return bytes.Contains(b, []byte("status="+status))
			})
		}
		requireCLI(t, root, "stop", parent.ID)
		return dir
	}
	baseline := attempt("old", "200")
	artifact := filepath.Join(t.TempDir(), "logs.json")
	policy := filepath.Join(t.TempDir(), "policy.json")
	if err := atomicJSON(policy, logPolicy{Version: 1, Rules: exampleLogPolicy().Rules[:1]}); err != nil {
		t.Fatal(err)
	}
	callLogs(t, 0, "prepare", "--artifact", artifact, "--policy", policy, "--shells", "api,worker", baseline)
	callLogs(t, 0, "accept", "--artifact", artifact)
	before, _ := os.ReadFile(artifact)
	current := attempt("new", "200")
	var comparison logComparison
	if err := json.Unmarshal(callLogs(t, 0, "compare", "--artifact", artifact, "--json", current), &comparison); err != nil {
		t.Fatal(err)
	}
	if comparison.Status != "same" || len(comparison.Streams) != 2 {
		t.Fatal(comparison)
	}
	changed := attempt("newer", "500")
	if err := json.Unmarshal(callLogs(t, 1, "compare", "--artifact", artifact, "--json", "--diff", changed), &comparison); err != nil {
		t.Fatal(err)
	}
	if comparison.Status != "different" {
		t.Fatal(comparison)
	}
	after, _ := os.ReadFile(artifact)
	if !bytes.Equal(before, after) {
		t.Fatal("comparison rewrote baseline")
	}
}

func TestManagedIgnoredAgentCapture(t *testing.T) {
	requireTransparentNamespace(t)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	cwd := t.TempDir()
	bin := filepath.Join(cwd, "bin")
	if err := os.Mkdir(bin, 0700); err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); fmt.Fprint(w, "MANAGED-HTTP-REPLY") }))
	defer origin.Close()
	port := 0
	fmt.Sscan(urlPort(origin.URL), &port)
	if err := atomicJSON(filepath.Join(cwd, ".follow.json"), followConfig{Version: 2, DefaultNetwork: "egress", Network: map[string]networkProfile{"egress": {Capture: transparentMode, Ports: []int{port}}}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, ".followignore"), []byte("quiet-agent\n"), 0600); err != nil {
		t.Fatal(err)
	}
	done := filepath.Join(cwd, "done")
	// This stub runs in the ignored window and deliberately omits --session:
	// its inherited identity must select the original recording for both operations.
	script := "#!/bin/sh\nset -e\nprintf 'AGENT-ONLY-OUTPUT-593\\n'\ncurl --noproxy '*' -fsS " + shellQuote(origin.URL+"/ignored") + "\n" +
		shellQuote(testBinary) + " shell new --managed --detach --cwd " + shellQuote(cwd) + " checks\n" +
		shellQuote(testBinary) + " shell exec --wait 5s checks -- curl --noproxy '*' -fsS " + shellQuote(origin.URL+"/managed") + " > " + shellQuote(done) + "\n"
	if err := os.WriteFile(filepath.Join(bin, "quiet-agent"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	parent, dir, root := startCaptureFixture(t, cwd, "--", "bash", "--noprofile", "--norc", "-i")
	if parent.NetworkStartup != "enabled" {
		t.Fatal("network startup", parent.NetworkStartup)
	}
	sendCapture(t, parent, "quiet-agent")
	var v ManagedExecution
	eventually(t, func() bool { b, _ := os.ReadFile(done); return json.Unmarshal(b, &v) == nil })
	if v.SessionID != parent.ID || v.State != "returned" || v.ExitStatus == nil || *v.ExitStatus != 0 {
		t.Fatal(v)
	}
	s, child, err := findShell(dir, "checks")
	if err != nil {
		t.Fatal(err)
	}
	if s.AutoNetwork != "egress" || !s.Managed {
		t.Fatal("managed membership", s)
	}
	eventually(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(child, "output.bin"))
		return bytes.Contains(b, []byte("MANAGED-HTTP-REPLY"))
	})
	requireCLI(t, root, "stop", parent.ID)
	c, _, err := selectedNetwork(dir, "egress")
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := inspectNetwork(networkSourceDir(dir, networkRef{ID: c.ID, Name: c.Name}), true)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, r := range evidence.Records {
		if r.Kind == "request" {
			seen[r.URL] = true
		}
	}
	if !seen[origin.URL+"/managed"] || seen[origin.URL+"/ignored"] || requests.Load() != 2 {
		t.Fatal("agent exclusion or worker enrollment", seen, requests.Load())
	}
	for _, p := range []string{dir, child} {
		b, _ := os.ReadFile(filepath.Join(p, "output.bin"))
		if bytes.Contains(b, []byte("AGENT-ONLY-OUTPUT-593")) {
			t.Fatal("agent output recorded")
		}
	}
	if shellProcess(s) != "running" {
		t.Fatal("stop terminated managed worker")
	}
}

func TestManagedReturnAdmitsNextCommand(t *testing.T) {
	// The client can receive a return before the worker polls again. Admission
	// must already be open, using the cwd/repository observed at that return.
	f, err := os.CreateTemp(t.TempDir(), "events")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	before, after := t.TempDir(), t.TempDir()
	w := evidenceWriter{events: f, managed: managedRecorder{ready: true, polled: now(), cwd: before, repository: observeRepository(before)}}
	s := Session{ID: "aaaaaaaaaaaaaaaaaaaaaaaa", ParentID: "bbbbbbbbbbbbbbbbbbbbbbbb", ShellName: "checks", Managed: true}
	id := "111111111111111111111111"
	if r := w.submitManaged(s, &managedRequest{ID: id, Argv: []string{"cd", after}}); r.Error != "" {
		t.Fatal(r.Error)
	}
	if r := w.takeManaged(s, &managedRequest{Cwd: before, Repository: observeRepository(before)}); r.Execution == nil {
		t.Fatal(r)
	}
	returnedRepo := observeRepository(after)
	if r := w.finishManaged(s, &managedRequest{ID: id, Status: 0, Cwd: after, Repository: returnedRepo}); r.Error != "" {
		t.Fatal(r.Error)
	}
	// No second takeManaged call has happened yet.
	r := w.submitManaged(s, &managedRequest{ID: "222222222222222222222222", Argv: []string{"pwd"}})
	if r.Error != "" || r.Execution == nil {
		t.Fatalf("completed command still blocks admission: %+v", r)
	}
	if r.Execution.Cwd != after {
		t.Fatalf("next submission uses stale cwd: %q", r.Execution.Cwd)
	}
	if w.managed.repository != returnedRepo {
		t.Fatal("next submission uses stale repository observation")
	}
	if r := w.submitManaged(s, &managedRequest{ID: "333333333333333333333333", Argv: []string{"true"}}); r.Error == "" {
		t.Fatal("second in-flight command admitted")
	}
}

// A recorder that misses a poll deadline (a starved host) must not park the
// worker: the earlier loop did, and the recorder then admitted commands that
// nothing would ever run.
func TestManagedWorkerRetriesTransientRecorderFailures(t *testing.T) {
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	stub := `#!/bin/bash
echo "$1" >> ` + shellQuote(calls) + `
n=$(grep -c "^$1$" ` + shellQuote(calls) + `)
case $1 in
  _managed-next)
    case $n in
      1|2) exit 1;;
      3) printf 'command\0req1\0true\0';;
      *) printf 'closed\0';;
    esac;;
  _managed-return) [ "$n" -eq 1 ] && exit 1;;
esac
exit 0
`
	if e := os.WriteFile(filepath.Join(dir, "recorder"), []byte(stub), 0o700); e != nil {
		t.Fatal(e)
	}
	script := filepath.Join(dir, "managed-shell.sh")
	if e := os.WriteFile(script, []byte(managedShellScript(dir, "0.05")), 0o600); e != nil {
		t.Fatal(e)
	}
	cmd := exec.Command("bash", "--noprofile", "--norc", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if e := cmd.Start(); e != nil {
		t.Fatal(e)
	}
	defer func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	}()
	want := "_managed-next\n_managed-next\n_managed-next\n_managed-return\n_managed-return\n_managed-next\n"
	eventually(t, func() bool {
		b, _ := os.ReadFile(calls)
		return string(b) == want
	})
	time.Sleep(300 * time.Millisecond) // Closed parks the worker; it must not poll again.
	if b, _ := os.ReadFile(calls); string(b) != want {
		t.Fatalf("worker kept polling after closed: %q", b)
	}
}

func TestManagedAdmissionRefusesWhenWorkerStopsPolling(t *testing.T) {
	w := &evidenceWriter{}
	s := Session{Managed: true}
	w.managed.ready = true
	w.managed.polled = now().Add(-2 * managedPollGrace)
	r := w.submitManaged(s, &managedRequest{ID: "111111111111111111111111", Argv: []string{"true"}})
	if !strings.Contains(r.Error, "not polling") || w.managed.pending != "" || len(w.managed.results) != 0 {
		t.Fatalf("stale worker admitted a command: %+v", r)
	}
	if w.queryManaged(s, nil).ManagedReady {
		t.Fatal("stale worker reported ready")
	}
	w.managed.polled = now()
	if !w.queryManaged(s, nil).ManagedReady {
		t.Fatal("polling worker reported not ready")
	}
}
