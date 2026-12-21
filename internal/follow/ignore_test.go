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
	"sync/atomic"
	"testing"
	"time"
)

func TestIgnorePolicy(t *testing.T) {
	names, err := parseIgnore([]byte("# agents\nclaude\r\ncodex\nclaude\n\n tool-name.v2\n"))
	if err != nil || strings.Join(names, ",") != "claude,codex,tool-name.v2" {
		t.Fatal(names, err)
	}
	for _, bad := range []string{"/bin/claude", "claude --help", "*", "$(id)", "follow", "..", strings.Repeat("a", 16385), "claude\x00"} {
		if _, err := parseIgnore([]byte(bad)); err == nil {
			t.Errorf("accepted invalid policy %q", bad[:min(30, len(bad))])
		}
	}
}

func TestCaptureEnvironmentRestoration(t *testing.T) {
	dir := t.TempDir()
	before := []string{"PATH=/bin", "HTTPS_PROXY=http://original", "NODE_EXTRA_CA_CERTS=/old"}
	after := []string{"PATH=/shims:/bin", "NODE_EXTRA_CA_CERTS=/follow", "SSL_CERT_FILE=/follow"}
	if err := saveCaptureEnvironment(dir, before, after); err != nil {
		t.Fatal(err)
	}
	got, err := restoreCaptureEnvironment(dir, append(after, "USER_SETTING=preserve"))
	if err != nil {
		t.Fatal(err)
	}
	m := envMap(got)
	if m["HTTPS_PROXY"] != "http://original" || m["NODE_EXTRA_CA_CERTS"] != "/old" || m["SSL_CERT_FILE"] != "" || m["USER_SETTING"] != "preserve" {
		t.Fatal(m)
	}
	got, err = restoreCaptureEnvironment(dir, []string{"PATH=/custom", "NODE_EXTRA_CA_CERTS=/custom", "HTTPS_PROXY=http://user"})
	if err != nil {
		t.Fatal(err)
	}
	if envMap(got)["NODE_EXTRA_CA_CERTS"] != "/custom" || envMap(got)["HTTPS_PROXY"] != "http://user" {
		t.Fatal(got)
	}
}

func startCaptureFixture(t *testing.T, cwd string, args ...string) (Session, string, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "evidence")
	cmd := exec.Command(testBinary, append([]string{"start", "--detach"}, args...)...)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "FOLLOW_DATA_DIR="+root)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("start: %v %s", err, stderr.String())
	}
	var r struct {
		Session   Session
		Directory string
	}
	if err := json.Unmarshal(stdout.Bytes(), &r); err != nil {
		t.Fatal(err, stdout.String(), stderr.String())
	}
	t.Cleanup(func() { _, _ = cli(root, "terminate", r.Session.ID) })
	return r.Session, r.Directory, root
}
func sendCapture(t *testing.T, s Session, line string) {
	t.Helper()
	if _, e := tmux(s, "send-keys", "-t", s.Pane, "-l", line); e != nil {
		t.Fatal(e)
	}
	if _, e := tmux(s, "send-keys", "-t", s.Pane, "Enter"); e != nil {
		t.Fatal(e)
	}
}
func waitFile(t *testing.T, path string) []byte {
	t.Helper()
	var b []byte
	eventually(t, func() bool { var e error; b, e = os.ReadFile(path); return e == nil })
	return b
}

