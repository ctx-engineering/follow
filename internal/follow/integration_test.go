package follow

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

var testBinary string

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "_pressure-recorder" {
		pressureRecorderMain()
		return
	}
	if _, err := exec.LookPath("tmux"); err != nil {
		panic("integration tests require tmux")
	}
	dir, err := os.MkdirTemp("", "follow-test ' ")
	if err != nil {
		panic(err)
	}
	testBinary = filepath.Join(dir, "follow ' cli")
	args := []string{"build", "-race", "-o", testBinary, "../../cmd/follow"}
	if data, err := exec.Command("go", args...).CombinedOutput(); err != nil {
		panic(string(data) + err.Error())
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func cli(root string, args ...string) ([]byte, error) {
	cmd := exec.Command(testBinary, args...)
	cmd.Env = append(os.Environ(), "FOLLOW_DATA_DIR="+root)
	return cmd.CombinedOutput()
}

func fixture(t *testing.T, limit string, command ...string) (Session, string, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "evidence ' $(literal) #{pane_id} %Y")
	args := []string{"start", "--no-network", "--detach", "--max-bytes", limit, "--"}
	data, err := cli(root, append(args, command...)...)
	if err != nil {
		t.Fatalf("start: %s: %v", data, err)
	}
	var result struct {
		Session   Session `json:"session"`
		Directory string  `json:"directory"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err, string(data))
	}
	t.Cleanup(func() {
		log, _ := os.ReadFile(filepath.Join(result.Session.Runtime, "recorder.log"))
		if bytes.Contains(log, []byte("DATA RACE")) {
			t.Errorf("recorder race: %s", log)
		}
		_, _ = cli(root, "terminate", result.Session.ID)
	})
	return result.Session, result.Directory, root
}

func eventually(t *testing.T, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("condition did not become true")
}

func finalized(t *testing.T, dir string) Inspection {
	t.Helper()
	var i Inspection
	eventually(t, func() bool { var err error; i, err = Inspect(dir, true); return err == nil && i.Final != nil })
	return i
}

func TestStopPreservesServiceAndEvidence(t *testing.T) {
	heartbeat := filepath.Join(t.TempDir(), "heartbeat")
	s, dir, root := fixture(t, "1048576", "bash", "-c", `printf 'first\n'; while :; do printf 'tick\n'; printf x >> "$1"; sleep .05; done`, "fixture", heartbeat)
	eventually(t, func() bool { b, _ := os.ReadFile(heartbeat); return len(b) >= 3 })
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			data, err := cli(root, "stop", s.ID)
			if err != nil {
				t.Errorf("stop: %s %v", data, err)
			}
		}()
	}
	wg.Wait()
	i := finalized(t, dir)
	if i.State != "stopped" || i.Integrity != "verified" || i.Completeness != "verified" || !strings.Contains(i.OutputTail, "first\r\n") {
		t.Fatalf("inspection: %+v", i)
	}
	before, _ := os.ReadFile(heartbeat)
	eventually(t, func() bool { b, _ := os.ReadFile(heartbeat); return len(b) > len(before)+2 })
	manifest, _ := os.ReadFile(filepath.Join(dir, "final.json"))
	if data, err := cli(root, "stop", s.ID); err != nil {
		t.Fatalf("repeat stop: %s %v", data, err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "final.json"))
	if !bytes.Equal(manifest, after) {
		t.Fatal("repeat stop mutated final manifest")
	}
	if data, err := cli(root, "terminate", s.ID); err != nil {
		t.Fatalf("terminate: %s %v", data, err)
	}
	i, err := Inspect(dir, true)
	if err != nil || i.Integrity != "verified" || i.Completeness != "verified" {
		t.Fatalf("offline: %+v %v", i, err)
	}
}

func TestImmediateExitAndLiteralArguments(t *testing.T) {
	arg := "quoted ' ; $(echo unsafe) `echo unsafe` λ"
	_, dir, _ := fixture(t, "1048576", "bash", "-c", `printf '%s\n' "$1"; printf '\000\033[31mstderr\033[0m' >&2`, "fixture", arg)
	i := finalized(t, dir)
	expected := arg + "\r\n\x00\x1b[31mstderr\x1b[0m"
	if i.State != "exited" || i.Integrity != "verified" || i.Completeness != "verified" || i.OutputTail != expected {
		t.Fatalf("got %+v, wanted output %q", i, expected)
	}
}

func TestLargeOutputDrainsOnExit(t *testing.T) {
	_, dir, _ := fixture(t, "2097152", "bash", "-c", `head -c 1048576 /dev/zero`)
	i := finalized(t, dir)
	if i.State != "exited" || i.Integrity != "verified" || i.Completeness != "verified" || i.Bytes != 1048576 {
		t.Fatalf("inspection: %+v", i)
	}
}

func TestKilledRecorderIsInterrupted(t *testing.T) {
	heartbeat := filepath.Join(t.TempDir(), "heartbeat")
	s, dir, root := fixture(t, "1048576", "bash", "-c", `while :; do printf x; printf x >> "$1"; sleep .05; done`, "fixture", heartbeat)
	response, err := request(s, "status", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(response.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { _, err := request(s, "status", time.Second); return err != nil })
	i, err := Inspect(dir, false)
	if err != nil || i.State != "interrupted" || i.Final != nil {
		t.Fatalf("inspection: %+v %v", i, err)
	}
	if data, err := cli(root, "stop", s.ID); err == nil {
		t.Fatalf("stop falsely succeeded: %s", data)
	}
	before, _ := os.ReadFile(heartbeat)
	eventually(t, func() bool { b, _ := os.ReadFile(heartbeat); return len(b) > len(before)+2 })
}

func TestByteLimitDoesNotKillService(t *testing.T) {
	heartbeat := filepath.Join(t.TempDir(), "heartbeat")
	s, dir, root := fixture(t, "64", "bash", "-c", `while :; do printf '0123456789abcdef'; printf x >> "$1"; sleep .02; done`, "fixture", heartbeat)
	i := finalized(t, dir)
	if i.State != "incomplete" || i.Bytes != 64 || i.Integrity != "verified" || i.Completeness != "incomplete" {
		t.Fatalf("inspection: %+v", i)
	}
	before, _ := os.ReadFile(heartbeat)
	eventually(t, func() bool { b, _ := os.ReadFile(heartbeat); return len(b) > len(before)+2 })
	if data, err := cli(root, "stop", s.ID); err == nil {
		t.Fatalf("stop falsely succeeded: %s", data)
	}
}

func TestUnexpectedPipeClosure(t *testing.T) {
	s, dir, _ := fixture(t, "1048576", "bash", "-c", "printf running; sleep 60")
	if _, err := tmux(s, "pipe-pane", "-t", s.Pane); err != nil {
		t.Fatal(err)
	}
	i := finalized(t, dir)
	if i.State != "incomplete" || i.Integrity != "verified" || i.Completeness != "incomplete" {
		t.Fatalf("inspection: %+v", i)
	}
}

func TestCorruptionIsReported(t *testing.T) {
	s, dir, root := fixture(t, "1048576", "printf", "hello")
	_ = finalized(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "output.bin"), []byte("other"), 0600); err != nil {
		t.Fatal(err)
	}
	i, err := Inspect(dir, false)
	if err != nil || i.State != "corrupt" {
		t.Fatalf("inspection: %+v %v", i, err)
	}
	if data, err := cli(root, "inspect", "--json", s.ID); err == nil || !bytes.Contains(data, []byte(`"state":"corrupt"`)) {
		t.Fatalf("CLI: %s %v", data, err)
	}
}

func TestDedicatedServerIsolation(t *testing.T) {
	runtime, err := os.MkdirTemp("/tmp", "follow-isolation-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(runtime)
	other := Session{Runtime: runtime}
	if _, err := tmux(other, "new-session", "-d", "-s", "unrelated", "sleep", "60"); err != nil {
		t.Fatal(err)
	}
	defer tmux(other, "kill-server")
	s, _, root := fixture(t, "1048576", "sleep", "60")
	if data, err := cli(root, "terminate", s.ID); err != nil {
		t.Fatalf("terminate: %s %v", data, err)
	}
	if _, err := tmux(other, "has-session", "-t", "unrelated"); err != nil {
		t.Fatal("unrelated server was affected", err)
	}
}

func TestPartialEventsAndWriteFailure(t *testing.T) {
	dir := t.TempDir()
	output, err := os.Create(filepath.Join(dir, "output.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	events, err := os.Create(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	w := evidenceWriter{output: output, events: events}
	if err := w.event(Event{Kind: "capture-started"}); err != nil {
		t.Fatal(err)
	}
	if err := w.chunk([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	if _, err := events.WriteString(`{"schema":1`); err != nil {
		t.Fatal(err)
	}
	count, offset, err := eventPrefix(events.Name())
	if err == nil || count != 2 || offset != 3 {
		t.Fatalf("prefix: %d %d %v", count, offset, err)
	}
	full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer full.Close()
	w.output = full
	if err := w.chunk([]byte("lost")); err == nil {
		t.Fatal("disk failure was ignored")
	}
	if w.offset != 3 || w.seq != 2 {
		t.Fatal("failed write advanced evidence")
	}
}

func TestRejectInvalidIDAndPublicDirectory(t *testing.T) {
	if _, err := sessionDir("/tmp", "../../etc"); err == nil {
		t.Fatal("path traversal accepted")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := privateDir(dir); err == nil {
		t.Fatal("public evidence directory accepted")
	}
}
