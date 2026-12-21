package follow

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMarksTargetsPersistenceAndStopBoundary(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "sleep", "60")
	child := addFixtureShell(t, root, s.ID, "worker", t.TempDir(), "sleep", "60")
	if _, err := cli(root, "rename", s.ID, "marked"); err != nil {
		t.Fatal(err)
	}
	text := "literal ' \" $(not-a-command) #{pane_id} %Y\nsecond line ✓"
	data, err := cli(root, "mark", "--session", "marked", "--kind", "expectation", "--json", text)
	if err != nil {
		t.Fatalf("mark %s %v", data, err)
	}
	var receipt MarkObservation
	if err := json.Unmarshal(data, &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Text != text || receipt.ShellID != s.ID || receipt.Kind != "expectation" || receipt.Seq <= 1 || receipt.Time.IsZero() {
		t.Fatalf("receipt %+v", receipt)
	}
	t.Setenv("FOLLOW_SESSION", s.ID)
	t.Setenv("FOLLOW_SHELL", child.ID)
	if data, err := cli(root, "mark", "--kind", "action", "child action"); err != nil {
		t.Fatalf("inherited mark %s %v", data, err)
	}
	if _, err := cli(root, "mark", "--session", s.ID, "explicit chooses main"); err != nil {
		t.Fatal(err)
	}
	if _, err := cli(root, "stop", s.ID); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if data, err := cli(root, "mark", "too late"); err == nil {
		t.Fatalf("late mark accepted: %s", data)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if !bytes.Equal(before, after) {
		t.Fatal("late mark modified evidence")
	}
	if _, err := cli(root, "terminate", s.ID); err != nil {
		t.Fatal(err)
	}
	data, err = cli(root, "inspect", "--marks", "--json", s.ID)
	if err != nil {
		t.Fatalf("offline inspect %s %v", data, err)
	}
	var i Inspection
	if err := json.Unmarshal(data, &i); err != nil {
		t.Fatal(err)
	}
	if i.Completeness != "verified" || i.MarkCount != 3 || len(i.Shells[0].Marks) != 2 || len(i.Shells[1].Marks) != 1 || i.Shells[0].Marks[0] != receipt {
		t.Fatalf("offline marks %+v", i)
	}
	b := bytes.Replace(before, []byte(`"expectation"`), []byte(`"note"`), 1)
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), b, 0600); err != nil {
		t.Fatal(err)
	}
	i, err = Inspect(dir, false)
	if err != nil || i.State != "corrupt" {
		t.Fatal("mark corruption accepted")
	}
}

func TestMarksConcurrentStopAndValidation(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "sleep", "60")
	for _, args := range [][]string{{"mark", "--session", s.ID, " "}, {"mark", "--session", s.ID, "--kind", "pass", "bad kind"}, {"mark", "--session", s.ID, strings.Repeat("x", markTextLimit+1)}, {"mark", "missing target"}} {
		if data, err := cli(root, args...); err == nil {
			t.Fatalf("invalid mark accepted %s", data)
		}
	}
	const n = 8
	var wg sync.WaitGroup
	accepted := make(chan MarkObservation, n)
	for index := 0; index < n; index++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			data, err := cli(root, "mark", "--session", s.ID, "--json", "mark "+strconv.Itoa(index))
			if err == nil {
				var m MarkObservation
				if err := json.Unmarshal(data, &m); err != nil {
					t.Error(err)
					return
				}
				accepted <- m
			}
		}(index)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		if data, err := cli(root, "stop", s.ID); err != nil {
			t.Errorf("stop %s %v", data, err)
		}
	}()
	wg.Wait()
	close(accepted)
	marks, err := readMarks(dir, s)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]MarkObservation{}
	for _, m := range marks {
		byID[m.ID] = m
	}
	count := 0
	for m := range accepted {
		count++
		if byID[m.ID] != m {
			t.Fatal("acknowledged mark lost at stop")
		}
	}
	if count != len(marks) {
		t.Fatal("unexpected mark acceptance")
	}
	i, err := Inspect(dir, false)
	if err != nil || i.Completeness != "verified" {
		t.Fatalf("racing final %+v %v", i, err)
	}
}

