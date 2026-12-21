package follow

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func waitEnvironment(t *testing.T, s Session, revision string) shellEnvironmentState {
	t.Helper()
	var state shellEnvironmentState
	eventually(t, func() bool {
		return readJSON(filepath.Join(captureRuntime(s), "environment-state.json"), &state) == nil && state.Revision == revision
	})
	return state
}
func shellFile(t *testing.T, s Session, path, command string) string {
	t.Helper()
	os.Remove(path)
	sendCommand(t, s, command+" > "+shellQuote(path))
	var b []byte
	eventually(t, func() bool { var err error; b, err = os.ReadFile(path); return err == nil })
	return string(b)
}
func TestAutomaticEnvironmentActivationRestorationAndRun(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	config := filepath.Join(t.TempDir(), ".follow.json")
	literal := "literal ' $(no-command) `no-command`\nline"
	p := networkProfile{Env: map[string]*string{"APP_PROXY": &literal, "ALL_PROXY": nil}, CommandPrefix: []string{"env", "FOLLOW_TEST_PREFIX=present"}}
	if err := atomicJSON(config, followConfig{Version: 1, Network: map[string]networkProfile{"egress": p}}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FOLLOW_CONFIG", config)
	s, dir, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	readyCommands(t, s, dir)
	output := filepath.Join(t.TempDir(), "result")
	shellFile(t, s, output, `HTTPS_PROXY=original; export -n HTTPS_PROXY; export ALL_PROXY=original-all; export APP_PROXY=before; printf ready`)
	c, f := managedFixture(t, root, s, "egress")
	// Remote start cannot mutate an idle prompt; a return to the prompt applies it.
	sendCommand(t, s, "false")
	var a environmentActivation
	if err := readJSON(filepath.Join(s.Runtime, "environment.json"), &a); err != nil {
		t.Fatal(err)
	}
	state := waitEnvironment(t, s, a.Revision)
	if state.Status != "applied" {
		t.Fatalf("activation: %+v", state)
	}
	got := shellFile(t, s, output, `printf '%s|%s|%s|%s' "$?" "$HTTPS_PROXY" "${ALL_PROXY-unset}" "$APP_PROXY"`)
	if got != "1|http://"+f.listen+"|unset|"+literal {
		t.Fatalf("parent env/status: %q", got)
	}
	// The shell baseline also keeps the setup harness off Follow's proxy.
	sendCommand(t, s, `export HTTPS_PROXY=user-override`)
	commandRows(t, dir, 4, true)
	b := requireCLI(t, root, "run", "--session", s.ID, "--network", "egress", "--", "sh", "-c", `printf '%s|%s' "$HTTPS_PROXY" "$FOLLOW_TEST_PREFIX"`)
	if string(b) != "http://"+f.listen+"|present" {
		t.Fatalf("explicit runner: %s", b)
	}
	if _, err := cli(root, "run", "--session", s.ID, "--network", "egress", "--", "sh", "-c", "exit 7"); err == nil {
		t.Fatal("runner lost failure")
	}
	// A child shell uses the same session profile, independent of its working dir.
	child := addFixtureShell(t, root, s.ID, "worker", t.TempDir(), "bash", "--noprofile", "--norc", "-i")
	sendCommand(t, child, ":")
	waitEnvironment(t, child, a.Revision)
	requireCLI(t, root, "stop", s.ID)
	sendCommand(t, s, ":")
	if got := shellFile(t, s, output, `printf '%s' "$APP_PROXY"`); got != literal {
		t.Fatal("stop removed routing")
	}
	requireCLI(t, root, "network", "terminate", "--session", s.ID, "egress")
	sendCommand(t, s, ":")
	if err := readJSON(filepath.Join(s.Runtime, "environment.json"), &a); err != nil {
		t.Fatal(err)
	}
	waitEnvironment(t, s, a.Revision)
	got = shellFile(t, s, output, `printf '%s|%s|%s' "$HTTPS_PROXY" "$ALL_PROXY" "$APP_PROXY"`)
	if got != "user-override|original-all|before" {
		t.Fatalf("restore/user change: %q", got)
	}
	// Individual termination kept both shells alive and routing controls outlived capture.
	if shellProcess(s) == "unavailable" || shellProcess(child) == "unavailable" {
		t.Fatal("proxy termination killed shells")
	}
	if _, err := requestManaged(c, "status", 100*time.Millisecond); err == nil {
		t.Fatal("proxy still active")
	}
}
func TestEnvironmentReadonlyOptOutAndSnapshot(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	config := filepath.Join(t.TempDir(), ".follow.json")
	disabled := false
	if err := atomicJSON(config, followConfig{Version: 1, AutoEnv: &disabled}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FOLLOW_CONFIG", config)
	s, dir, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	readyCommands(t, s, dir)
	output := filepath.Join(t.TempDir(), "result")
	shellFile(t, s, output, `readonly HTTPS_PROXY=fixed; printf ready`)
	// Edits after session launch do not silently refresh its configuration.
	atomicJSON(config, setupDefault())
	_, _ = managedFixture(t, root, s, "egress")
	if _, err := os.Stat(filepath.Join(s.Runtime, "environment.json")); !os.IsNotExist(err) {
		t.Fatal("opt-out ignored or config silently refreshed")
	}
	requireCLI(t, root, "network", "use", "--session", s.ID, "egress")
	sendCommand(t, s, ":")
	var a environmentActivation
	readJSON(filepath.Join(s.Runtime, "environment.json"), &a)
	state := waitEnvironment(t, s, a.Revision)
	if state.Status != "conflict" {
		t.Fatal("readonly not reported")
	}
	if got := shellFile(t, s, output, `printf '%s' "$HTTPS_PROXY"`); got != "fixed" {
		t.Fatal("readonly changed")
	}
}
func TestEnvironmentProtocolBounds(t *testing.T) {
	runtime := t.TempDir()
	revision, _ := newID()
	atomicJSON(filepath.Join(runtime, "environment.json"), environmentActivation{Revision: revision, Values: map[string]*string{"BASH_ENV": stringValue("evil")}})
	var out bytes.Buffer
	if err := environmentRead(runtime, &out); err == nil || out.Len() != 0 {
		t.Fatal("unsafe key emitted")
	}
	if err := environmentSave(runtime, revision, "applied", strings.NewReader("HTTP_PROXY\x00bad")); err == nil {
		t.Fatal("partial baseline accepted")
	}
	var c followConfig
	if err := json.Unmarshal([]byte(`{"version":1,"auto_env":false}`), &c); err != nil || c.AutoEnv == nil || *c.AutoEnv {
		t.Fatal("opt-out decode")
	}
}

func TestEnvironmentDoesNotBypassUnconfirmedProxy(t *testing.T) {
	runtime := t.TempDir()
	id, _ := newID()
	revision, _ := newID()
	source := filepath.Join(runtime, "evidence", "network", id)
	if err := os.MkdirAll(source, 0700); err != nil {
		t.Fatal(err)
	}
	release, err := nonblockingLock(filepath.Join(source, ".network.lock"), true)
	if err != nil {
		t.Fatal(err)
	}
	a := environmentActivation{Revision: revision, SourceID: id, Runtime: filepath.Join(runtime, "no-control"), Values: map[string]*string{"HTTPS_PROXY": stringValue("http://127.0.0.1:9999")}}
	if err := atomicJSON(filepath.Join(runtime, "environment.json"), a); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := environmentRead(runtime, &out); err == nil || out.Len() != 0 {
		release()
		t.Fatal("unconfirmed proxy caused routing bypass")
	}
	release()
	if err := environmentRead(runtime, &out); err != nil || !strings.HasPrefix(out.String(), "unavailable-") {
		t.Fatal("confirmed dead proxy did not deactivate", err)
	}
}
