package follow

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"
)

func killRecoveryRecorder(t *testing.T, s Session, dir string) {
	t.Helper()
	status, err := request(s, "status", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(status.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		unlock, err := recorderLock(dir, false)
		if err == nil {
			unlock()
		}
		return err == nil
	})
}

func recoveryFixture(t *testing.T) (Session, string, string) {
	t.Helper()
	s, dir, root := fixture(t, "1048576", "bash", "-c", "printf abcdefghij; sleep 30")
	eventually(t, func() bool { b, _ := os.ReadFile(filepath.Join(dir, "output.bin")); return string(b) == "abcdefghij" })
	killRecoveryRecorder(t, s, dir)
	return s, dir, root
}

func saveRecoveryEvents(t *testing.T, dir string, events []Event, tail string) []byte {
	t.Helper()
	var b bytes.Buffer
	for index, e := range events {
		e.Schema, e.Seq, e.Time = schemaVersion, int64(index+1), now()
		if err := json.NewEncoder(&b).Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	b.WriteString(tail)
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), b.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func recoverySources(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() {
			if e.Name() == "recovered" || strings.HasPrefix(e.Name(), ".recover-") {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(e.Name(), ".") {
			return nil
		}
		h, _, err := digest(path)
		if err != nil {
			return err
		}
		files[path] = h
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func TestRecoveryPartialEvidenceAndDryRun(t *testing.T) {
	for _, test := range []struct {
		name, tail string
		output     string
		extra      []Event
		want       int64
		reason     string
	}{
		{name: "partial-json", tail: `{"schema":1,"seq":4`, output: "abcdefghij-unindexed", want: 10, reason: "partial"},
		{name: "missing-output", output: "abcdefg", want: 4, reason: "extends beyond"},
		{name: "bad-sequence", output: "abcdefghij", extra: []Event{{Kind: "unknown"}}, want: 10, reason: "unknown"},
		{name: "missing-newline", output: "abcdefghij", tail: `{"schema":1,"seq":4,"kind":"capture-ended"}`, want: 10, reason: "partial"},
		{name: "oversized-record", output: "abcdefghij", tail: strings.Repeat("x", 70<<10), want: 10, reason: "oversized"},
	} {
		t.Run(test.name, func(t *testing.T) {
			s, dir, root := recoveryFixture(t)
			if err := os.WriteFile(filepath.Join(dir, "output.bin"), []byte(test.output), 0600); err != nil {
				t.Fatal(err)
			}
			events := []Event{{Kind: "capture-started"}, {Kind: "output", Offset: 0, Length: 4}, {Kind: "output", Offset: 4, Length: 6}}
			saveRecoveryEvents(t, dir, append(events, test.extra...), test.tail)
			for _, name := range []string{"final.json", "recording-final.json"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(`{"schema":`), 0600); err != nil {
					t.Fatal(err)
				}
			}
			before := recoverySources(t, dir)
			data, err := cli(root, "recover", "--dry-run", "--json", s.ID)
			if err != nil {
				t.Fatalf("dry run: %s %v", data, err)
			}
			var report RecoveryReport
			if err := json.Unmarshal(data, &report); err != nil {
				t.Fatal(err)
			}
			if len(report.Shells) != 1 || report.Shells[0].OutputBytes != test.want || !strings.Contains(report.Shells[0].Reason, test.reason) {
				t.Fatalf("report %+v", report)
			}
			if _, err := os.Stat(filepath.Join(dir, "recovered")); !os.IsNotExist(err) {
				t.Fatal("dry run published snapshot")
			}
			if _, err := recoverRecording(dir, false); err != nil {
				t.Fatal(err)
			}
			i, _, err := inspectRecovered(dir, true)
			if err != nil || i.Integrity != "verified" || i.Completeness != "incomplete" || i.OutputTail != test.output[:test.want] {
				t.Fatalf("inspection %+v %v", i, err)
			}
			if !reflect.DeepEqual(before, recoverySources(t, dir)) {
				t.Fatal("source evidence changed")
			}
			if paneExited(s) {
				t.Fatal("recovery killed workload")
			}
			// A second recovery returns exactly the same sealed result.
			first, _, _ := digest(filepath.Join(recoveryPath(dir), "final.json"))
			_, firstReport, _ := inspectRecovered(dir, false)
			again, err := recoverRecording(dir, false)
			second, _, _ := digest(filepath.Join(recoveryPath(dir), "final.json"))
			if err != nil || first != second || !reflect.DeepEqual(firstReport, again) {
				t.Fatalf("repeat recovery changed snapshot: %v", err)
			}
		})
	}
}

func TestRecoveryRefusesLivePausedAndLegacyRecorders(t *testing.T) {
	s, dir, _ := fixture(t, "1048576", "sleep", "30")
	status, err := request(s, "status", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	before := recoverySources(t, dir)
	pausedRecorder := false
	t.Cleanup(func() {
		if pausedRecorder {
			_ = syscall.Kill(status.PID, syscall.SIGCONT)
		}
	})
	for _, paused := range []bool{false, true} {
		if paused {
			if err := syscall.Kill(status.PID, syscall.SIGSTOP); err != nil {
				t.Fatal(err)
			}
			pausedRecorder = true
		}
		started := time.Now()
		if _, err := recoverRecording(dir, false); err == nil || !strings.Contains(err.Error(), "busy") {
			t.Fatalf("live recorder accepted: %v", err)
		}
		if time.Since(started) > time.Second {
			t.Fatal("recovery waited for unresponsive writer")
		}
	}
	_ = syscall.Kill(status.PID, syscall.SIGCONT)
	pausedRecorder = false
	if !reflect.DeepEqual(before, recoverySources(t, dir)) {
		t.Fatal("refusal changed evidence")
	}
	killRecoveryRecorder(t, s, dir)
	s.Schema = 6
	if err := atomicJSON(filepath.Join(dir, "session.json"), s); err != nil {
		t.Fatal(err)
	}
	if _, err := recoverRecording(dir, false); err == nil || !strings.Contains(err.Error(), "schema 7") {
		t.Fatalf("legacy ownership guessed: %v", err)
	}
}

func TestRecoveryMultipleShellsAndOfflineInspection(t *testing.T) {
	s, dir, root := recoveryFixture(t)
	child := addFixtureShell(t, root, s.ID, "peer", t.TempDir(), "bash", "-c", "printf peer; sleep 30")
	childDir := filepath.Join(dir, "shells", child.ID)
	eventually(t, func() bool { b, _ := os.ReadFile(filepath.Join(childDir, "output.bin")); return string(b) == "peer" })
	if _, err := recoverRecording(dir, false); err == nil || !strings.Contains(err.Error(), "peer") {
		t.Fatalf("live peer accepted: %v", err)
	}
	killRecoveryRecorder(t, child, childDir)
	if data, err := cli(root, "rename", s.ID, "recovery-demo"); err != nil {
		t.Fatalf("rename: %s %v", data, err)
	}
	before := recoverySources(t, dir)
	// Private server loss and runtime removal model reboot cleanup without touching
	// the host or any unrelated server. Recorder lifetime locks live with evidence.
	if _, err := tmux(s, "kill-server"); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(s.Runtime); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FOLLOW_SESSION", s.ID)
	t.Setenv("FOLLOW_SHELL", child.ID)
	if data, err := cli(root, "recover"); err != nil {
		t.Fatalf("implicit recover: %s %v", data, err)
	}
	data, err := cli(root, "inspect", "--recovered", "--json", "--output", "recovery-demo")
	if err != nil {
		t.Fatalf("inspect: %s %v", data, err)
	}
	var i Inspection
	if err := json.Unmarshal(data, &i); err != nil {
		t.Fatal(err)
	}
	if len(i.Shells) != 2 || i.Shells[0].OutputTail != "abcdefghij" || i.Shells[1].OutputTail != "peer" || i.State != "incomplete" || i.Alias != "recovery-demo" {
		t.Fatalf("snapshot %+v", i)
	}
	if !reflect.DeepEqual(before, recoverySources(t, dir)) {
		t.Fatal("offline recovery changed originals")
	}
}

func TestRecoveryRetainsCommandsAndSelectionMarks(t *testing.T) {
	s, dir, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	readyCommands(t, s, dir)
	sendCommand(t, s, "printf 'recovery-output\\n'")
	commandRows(t, dir, 1, true)
	if data, err := cli(root, "mark", "--session", s.ID, "--kind", "expectation", "--output-start", "0", "--output-end", "4", "surviving mark"); err != nil {
		t.Fatalf("mark: %s %v", data, err)
	}
	killRecoveryRecorder(t, s, dir)
	f, err := os.OpenFile(filepath.Join(dir, "events.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(`{"kind":"command-start"`)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := recoverRecording(dir, false); err != nil {
		t.Fatal(err)
	}
	data, err := cli(root, "inspect", "--recovered", "--commands", "--marks", "--json", s.ID)
	if err != nil {
		t.Fatalf("inspect: %s %v", data, err)
	}
	var i Inspection
	if err := json.Unmarshal(data, &i); err != nil {
		t.Fatal(err)
	}
	if len(i.Commands) != 1 || i.Commands[0].State != "returned" || i.CommandMetadata.Coverage != "gapped" || len(i.Marks) != 1 || len(i.Marks[0].SelectedOutput) != 4 {
		t.Fatalf("recovered metadata: %+v", i)
	}
}

func TestRecoveryRejectsAmbiguityAndCorruptSnapshot(t *testing.T) {
	_, dir, _ := recoveryFixture(t)
	before := recoverySources(t, dir)
	unlock, err := nonblockingLock(filepath.Join(dir, ".session.lock"), false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := recoverRecording(dir, false); err == nil {
		t.Fatal("concurrent lifecycle lock ignored")
	}
	unlock()
	if !reflect.DeepEqual(before, recoverySources(t, dir)) {
		t.Fatal("lock refusal mutated evidence")
	}
	// No start event means there is no trustworthy event prefix to recover.
	original, _ := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte("broken\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := recoverRecording(dir, false); err == nil {
		t.Fatal("fabricated capture start")
	}
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), original, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := recoverRecording(dir, false); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(recoveryPath(dir), "output.bin")
	if err := os.WriteFile(path, []byte("tampered"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := inspectRecovered(dir, false); err == nil {
		t.Fatal("snapshot corruption accepted")
	}
	if _, err := recoverRecording(dir, false); err == nil {
		t.Fatal("corrupt snapshot replaced")
	}
	got, _ := os.ReadFile(path)
	if string(got) != "tampered" {
		t.Fatal("corruption hidden by rewrite")
	}
}

func TestRecoveryRejectsFinalizedAndUnsafeInput(t *testing.T) {
	s, dir, root := fixture(t, "1048576", "sleep", "30")
	if data, err := cli(root, "stop", s.ID); err != nil {
		t.Fatalf("stop: %s %v", data, err)
	}
	eventually(t, func() bool {
		unlock, err := recorderLock(dir, false)
		if err == nil {
			unlock()
		}
		return err == nil
	})
	if _, err := recoverRecording(dir, false); err == nil || !strings.Contains(err.Error(), "already finalized") {
		t.Fatalf("finalized recovery: %v", err)
	}
	other := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(other, 0600); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if f, _, err := recoveryFile(other); err == nil {
		f.Close()
		t.Fatal("FIFO accepted")
	}
	if time.Since(started) > time.Second {
		t.Fatal("FIFO blocked scanner")
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Join(dir, "output.bin"), link); err != nil {
		t.Fatal(err)
	}
	if f, _, err := recoveryFile(link); err == nil {
		f.Close()
		t.Fatal("symlink accepted")
	}
	if _, err := recorderLock(t.TempDir(), false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing ownership guessed: %v", err)
	}
}

func TestRecoveryPublicationFailureAndOriginalBoundary(t *testing.T) {
	s, dir, _ := fixture(t, "1048576", "sleep", "30")
	if _, err := request(s, "stop", 3*time.Second); err != nil {
		t.Fatal(err)
	}
	finalized(t, dir)
	eventually(t, func() bool {
		unlock, err := recorderLock(dir, false)
		if err == nil {
			unlock()
		}
		return err == nil
	})
	before := recoverySources(t, dir)
	fail := errors.New("simulated publication I/O failure")
	if _, err := recoverWithPublisher(dir, false, func(staging, destination string) error {
		// Finalized candidate exists only inside the private staging tree.
		if _, err := os.Stat(filepath.Join(staging, s.ID, "final.json")); err != nil {
			t.Fatal(err)
		}
		return fail
	}); !errors.Is(err, fail) {
		t.Fatalf("publication failure: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "recovered")); !os.IsNotExist(err) {
		t.Fatal("failed publication became visible")
	}
	staging, _ := filepath.Glob(filepath.Join(dir, ".recover-*"))
	if len(staging) != 0 {
		t.Fatal("failed staging leaked")
	}
	if !reflect.DeepEqual(before, recoverySources(t, dir)) {
		t.Fatal("failure changed originals")
	}
	if _, err := recoverRecording(dir, false); err != nil {
		t.Fatal(err)
	}
	i, _, err := inspectRecovered(dir, false)
	if err != nil || i.Final.Boundary != nil || i.Completeness != "incomplete" {
		t.Fatalf("inherited original success proof: %+v %v", i, err)
	}
	// Missing final manifests and a complete-looking fence cannot upgrade recovery.
	if !reflect.DeepEqual(before, recoverySources(t, dir)) {
		t.Fatal("recovery changed original boundary")
	}
}

func TestRecoveryStopsAtInvalidMetadata(t *testing.T) {
	s, dir, _ := recoveryFixture(t)
	badMark := &Mark{ID: "0123456789abcdef01234567", SessionID: s.ID, ShellID: "ffffffffffffffffffffffff", Kind: "note", Text: "wrong owner", Actor: "uid:0", Source: "cli"}
	for _, e := range []Event{
		{Kind: "mark", Offset: 4, Mark: badMark},
		{Kind: "command-return", Command: &CommandEvent{ID: 99, Invocation: 1}},
		{Kind: "output", Offset: 4, Length: int(^uint(0) >> 1)},
	} {
		saveRecoveryEvents(t, dir, []Event{{Kind: "capture-started"}, {Kind: "output", Length: 4}, e, {Kind: "output", Offset: 4, Length: 6}}, "")
		p, err := scanRecovery(dir, s)
		if err != nil || p.OutputBytes != 4 || p.Events != 2 {
			t.Fatalf("invalid metadata skipped: %+v %v", p, err)
		}
	}
}