func popupRunning(s Session) bool {
	files, _ := filepath.Glob("/proc/[0-9]*/cmdline")
	for _, p := range files {
		data, _ := os.ReadFile(p)
		cwd, _ := os.Readlink(filepath.Join(filepath.Dir(p), "cwd"))
		if bytes.Contains(data, []byte("\x00_mark-prompt\x00")) && cwd == captureRuntime(s) {
			return true
		}
	}
	return false
}

func TestMarkPopupNeverSendsNotesOrCancelToForeground(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	input := filepath.Join(t.TempDir(), "application-input")
	s, dir, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-c", `stty -echo; printf ready; (while :; do printf tick; sleep .05; done) & while IFS= read -r line; do printf '%s\n' "$line" >> "$1"; done`, "fixture", input)
	client := terminalCLI(t, root, "attach", s.ID)
	eventually(t, func() bool { c, e := terminalClients(s); return e == nil && len(c) == 1 })
	if _, err := client.master.WriteString("ordinary\n"); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { b, _ := os.ReadFile(input); return string(b) == "ordinary\n" })
	if _, err := client.master.WriteString("\x02m"); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return popupRunning(s) })
	before, _ := os.Stat(filepath.Join(dir, "output.bin"))
	injectedPath := filepath.Join(t.TempDir(), "must-not-exist")
	note := "popup literal $(touch " + injectedPath + ") ; #{pane_id} %Y"
	if _, err := client.master.WriteString(note + "\n"); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		m, e := readMarks(dir, s)
		return e == nil && len(m) == 1 && m[0].Text == note && m[0].Source == "popup"
	})
	if _, err := os.Stat(injectedPath); !os.IsNotExist(err) {
		t.Fatal("popup note was executed")
	}
	eventually(t, func() bool {
		f, e := os.Stat(filepath.Join(dir, "output.bin"))
		return e == nil && f.Size() > before.Size()
	})
	if _, err := client.master.WriteString("\n"); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return !popupRunning(s) })
	if _, err := client.master.WriteString("\x02m"); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return popupRunning(s) })
	if _, err := client.master.WriteString("cancel-this\x03"); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return !popupRunning(s) })
	// Native prefix passthrough delivers a literal Ctrl-b followed by m.
	_, _ = client.master.WriteString("\x02m")
	eventually(t, func() bool { return popupRunning(s) })
	_, _ = client.master.WriteString(strings.Repeat("x", 1200) + "\n")
	time.Sleep(100 * time.Millisecond)
	_, _ = client.master.WriteString("\n")
	eventually(t, func() bool { return !popupRunning(s) })
	if _, err := client.master.WriteString("\x02\x02m\n"); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { b, _ := os.ReadFile(input); return string(b) == "ordinary\n\x02m\n" })
	if _, err := cli(root, "stop", s.ID); err != nil {
		t.Fatal(err)
	}
	marks, err := readMarks(dir, s)
	if err != nil || len(marks) != 1 {
		t.Fatalf("cancel stored a mark: %+v %v", marks, err)
	}
	output, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
	if bytes.Contains(output, []byte(note)) || bytes.Contains(output, []byte("cancel-this")) {
		t.Fatal("popup input leaked to recorded terminal")
	}
	if shellProcess(s) != "running" {
		t.Fatal("popup canceled the workload")
	}
}

