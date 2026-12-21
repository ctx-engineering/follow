package follow

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestCommandsInheritActualShellSession(t *testing.T) {
	work := t.TempDir()
	inspection := filepath.Join(work, "inspect.json")
	stopped := filepath.Join(work, "stop.json")
	s, dir, root := fixture(t, "1048576", "bash", "-c", `"$1" rename inside; "$1" inspect --json > "$2"; "$1" stop > "$3"; sleep 60`, "fixture", testBinary, inspection, stopped)
	eventually(t, func() bool { var i Inspection; return readJSON(stopped, &i) == nil && i.State == "stopped" })
	var active Inspection
	if err := readJSON(inspection, &active); err != nil {
		t.Fatal(err)
	}
	if active.Session.ID != s.ID || active.Alias != "inside" || active.State != "recording" {
		t.Fatalf("wrong inherited target: %+v", active)
	}
	i, err := Inspect(dir, false)
	if err != nil || i.Completeness != "verified" || i.Alias != "inside" {
		t.Fatalf("inspection: %+v %v", i, err)
	}
	if paneExited(s) {
		t.Fatal("implicit stop killed shell")
	}
	if data, err := cli(root, "inspect", "--json", "inside"); err != nil || !bytes.Contains(data, []byte(s.ID)) {
		t.Fatalf("alias resolution: %s %v", data, err)
	}
}

func TestTerminateInsideOwnSessionFinishesCleanup(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "go")
	s, dir, _ := fixture(t, "1048576", "bash", "-c", `while [ ! -f "$2" ]; do sleep .01; done; "$1" terminate; sleep 60`, "fixture", testBinary, gate)
	if err := os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { _, err := os.Stat(s.Runtime); return os.IsNotExist(err) })
	i, err := Inspect(dir, false)
	if err != nil || i.State != "stopped" || i.Completeness != "verified" {
		t.Fatalf("self termination lost evidence: %+v %v", i, err)
	}
}

func TestAliasStartupRenameAndOfflineEvidence(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	data, err := cli(root, "start", "--no-network", "--detach", "--alias", "demo", "--", "sleep", "60")
	if err != nil {
		t.Fatalf("start: %s %v", data, err)
	}
	var result struct {
		Session   Session `json:"session"`
		Directory string  `json:"directory"`
		Alias     string  `json:"alias"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	s, dir := result.Session, result.Directory
	t.Cleanup(func() { _, _ = cli(root, "terminate", s.ID) })
	if result.Alias != "demo" {
		t.Fatal("missing startup alias")
	}
	initial, err := os.ReadFile(filepath.Join(dir, "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	label, err := tmux(s, "display-message", "-p", "-t", s.Pane, "#{status-right}")
	if err != nil || label != sessionLabel(s.ID, "demo") {
		t.Fatalf("startup label %q %v", label, err)
	}
	if data, err := cli(root, "rename", "demo", "backend"); err != nil {
		t.Fatalf("rename %s %v", data, err)
	}
	label, err = tmux(s, "display-message", "-p", "-t", s.Pane, "#{status-right}")
	if err != nil || label != sessionLabel(s.ID, "backend") {
		t.Fatalf("rename label %q %v", label, err)
	}
	if _, err := cli(root, "inspect", "demo"); err == nil {
		t.Fatal("old alias still resolved")
	}
	if data, err := cli(root, "stop", "backend"); err != nil {
		t.Fatalf("alias stop %s %v", data, err)
	}
	before := map[string][]byte{}
	for _, name := range []string{"session.json", "output.bin", "events.jsonl", "final.json"} {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		before[name] = b
	}
	if !bytes.Equal(before["session.json"], initial) {
		t.Fatal("rename mutated session metadata")
	}
	if data, err := cli(root, "terminate", "backend"); err != nil {
		t.Fatalf("terminate %s %v", data, err)
	}
	if data, err := cli(root, "rename", "backend", "archived"); err != nil {
		t.Fatalf("offline rename %s %v", data, err)
	}
	if data, err := cli(root, "inspect", "archived"); err != nil || !bytes.Contains(data, []byte("archived ("+s.ID+")")) {
		t.Fatalf("offline inspect %s %v", data, err)
	}
	for name, b := range before {
		after, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || !bytes.Equal(after, b) {
			t.Fatalf("alias mutated %s", name)
		}
	}
}

func TestDuplicateStartupAliasDoesNotRunCommand(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	data, err := cli(root, "start", "--no-network", "--detach", "--name", "reserved", "--", "sleep", "60")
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
	marker := filepath.Join(t.TempDir(), "must-not-run")
	data, err = cli(root, "start", "--no-network", "--detach", "--alias", "reserved", "--", "touch", marker)
	if err == nil || !bytes.Contains(data, []byte("already used")) {
		t.Fatalf("collision: %s %v", data, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("rejected startup executed command")
	}
	id, err := resolveSession(root, "reserved", false)
	if err != nil || filepath.Base(id) != result.Session.ID {
		t.Fatal("collision changed owner", err)
	}
}

func TestAliasConcurrentReservationsAndValidation(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	var wg sync.WaitGroup
	results := make(chan error, 2)
	for _, id := range []string{"111111111111111111111111", "222222222222222222222222"} {
		wg.Add(1)
		go func(id string) { defer wg.Done(); results <- setAlias(root, Session{ID: id}, "same", false) }(id)
	}
	wg.Wait()
	close(results)
	success := 0
	for err := range results {
		if err == nil {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("got %d successful reservations", success)
	}
	for _, alias := range []string{"../bad", "bad name", "-flag", "#{pane_id}", "$(touch)", "111111111111111111111111", strings.Repeat("a", 49), ""} {
		if validateAlias(alias) == nil {
			t.Errorf("accepted invalid alias %q", alias)
		}
	}
	for _, alias := range []string{"dev", "API_2", "42-demo"} {
		if err := validateAlias(alias); err != nil {
			t.Error(err)
		}
	}
}

func TestExplicitTargetOverridesInheritedAndMissingTargetFails(t *testing.T) {
	s, _, root := fixture(t, "1048576", "sleep", "60")
	cmd := exec.Command(testBinary, "inspect", "--json", s.ID)
	cmd.Env = append(os.Environ(), "FOLLOW_DATA_DIR="+root, "FOLLOW_SESSION=000000000000000000000000")
	if data, err := cmd.CombinedOutput(); err != nil || !bytes.Contains(data, []byte(s.ID)) {
		t.Fatalf("explicit override: %s %v", data, err)
	}
	for _, inherited := range []string{"", "not-an-id", "000000000000000000000000"} {
		cmd := exec.Command(testBinary, "stop")
		cmd.Env = append(os.Environ(), "FOLLOW_DATA_DIR="+root, "FOLLOW_SESSION="+inherited)
		if data, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("missing/stale context guessed a session: %s", data)
		}
	}
	if paneExited(s) {
		t.Fatal("bad context affected an unrelated session")
	}
}

func TestUnavailableAliasesDoNotPreventIDBasedStop(t *testing.T) {
	s, dir, root := fixture(t, "1048576", "sleep", "60")
	if err := os.WriteFile(filepath.Join(root, "aliases.json"), []byte("broken registry"), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := cli(root, "stop", s.ID); err != nil {
		t.Fatalf("alias failure blocked capture: %s %v", data, err)
	}
	i, err := Inspect(dir, false)
	if err != nil || i.Completeness != "verified" {
		t.Fatalf("alias failure changed evidence: %+v %v", i, err)
	}
}
