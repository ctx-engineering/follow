package follow

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func shellMenuRunning(s Session) bool {
	files, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, p := range files {
		data, _ := os.ReadFile(p)
		cwd, _ := os.Readlink(filepath.Join(filepath.Dir(p), "cwd"))
		if bytes.Contains(data, []byte("\x00_shell-menu\x00")) && cwd == s.Runtime {
			return true
		}
	}
	return false
}

func clientSession(t *testing.T, s Session) string {
	t.Helper()
	clients, err := terminalClients(s)
	if err != nil || len(clients) != 1 {
		return ""
	}
	return clients[0].Session
}

func TestShellMenuFromBusyShell(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	work := t.TempDir()
	// The recorded main shell is busy, like a running server: it cannot take typed commands.
	s, dir, root := fixture(t, "1048576", "bash", "-c", `cd "$1"; printf 'server listening\n'; sleep 120`, "fixture", work)
	client := terminalCLI(t, root, "attach", s.ID)
	eventually(t, func() bool { return clientSession(t, s) == "follow" })
	open := func() {
		t.Helper()
		_, _ = client.master.WriteString("\x02s")
		eventually(t, func() bool { return shellMenuRunning(s) })
	}

	// Create a shell: name, then accept the current pane directory.
	open()
	_, _ = client.master.WriteString("n")
	time.Sleep(100 * time.Millisecond)
	_, _ = client.master.WriteString("api\r")
	time.Sleep(100 * time.Millisecond)
	_, _ = client.master.WriteString("\r")
	eventually(t, func() bool { return !shellMenuRunning(s) })
	api, apiDir, err := findShell(dir, "api")
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return clientSession(t, s) == tmuxSession(api) })
	if cwd, _ := tmux(api, "display-message", "-p", "-t", api.Pane, "#{pane_current_path}"); strings.TrimSpace(cwd) != work {
		t.Fatalf("new shell cwd %q, want pane directory %q", cwd, work)
	}

	// A duplicate name is reported and nothing is created.
	open()
	_, _ = client.master.WriteString("n")
	time.Sleep(100 * time.Millisecond)
	_, _ = client.master.WriteString("api\r")
	time.Sleep(100 * time.Millisecond)
	_, _ = client.master.WriteString("\r")
	time.Sleep(300 * time.Millisecond)
	if !shellMenuRunning(s) {
		t.Fatal("duplicate name closed the menu instead of reporting an error")
	}
	if rows := shellRows(t, root, s.ID); len(rows) != 2 {
		t.Fatalf("duplicate created a shell: %v", rows)
	}
	// The current shell cannot be terminated from the menu.
	_, _ = client.master.WriteString("x")
	time.Sleep(200 * time.Millisecond)
	if shellProcess(api) != "running" {
		t.Fatal("current shell terminated")
	}
	// Switch back to main with its number.
	_, _ = client.master.WriteString("1")
	eventually(t, func() bool { return !shellMenuRunning(s) })
	eventually(t, func() bool { return clientSession(t, s) == "follow" })

	// Terminate api from main after confirmation; main stays untouched.
	open()
	_, _ = client.master.WriteString("j")
	time.Sleep(100 * time.Millisecond)
	_, _ = client.master.WriteString("x")
	time.Sleep(100 * time.Millisecond)
	_, _ = client.master.WriteString("y")
	deadline := time.Now().Add(5 * time.Second)
	for shellProcess(api) == "running" && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if shellProcess(api) == "running" {
		list, _ := cli(root, "shell", "list", s.ID)
		t.Fatalf("api not terminated; menu running=%v client=%q list=%s", shellMenuRunning(s), clientSession(t, s), list)
	}
	if i, err := inspectSingle(apiDir, false); err != nil || i.State == "recording" {
		t.Fatalf("terminated shell still recording: %+v %v", i.State, err)
	}
	_, _ = client.master.WriteString("q")
	eventually(t, func() bool { return !shellMenuRunning(s) })
	if clientSession(t, s) != "follow" || shellProcess(s) != "running" {
		t.Fatal("main shell or client disturbed")
	}
	// Esc closes without any action.
	open()
	_, _ = client.master.WriteString("\x1b")
	eventually(t, func() bool { return !shellMenuRunning(s) })
	if clientSession(t, s) != "follow" {
		t.Fatal("escape switched shells")
	}
}