func TestMarkPopupTargetsChildAndRejectsAfterStop(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "sleep", "60")
	child := addFixtureShell(t, root, s.ID, "child", t.TempDir(), "sleep", "60")
	childDir := filepath.Join(dir, "shells", child.ID)
	client := terminalCLI(t, root, "attach", "--shell", "child", s.ID)
	eventually(t, func() bool { c, e := terminalClients(s); return e == nil && len(c) == 1 })
	_, _ = client.master.WriteString("\x02m")
	eventually(t, func() bool { return popupRunning(child) })
	_, _ = client.master.WriteString("child note\n")
	eventually(t, func() bool {
		m, e := readMarks(childDir, child)
		return e == nil && len(m) == 1 && m[0].ShellID == child.ID
	})
	_, _ = client.master.WriteString("\n")
	eventually(t, func() bool { return !popupRunning(child) })
	if _, err := cli(root, "stop", s.ID); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(childDir, "events.jsonl"))
	_, _ = client.master.WriteString("\x02m")
	eventually(t, func() bool { return popupRunning(child) })
	_, _ = client.master.WriteString("too late\n")
	time.Sleep(100 * time.Millisecond)
	_, _ = client.master.WriteString("\n")
	eventually(t, func() bool { return !popupRunning(child) })
	after, _ := os.ReadFile(filepath.Join(childDir, "events.jsonl"))
	if !bytes.Equal(before, after) {
		t.Fatal("late popup changed evidence")
	}
	mainMarks, err := readMarks(dir, s)
	if err != nil || len(mainMarks) != 0 {
		t.Fatal("child popup marked main")
	}
}

func TestMarkPersistenceFailureLimitsAndDuplicateValidation(t *testing.T) {
	dir := t.TempDir()
	out, err := os.Create(filepath.Join(dir, "output.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	events, err := os.Create(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	s := Session{Schema: 5, ID: "0123456789abcdef01234567"}
	m := Mark{ID: "1123456789abcdef01234567", SessionID: s.ID, ShellID: s.ID, Kind: "note", Text: "test", Actor: "uid:0", Source: "cli"}
	w := evidenceWriter{output: out, events: events}
	if err := w.event(Event{Kind: "capture-started"}); err != nil {
		t.Fatal(err)
	}
	r := w.recordMark(s, &m)
	if r.Error != "" || r.Mark == nil {
		t.Fatal("mark not acknowledged")
	}
	if r := w.recordMark(s, &m); r.Error == "" {
		t.Fatal("duplicate accepted")
	}
	m.ID = "2123456789abcdef01234567"
	w.markBytes = markByteLimit
	if r := w.recordMark(s, &m); r.Error == "" {
		t.Fatal("unbounded marks")
	}
	w.markBytes = 0
	out.Close()
	if r := w.recordMark(s, &m); r.Error == "" || r.Mark != nil || w.markFailure == "" {
		t.Fatal("sync failure acknowledged")
	}
	s.Schema = 4
	if r := w.recordMark(s, &m); r.Error == "" {
		t.Fatal("legacy recorder accepted mark")
	}
}

func TestConfigurableMarkKeyPreservesDetach(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	root := filepath.Join(t.TempDir(), "evidence")
	data, err := cli(root, "start", "--no-network", "--detach", "--mark-key", "M", "--", "sleep", "60")
	if err != nil {
		t.Fatalf("start %s %v", data, err)
	}
	var result struct {
		Session Session `json:"session"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = cli(root, "terminate", result.Session.ID) })
	keys, err := tmux(result.Session, "list-keys", "-T", "prefix", "M")
	if err != nil || !strings.Contains(keys, "display-popup") {
		t.Fatalf("mark key %s %v", keys, err)
	}
	keys, err = tmux(result.Session, "list-keys", "-T", "prefix", "d")
	if err != nil || !strings.Contains(keys, "detach-client") {
		t.Fatal("mark key replaced detach")
	}
	if data, err := cli(root, "start", "--no-network", "--detach", "--mark-key", "d"); err == nil {
		t.Fatalf("reserved key accepted %s", data)
	}
}

func TestReadonlyViewerCannotOpenMarkPopup(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "sleep", "60")
	viewer := terminalCLI(t, root, "attach", "--read-only", s.ID)
	eventually(t, func() bool { c, e := terminalClients(s); return e == nil && len(c) == 1 && c[0].ReadOnly })
	if _, err := viewer.master.WriteString("\x02mviewer mark\n"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if popupRunning(s) {
		t.Fatal("read-only viewer opened a writing popup")
	}
	m, err := readMarks(dir, s)
	if err != nil || len(m) != 0 {
		t.Fatal("read-only viewer wrote a mark")
	}
}
