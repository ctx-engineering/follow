package follow

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

func addFixtureShell(t *testing.T, root, parent, name, cwd string, command ...string) Session {
	t.Helper()
	args := []string{"shell", "new", "--detach", "--session", parent, "--cwd", cwd, name, "--"}
	data, err := cli(root, append(args, command...)...)
	if err != nil {
		t.Fatalf("new shell: %s %v", data, err)
	}
	var s Session
	if err := json.Unmarshal(data, &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestMultipleShellsStopAndOfflineIntegrity(t *testing.T) {
	work := t.TempDir()
	heartbeat := filepath.Join(work, "heartbeat")
	main, dir, root := fixture(t, "1048576", "bash", "-c", `printf main-output; sleep 60`)
	child := addFixtureShell(t, root, main.ID, "api", work, "bash", "-c", `printf '%s|%s|%s' "$FOLLOW_SESSION" "$FOLLOW_SHELL" "$PWD"; while :; do printf x >> "$1"; sleep .05; done`, "fixture", heartbeat)
	if child.ID == main.ID || child.Pane == main.Pane || child.Runtime != main.Runtime || child.ParentID != main.ID {
		t.Fatal("invalid shell ownership")
	}
	eventually(t, func() bool { b, _ := os.ReadFile(heartbeat); return len(b) > 2 })
	if data, err := cli(root, "shell", "list", "--json", main.ID); err != nil || !bytes.Contains(data, []byte(child.ID)) {
		t.Fatalf("list %s %v", data, err)
	}
	if data, err := cli(root, "stop", main.ID); err != nil {
		t.Fatalf("stop %s %v", data, err)
	}
	i, err := Inspect(dir, true)
	if err != nil || len(i.Shells) != 2 || i.Completeness != "verified" || i.RecordingFinal == nil {
		t.Fatalf("aggregate: %+v %v", i, err)
	}
	if i.Shells[0].OutputTail != "main-output" || i.Shells[1].OutputTail != main.ID+"|"+child.ID+"|"+work {
		t.Fatalf("mixed shell streams: %+v", i.Shells)
	}
	before, _ := os.ReadFile(heartbeat)
	eventually(t, func() bool { b, _ := os.ReadFile(heartbeat); return len(b) > len(before)+2 })
	manifest, _ := os.ReadFile(filepath.Join(dir, "recording-final.json"))
	if data, err := cli(root, "stop", main.ID); err != nil {
		t.Fatalf("repeat stop %s %v", data, err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "recording-final.json"))
	if !bytes.Equal(manifest, after) {
		t.Fatal("repeat stop changed recording manifest")
	}
	if data, err := cli(root, "shell", "new", "--session", main.ID, "--detach", "late", "--", "true"); err == nil {
		t.Fatalf("joined stopped recording: %s", data)
	}
	if data, err := cli(root, "terminate", main.ID); err != nil {
		t.Fatalf("terminate %s %v", data, err)
	}
	i, err = Inspect(dir, false)
	if err != nil || i.Completeness != "verified" {
		t.Fatalf("offline: %+v %v", i, err)
	}
	childDir := filepath.Join(dir, "shells", child.ID)
	if err := os.WriteFile(filepath.Join(childDir, "output.bin"), []byte("tamper"), 0600); err != nil {
		t.Fatal(err)
	}
	i, err = Inspect(dir, false)
	if err != nil || i.State != "corrupt" || i.Completeness != "failed" {
		t.Fatalf("accepted corrupt child: %+v %v", i, err)
	}
}

func TestShellExitAndTerminationLeavePeersAlive(t *testing.T) {
	main, dir, root := fixture(t, "1048576", "sleep", "60")
	short := addFixtureShell(t, root, main.ID, "short", t.TempDir(), "printf", "short-output")
	eventually(t, func() bool {
		i, e := inspectSingle(filepath.Join(dir, "shells", short.ID), false)
		return e == nil && i.State == "exited"
	})
	peer := addFixtureShell(t, root, main.ID, "worker", t.TempDir(), "sleep", "60")
	if data, err := cli(root, "shell", "terminate", "--session", main.ID, "main"); err != nil {
		t.Fatalf("terminate main: %s %v", data, err)
	}
	if shellProcess(peer) != "running" {
		t.Fatal("terminating main killed peer")
	}
	_ = addFixtureShell(t, root, main.ID, "later", t.TempDir(), "sleep", "60")
	if data, err := cli(root, "stop", main.ID); err != nil {
		t.Fatalf("stop after main termination: %s %v", data, err)
	}
	i, err := Inspect(dir, false)
	if err != nil || len(i.Shells) != 4 || i.Completeness != "verified" {
		t.Fatalf("shell lifecycle: %+v %v", i, err)
	}
}

func TestFailedRecorderDoesNotPreventPeerFinalization(t *testing.T) {
	main, dir, root := fixture(t, "1048576", "sleep", "60")
	child := addFixtureShell(t, root, main.ID, "broken", t.TempDir(), "sleep", "60")
	status, err := request(child, "status", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(status.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { _, err := request(child, "status", time.Second); return err != nil })
	if data, err := cli(root, "stop", main.ID); err == nil {
		t.Fatalf("failed member claimed success: %s", data)
	}
	i, err := Inspect(dir, false)
	if err != nil || i.State != "incomplete" || i.Completeness == "verified" || i.Shells[0].Completeness != "verified" {
		t.Fatalf("partial stop: %+v %v", i, err)
	}
	if shellProcess(main) != "running" || shellProcess(child) != "running" {
		t.Fatal("recording failure killed workload")
	}
}

func TestShellCreationSerializedWithStop(t *testing.T) {
	main, dir, root := fixture(t, "1048576", "sleep", "60")
	var wg sync.WaitGroup
	var newErr, stopErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, newErr = cli(root, "shell", "new", "--session", main.ID, "--detach", "racing", "--", "sleep", "60")
	}()
	go func() { defer wg.Done(); _, stopErr = cli(root, "stop", main.ID) }()
	wg.Wait()
	if stopErr != nil {
		t.Fatal(stopErr)
	}
	i, err := Inspect(dir, false)
	if err != nil || i.Completeness != "verified" || i.RecordingFinal == nil {
		t.Fatalf("race final: %+v %v", i, err)
	}
	want := 1
	if newErr == nil {
		want = 2
	}
	if len(i.Shells) != want || len(i.RecordingFinal.Shells) != want {
		t.Fatal("stop omitted an accepted shell")
	}
}

func TestMissingMemberCannotBeHiddenAfterStop(t *testing.T) {
	main, dir, root := fixture(t, "1048576", "sleep", "60")
	_ = addFixtureShell(t, root, main.ID, "member", t.TempDir(), "sleep", "60")
	if _, err := cli(root, "stop", main.ID); err != nil {
		t.Fatal(err)
	}
	m, err := members(dir, main)
	if err != nil {
		t.Fatal(err)
	}
	m.Shells = m.Shells[:1]
	if err := atomicJSON(filepath.Join(dir, "shells.json"), m); err != nil {
		t.Fatal(err)
	}
	i, err := Inspect(dir, false)
	if err != nil || i.State != "corrupt" {
		t.Fatalf("silently dropped member: %+v %v", i, err)
	}
}

func TestMalformedRecordingManifestIsNeverReplaced(t *testing.T) {
	main, dir, root := fixture(t, "1048576", "sleep", "60")
	if _, err := cli(root, "stop", main.ID); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "recording-final.json")
	damaged := []byte(`{"broken":`)
	if err := os.WriteFile(path, damaged, 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := cli(root, "stop", main.ID); err == nil {
		t.Fatalf("accepted malformed manifest: %s", data)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(after, damaged) {
		t.Fatal("stop replaced damaged evidence")
	}
	i, err := Inspect(dir, false)
	if err != nil || i.State != "corrupt" {
		t.Fatalf("manifest integrity: %+v %v", i, err)
	}
}