func TestIgnoredCommandWindow(t *testing.T) {
	cwd := t.TempDir()
	bin := filepath.Join(cwd, "bin")
	os.Mkdir(bin, 0700)
	os.WriteFile(filepath.Join(cwd, ".followignore"), []byte("quiet-agent\n"), 0600)
	script := "#!/bin/sh\nprintf 'PRIVATE-OUTPUT-123\\n'\nprintf '%s:%s' \"$PWD\" \"$IGNORE_ENV\" > \"$1/env\"\nprintf child > \"$1/started\"\nread reply\nprintf '%s' \"$reply\" > \"$1/input\"\nsh -c 'printf PRIVATE-CHILD-456'\nexit 7\n"
	os.WriteFile(filepath.Join(bin, "quiet-agent"), []byte(script), 0700)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("IGNORE_ENV", "kept")
	s, dir, root := startCaptureFixture(t, cwd, "--no-network", "--", "bash", "--noprofile", "--norc", "-i")
	eventually(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(dir, "events.jsonl"))
		return bytes.Contains(b, []byte("command-hooks-ready")) || bytes.Contains(b, []byte("prompt"))
	})
	terminalCLI(t, root, "attach", s.ID)
	eventually(t, func() bool {
		c, e := terminalClients(s)
		return e == nil && len(c) == 1 && c[0].Pane == s.Pane
	})
	result := t.TempDir()
	// A separate background writer must remain recorded while the agent is open.
	sendCapture(t, s, "(sleep 0.4; printf 'BACKGROUND-KEPT-789\\n') & quiet-agent "+shellQuote(result)+"; printf '%s' \"$?\" > "+shellQuote(filepath.Join(result, "status")))
	waitFile(t, filepath.Join(result, "started"))
	panes, e := tmux(s, "list-panes", "-a", "-F", "#{pane_id} #{@follow_state} #{@follow_mark_runtime}")
	if e != nil {
		t.Fatal(e)
	}
	ignored := ""
	for _, line := range strings.Split(panes, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[1] == "ignored" {
			ignored = f[0]
			// Ctrl-b s/m popups need the recording's runtime in this window.
			if len(f) != 3 || f[2] != captureRuntime(s) {
				t.Fatal("ignored window lacks follow_mark_runtime", line)
			}
		}
	}
	if ignored == "" {
		t.Fatal("no ignored pane", panes)
	}
	eventually(t, func() bool { c, e := terminalClients(s); return e == nil && len(c) == 1 && c[0].Pane == ignored })
	conflict := terminalCLI(t, root, "attach", s.ID)
	select {
	case <-conflict.done:
		if conflict.err == nil {
			t.Fatal("second writer admitted during ignored command")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("writer conflict hung")
	}
	time.Sleep(600 * time.Millisecond)
	tmux(s, "send-keys", "-t", ignored, "-l", "input-kept")
	tmux(s, "send-keys", "-t", ignored, "Enter")
	if got := string(waitFile(t, filepath.Join(result, "status"))); got != "7" {
		t.Fatal("exit status", got)
	}
	if got := string(waitFile(t, filepath.Join(result, "env"))); got != cwd+":kept" {
		t.Fatal("environment", got)
	}
	if got := string(waitFile(t, filepath.Join(result, "input"))); got != "input-kept" {
		t.Fatal("input", got)
	}
	requireCLI(t, root, "stop", s.ID)
	b, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
	if bytes.Contains(b, []byte("PRIVATE-OUTPUT-123")) || bytes.Contains(b, []byte("PRIVATE-CHILD-456")) || bytes.Contains(b, []byte("input-kept")) {
		t.Fatal("ignored output leaked")
	}
	if !bytes.Contains(b, []byte("BACKGROUND-KEPT-789")) {
		t.Fatal("background output lost", string(b))
	}
}

func TestAutoCaptureAndIgnore(t *testing.T) {
	requireTransparentNamespace(t)
	cwd := t.TempDir()
	bin := filepath.Join(cwd, "bin")
	os.Mkdir(bin, 0700)
	var ignoredRequests atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ignored-child" {
			ignoredRequests.Add(1)
		}
		fmt.Fprint(w, "NETWORK-REPLY")
	}))
	defer origin.Close()
	port := 0
	fmt.Sscan(urlPort(origin.URL), &port)
	atomicJSON(filepath.Join(cwd, ".follow.json"), followConfig{Version: 2, DefaultNetwork: "egress", Network: map[string]networkProfile{"egress": {Capture: transparentMode, Ports: []int{port}}}})
	os.WriteFile(filepath.Join(cwd, ".followignore"), []byte("quiet-agent\n"), 0600)
	os.WriteFile(filepath.Join(bin, "quiet-agent"), []byte("#!/bin/sh\nset -e\ncurl --noproxy '*' -fsS \"$1/ignored-child\"\nprintf done > \"$2\"\n"), 0700)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	s, dir, root := startCaptureFixture(t, cwd, "--", "bash", "--noprofile", "--norc", "-i")
	if s.AutoNetwork != "egress" || s.NetworkStartup != "enabled" {
		t.Fatalf("automatic capture not active: %+v", s)
	}
	done := filepath.Join(cwd, "done")
	sendCapture(t, s, "curl --noproxy '*' -fsS "+shellQuote(origin.URL+"/recorded")+"; quiet-agent "+shellQuote(origin.URL)+" "+shellQuote(done))
	waitFile(t, done)
	if ignoredRequests.Load() != 1 {
		t.Fatal("ignored request did not reach origin")
	}
	// Member shells inherit automatic enrollment and the same ignore snapshot.
	requireCLI(t, root, "shell", "new", "--session", s.ID, "--detach", "worker", "--", "bash", "--noprofile", "--norc", "-i")
	worker, _, e := findShell(dir, "worker")
	if e != nil {
		t.Fatal(e)
	}
	done2 := filepath.Join(cwd, "worker-done")
	sendCapture(t, worker, "curl --noproxy '*' -fsS "+shellQuote(origin.URL+"/worker")+"; printf done > "+shellQuote(done2))
	waitFile(t, done2)
	// Standalone proxies cannot safely inherit the captured shell's own route.
	refused := filepath.Join(cwd, "standalone-status")
	sendCapture(t, s, shellQuote(testBinary)+" network record --out "+shellQuote(filepath.Join(cwd, "standalone"))+"; printf '%s' \"$?\" > "+shellQuote(refused))
	if string(waitFile(t, refused)) != "1" {
		t.Fatal("standalone proxy accepted a captured parent")
	}
	if _, e := os.Stat(filepath.Join(cwd, "standalone")); !os.IsNotExist(e) {
		t.Fatal("standalone evidence created despite refusal")
	}
	// Start an inbound source from the captured shell: the supervisor must run outside capture.
	brokerDone := filepath.Join(cwd, "broker-done")
	sendCapture(t, s, shellQuote(testBinary)+" network start --upstream "+shellQuote(origin.URL)+" ingress > "+shellQuote(filepath.Join(cwd, "ingress-ready"))+"; printf '%s' \"$?\" > "+shellQuote(brokerDone))
	if string(waitFile(t, brokerDone)) != "0" {
		t.Fatal("nested proxy startup failed")
	}
	_, incoming, e := selectedNetwork(dir, "ingress")
	if e != nil {
		t.Fatal(e)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	res, e := client.Get("http://" + incoming.Listen + "/inbound")
	if e != nil {
		t.Fatal(e)
	}
	res.Body.Close()
	requireCLI(t, root, "stop", s.ID)
	c, _, e := selectedNetwork(dir, "egress")
	if e != nil {
		t.Fatal(e)
	}
	evidence, e := inspectNetwork(networkSourceDir(dir, networkRef{ID: c.ID, Name: c.Name}), true)
	if e != nil {
		t.Fatal(e)
	}
	seen := map[string]bool{}
	for _, r := range evidence.Records {
		if r.Kind == "request" {
			seen[r.URL] = true
		}
	}
	if !seen[origin.URL+"/recorded"] || !seen[origin.URL+"/worker"] || seen[origin.URL+"/ignored-child"] || seen[origin.URL+"/inbound"] {
		t.Fatal("network exclusion/enrollment", seen)
	}
}