// Agent-managed shells (for example environment services started by an
// artifact run) are entered natively with tmux input disabled: the human
// watches, scrolls, selects and comments, but no key reaches the shell.
func TestShellMenuEntersManagedShellViewOnly(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, _, root := fixture(t, "1048576", "bash", "-c", `printf 'main busy\n'; sleep 120`)
	worker := managedFixtureShell(t, root, s.ID, t.TempDir(), "svc")
	managedExec(t, root, worker, "bash", "-c", "printf 'svc ready on 4100\\n'")
	managedExec(t, root, worker, "bash", "-c", "printf 'svc second line\\n'")
	if off, _ := tmux(worker, "display-message", "-p", "-t", worker.Pane, "#{pane_input_off}"); strings.TrimSpace(off) != "1" {
		t.Fatalf("managed pane input not disabled: %q", off)
	}
	client := terminalCLI(t, root, "attach", s.ID)
	eventually(t, func() bool { return clientSession(t, s) == "follow" })
	_, _ = client.master.WriteString("\x02s")
	eventually(t, func() bool { return shellMenuRunning(s) && client.seen("agent: view only") })
	_, _ = client.master.WriteString("2")
	eventually(t, func() bool { return clientSession(t, s) == tmuxSession(worker) })
	eventually(t, func() bool { return client.seen("svc (agent-managed: view only)") })
	// Typing, Enter and Ctrl-C are dropped; the worker keeps serving the agent.
	_, _ = client.master.WriteString("zz\r\x03")
	time.Sleep(300 * time.Millisecond)
	if v := managedExec(t, root, worker, "bash", "-c", "printf 'still ok\\n'"); v.ExitStatus == nil || *v.ExitStatus != 0 {
		t.Fatalf("managed worker disturbed: %+v", v)
	}
	if out, _ := tmux(worker, "capture-pane", "-p", "-t", worker.Pane); strings.Contains(out, "zz") {
		t.Fatalf("typed input reached managed shell:\n%s", out)
	}

	// Select a line natively and comment with Ctrl-b m; a waiting agent wakes.
	type waitResult struct {
		out []byte
		err error
	}
	waiter := make(chan waitResult, 1)
	go func() {
		out, err := cli(root, "debug", "marks", "--session", s.ID, "--kind", "comment", "--after", "now", "--wait", "20s")
		waiter <- waitResult{out, err}
	}()
	time.Sleep(700 * time.Millisecond) // let the waiter take its baseline
	if _, err := tmux(worker, "set-window-option", "-t", worker.Pane, "mode-keys", "emacs"); err != nil {
		t.Fatal(err)
	}
	selectNativeText(t, worker, 1, 0, len("svc second line"))
	client.resetOutput()
	_, _ = client.master.WriteString("\x02m")
	eventually(t, func() bool { return popupRunning(worker) && client.seen("Type: COMMENT") })
	_, _ = client.master.WriteString("why only one more line?\r")
	var got struct {
		Marks []struct {
			Kind           string       `json:"kind"`
			Text           string       `json:"text"`
			Shell          string       `json:"shell"`
			Selection      *OutputRange `json:"selection"`
			SelectedOutput string       `json:"selected_output"`
		} `json:"marks"`
		NextAfter string `json:"next_after"`
		TimedOut  bool   `json:"timed_out"`
	}
	select {
	case w := <-waiter:
		if w.err != nil || json.Unmarshal(w.out, &got) != nil {
			t.Fatalf("waiter: %v %s", w.err, w.out)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("waiting agent was not woken by the comment")
	}
	if len(got.Marks) != 1 || got.Marks[0].Kind != "comment" || got.Marks[0].Shell != "svc" || got.Marks[0].Text != "why only one more line?" || got.Marks[0].Selection == nil || got.Marks[0].SelectedOutput != "svc second line" || got.TimedOut || got.NextAfter == "" {
		t.Fatalf("unexpected comment delivery: %+v", got)
	}
	_, _ = client.master.WriteString("\r")
	eventually(t, func() bool { return !popupRunning(worker) })
	_, _ = tmux(worker, "send-keys", "-t", worker.Pane, "-X", "cancel")
	// Re-arming from next_after times out cleanly when nothing new arrives.
	out, err := cli(root, "debug", "marks", "--session", s.ID, "--kind", "comment", "--after", got.NextAfter, "--wait", "1s")
	var again struct {
		Marks     []json.RawMessage `json:"marks"`
		NextAfter string            `json:"next_after"`
		TimedOut  bool              `json:"timed_out"`
	}
	if err != nil || json.Unmarshal(out, &again) != nil || len(again.Marks) != 0 || !again.TimedOut || again.NextAfter != got.NextAfter {
		t.Fatalf("re-armed wait: %v %s", err, out)
	}

	// Ctrl-b s still works from the managed shell: go back to main.
	_, _ = client.master.WriteString("\x02s")
	eventually(t, func() bool { return shellMenuRunning(s) })
	_, _ = client.master.WriteString("1")
	eventually(t, func() bool { return clientSession(t, s) == "follow" })
}

func TestDebugMarksAfterContinuation(t *testing.T) {
	s, _, root := fixture(t, "1048576", "bash", "-c", `printf 'ready\n'; sleep 120`)
	comment := func(text string) string {
		var m MarkObservation
		if err := json.Unmarshal(requireCLI(t, root, "mark", "--session", s.ID, "--kind", "comment", "--json", text), &m); err != nil {
			t.Fatal(err)
		}
		return m.ID
	}
	read := func(args ...string) (ids []string, next string) {
		var page struct {
			Marks     []MarkObservation `json:"marks"`
			NextAfter string            `json:"next_after"`
		}
		b := requireCLI(t, root, append([]string{"debug", "marks", "--session", s.ID, "--kind", "comment"}, args...)...)
		if err := json.Unmarshal(b, &page); err != nil {
			t.Fatal(err, string(b))
		}
		for _, m := range page.Marks {
			ids = append(ids, m.ID)
		}
		return ids, page.NextAfter
	}
	if ids, next := read("--after", "now"); len(ids) != 0 || next != "start" {
		t.Fatalf("empty now: %v %q", ids, next)
	}
	first := comment("first")
	requireCLI(t, root, "mark", "--session", s.ID, "--kind", "note", "not a comment")
	second := comment("second")
	if ids, next := read("--after", "start"); strings.Join(ids, ",") != first+","+second || next != second {
		t.Fatalf("after start, oldest first: %v %q", ids, next)
	}
	if ids, next := read("--after", first); strings.Join(ids, ",") != second || next != second {
		t.Fatalf("after first: %v %q", ids, next)
	}
	// A page bounded by --limit continues from the newest mark it returned.
	if ids, next := read("--after", "start", "--limit", "1"); strings.Join(ids, ",") != first || next != first {
		t.Fatalf("bounded page: %v %q", ids, next)
	}
	if _, err := cli(root, "debug", "marks", "--session", s.ID, "--wait", "1s"); err == nil {
		t.Fatal("--wait without --after accepted")
	}
}

// A dead pane has no current path, so tmux expands pane_current_path to
// nothing. The menu is most needed then, to leave a shell that died (for
// example one killed under memory pressure), and it used to fail silently.
func TestShellMenuWorksFromDeadPane(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, _, root := fixture(t, "1048576", "bash", "-c", `printf 'main busy\n'; sleep 120`)
	worker := managedFixtureShell(t, root, s.ID, t.TempDir(), "svc")
	managedExec(t, root, worker, "bash", "-c", "printf 'svc ready\\n'")
	client := terminalCLI(t, root, "attach", s.ID)
	eventually(t, func() bool { return clientSession(t, s) == "follow" })
	_, _ = client.master.WriteString("\x02s")
	eventually(t, func() bool { return shellMenuRunning(s) })
	_, _ = client.master.WriteString("2")
	eventually(t, func() bool { return clientSession(t, s) == tmuxSession(worker) })

	pid, err := tmux(worker, "display-message", "-p", "-t", worker.Pane, "#{pane_pid}")
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(strings.TrimSpace(pid))
	if n <= 0 {
		t.Fatalf("pane pid %q", pid)
	}
	_ = syscall.Kill(n, syscall.SIGTERM)
	eventually(t, func() bool {
		dead, _ := tmux(worker, "display-message", "-p", "-t", worker.Pane, "#{pane_dead}")
		return strings.TrimSpace(dead) == "1"
	})
	if path, _ := tmux(worker, "display-message", "-p", "-t", worker.Pane, "#{pane_current_path}"); strings.TrimSpace(path) != "" {
		t.Skipf("this tmux still reports a path for a dead pane: %q", path)
	}
	_, _ = client.master.WriteString("\x02s")
	eventually(t, func() bool { return shellMenuRunning(s) })
	_, _ = client.master.WriteString("1")
	eventually(t, func() bool { return clientSession(t, s) == "follow" })
}