func TestAutoCaptureUnavailableAndPolicySnapshot(t *testing.T) {
	cwd := t.TempDir()
	other := t.TempDir()
	os.WriteFile(filepath.Join(cwd, ".followignore"), []byte("quiet-agent\n"), 0600)
	os.WriteFile(filepath.Join(other, ".followignore"), []byte("other-agent\n"), 0600)
	t.Setenv("FOLLOW_MITMDUMP", "/nonexistent/follow-test-backend")
	s, dir, root := startCaptureFixture(t, cwd, "--cwd", other, "--", "bash", "--noprofile", "--norc", "-i")
	if s.NetworkStartup != "unavailable" || s.AutoNetwork != "" || len(s.IgnoreCommands) != 1 || s.IgnoreCommands[0] != "quiet-agent" {
		t.Fatal("fallback/ignore directory", s)
	}
	m, e := readNetworkMembers(dir, s)
	if e != nil || len(m.Sources) != 0 {
		t.Fatal("missing backend registered broken source", m, e)
	}
	os.WriteFile(filepath.Join(cwd, ".followignore"), []byte("new-agent\n"), 0600)
	requireCLI(t, root, "shell", "new", "--session", s.ID, "--detach", "worker")
	worker, _, e := findShell(dir, "worker")
	if e != nil || len(worker.IgnoreCommands) != 1 || worker.IgnoreCommands[0] != "quiet-agent" {
		t.Fatal("ignore policy changed", worker, e)
	}
	requireCLI(t, root, "stop", s.ID)
}

func TestIgnoreRejectsRedirectAndMalformedPolicy(t *testing.T) {
	cwd := t.TempDir()
	bin := filepath.Join(cwd, "bin")
	os.Mkdir(bin, 0700)
	os.WriteFile(filepath.Join(cwd, ".followignore"), []byte("quiet-agent\n"), 0600)
	marker := filepath.Join(cwd, "should-not-run")
	os.WriteFile(filepath.Join(bin, "quiet-agent"), []byte("#!/bin/sh\ntouch "+shellQuote(marker)+"\n"), 0700)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	s, _, _ := startCaptureFixture(t, cwd, "--no-network", "--", "bash", "--noprofile", "--norc", "-i")
	status := filepath.Join(cwd, "status")
	sendCapture(t, s, "quiet-agent > /dev/null; printf '%s' \"$?\" > "+shellQuote(status))
	if string(waitFile(t, status)) == "0" {
		t.Fatal("redirection accepted")
	}
	if _, e := os.Stat(marker); !os.IsNotExist(e) {
		t.Fatal("ignored command was run despite unsupported redirection")
	}
	os.WriteFile(filepath.Join(cwd, ".followignore"), []byte("claude --anything\n"), 0600)
	cmd := exec.Command(testBinary, "start", "--no-network", "--detach")
	cmd.Dir = cwd
	if b, e := cmd.CombinedOutput(); e == nil || !bytes.Contains(b, []byte(".followignore line 1")) {
		t.Fatal(e, string(b))
	}
}
