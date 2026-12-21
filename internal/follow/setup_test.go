package follow

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fakeSetupAgents(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/usr/bin/python3
import os,sys,json,re
prompt=sys.argv[-1]
match=re.search(r'ONLY to ("(?:[^"\\]|\\.)*")',prompt)
if not match: sys.exit(8)
path=json.loads(match[1])
json.dump(dict(args=sys.argv[1:],tty=os.isatty(0),cwd=os.getcwd(),proxy=os.getenv('HTTPS_PROXY')),open(os.environ['FOLLOW_TEST_AGENT_REPORT'],'w'))
mode=os.getenv('FOLLOW_TEST_AGENT_MODE','valid')
if mode=='exit': sys.exit(2)
if mode=='missing': sys.exit(0)
if mode=='invalid': open(path,'w').write('{"version":1,"surprise":true}');sys.exit(0)
c=json.load(open(os.path.join(os.path.dirname(path),'existing.json')))
c.setdefault('network',{}).setdefault('egress',{})['clients']={'app':{'needs_adapter':'test adapter required'}}
if mode in ('helper','missing-helper','staged-helper'):
    c['network']['egress']['capture']='explicit'
    final_dir=os.path.dirname(os.path.dirname(path))
    helper_dir=os.path.dirname(path) if mode=='staged-helper' else final_dir
    helper=os.path.join(helper_dir,'follow-launch.py')
    if mode!='missing-helper':
        open(helper,'w').write('import os, sys\nos.execvp(sys.argv[1], sys.argv[1:])\n')
    reference=helper if mode=='staged-helper' else '${config.dir}/follow-launch.py'
    c['network']['egress']['command_prefix']=['python3',reference]
    check=['python3','-c',"import os, urllib.request; r=urllib.request.urlopen(os.environ['FOLLOW_CHECK_URL'],timeout=3); assert r.status==200; r.read()"]
    c['network']['egress']['clients']={'app':{'check':check,'files':[reference]}}
json.dump(c,open(path,'w'))
`
	for _, name := range []string{"claude", "codex", "opencode", "pi"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}
func TestSetupHarnessAdaptersAndAtomicPublication(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	fakeSetupAgents(t)
	report := filepath.Join(t.TempDir(), "agent-report.json")
	t.Setenv("FOLLOW_TEST_AGENT_REPORT", report)
	for _, agent := range []string{"claude", "codex", "opencode", "pi"} {
		t.Run(agent, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), ".follow.json")
			withWorkspace(t)
			p := terminalCLI(t, t.TempDir(), "setup", "--agent", agent, "--config", target)
			select {
			case <-p.done:
			case <-time.After(8 * time.Second):
				t.Fatal("agent setup timed out")
			}
			if p.err != nil {
				t.Fatal(p.err)
			}
			c, err := configAt(target)
			if err != nil || c.Agent != agent || c.Network["egress"].Clients["app"].NeedsAdapter == "" {
				t.Fatalf("published %+v %v", c, err)
			}
			var facts struct {
				Args []string
				TTY  bool
				Cwd  string
			}
			if err := readJSON(report, &facts); err != nil {
				t.Fatal(err)
			}
			cwd, _ := os.Getwd()
			if !facts.TTY || facts.Cwd != cwd {
				t.Fatal("agent lost terminal or working directory")
			}
			want := 1
			if agent == "opencode" {
				want = 2
			}
			if len(facts.Args) != want || (agent == "opencode" && facts.Args[0] != "--prompt") {
				t.Fatalf("argv %v", facts.Args)
			}
			for _, arg := range facts.Args[:len(facts.Args)-1] {
				if strings.Contains(arg, "dangerously") || arg == "--auto" {
					t.Fatal("permission bypass passed")
				}
			}
		})
	}
	for _, mode := range []string{"exit", "missing", "invalid", "missing-helper", "staged-helper"} {
		t.Run(mode, func(t *testing.T) {
			target := filepath.Join(t.TempDir(), ".follow.json")
			atomicJSON(target, setupDefault())
			before, _ := os.ReadFile(target)
			t.Setenv("FOLLOW_TEST_AGENT_MODE", mode)
			withWorkspace(t)
			p := terminalCLI(t, t.TempDir(), "setup", "--agent", "claude", "--config", target)
			select {
			case <-p.done:
			case <-time.After(8 * time.Second):
				t.Fatal("agent did not exit")
			}
			if p.err == nil {
				t.Fatal("failed setup reported success")
			}
			after, _ := os.ReadFile(target)
			if !bytes.Equal(before, after) {
				t.Fatal("failed setup modified config")
			}
		})
	}
}
func TestSetupInitSelectionAndShow(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	fakeSetupAgents(t)
	target := filepath.Join(t.TempDir(), ".follow.json")
	requireCLI(t, t.TempDir(), "setup", "--init", "--agent", "pi", "--config", target)
	before, _ := os.ReadFile(target)
	if _, err := cli(t.TempDir(), "setup", "--init", "--config", target); err == nil {
		t.Fatal("init replaced config")
	}
	after, _ := os.ReadFile(target)
	if !bytes.Equal(before, after) {
		t.Fatal("init mutated existing file")
	}
	b := requireCLI(t, t.TempDir(), "setup", "--show", "--config", target)
	var r struct {
		resolvedConfig
		Checks map[string]string
	}
	if err := json.Unmarshal(b, &r); err != nil || r.Config.Agent != "pi" || !strings.Contains(r.Checks["egress"], "no client check") {
		t.Fatalf("show %s", b)
	}
	var out bytes.Buffer
	agent, err := chooseSetupAgent("", strings.NewReader("3\n"), &out)
	if err != nil || agent != "opencode" {
		t.Fatal("choice", agent, err)
	}
	if _, err := chooseSetupAgent("unknown", strings.NewReader(""), &out); err == nil {
		t.Fatal("unknown agent accepted")
	}
	if _, err := cli(t.TempDir(), "setup", "--agent", "claude", "--config", target); err == nil {
		t.Fatal("interactive setup accepted without terminal")
	}
}
func TestSetupAgentRestoresPreFollowProxy(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	withWorkspace(t)
	fakeSetupAgents(t)
	report := filepath.Join(t.TempDir(), "report.json")
	t.Setenv("FOLLOW_TEST_AGENT_REPORT", report)
	s, dir, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	readyCommands(t, s, dir)
	output := filepath.Join(t.TempDir(), "shell")
	shellFile(t, s, output, `export HTTPS_PROXY=original-user-proxy; printf ready`)
	_, _ = managedFixture(t, root, s, "egress")
	sendCommand(t, s, ":")
	var a environmentActivation
	readJSON(filepath.Join(s.Runtime, "environment.json"), &a)
	waitEnvironment(t, s, a.Revision)
	target := filepath.Join(t.TempDir(), ".follow.json")
	sendCommand(t, s, shellQuote(testBinary)+" setup --agent claude --config "+shellQuote(target))
	eventually(t, func() bool { _, err := configAt(target); return err == nil })
	var facts struct{ Proxy string }
	if err := readJSON(report, &facts); err != nil || facts.Proxy != "original-user-proxy" {
		t.Fatalf("agent proxy: %+v %v", facts, err)
	}
}
func TestSetupRealClientVerificationAndStaleness(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	// Keep backend selection independent from the temporary report cache.
	backend := "/root/.cache/follow-network/venv/bin/mitmdump"
	if _, err := os.Stat(backend); err != nil {
		t.Skip("requires network backend")
	}
	t.Setenv("FOLLOW_MITMDUMP", backend)
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("requires curl")
	}
	cwd := t.TempDir()
	input := filepath.Join(cwd, "client.txt")
	os.WriteFile(input, []byte("v1"), 0600)
	check := clientSetup{Check: []string{"sh", "-c", `exec curl --silent --show-error --fail --max-time 3 --proxy "$HTTPS_PROXY" --cacert "$SSL_CERT_FILE" --noproxy '' "$FOLLOW_CHECK_URL"`}, Files: []string{input}}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal(err)
	}
	pythonCheck := clientSetup{Check: []string{python, "-c", `import os, urllib.request; r=urllib.request.urlopen(os.environ["FOLLOW_CHECK_URL"],timeout=3); assert r.status==200; r.read()`}, Files: []string{input}}
	p := networkProfile{Clients: map[string]clientSetup{"curl": check, "python-urllib": pythonCheck}}
	r := resolvedConfig{Directory: cwd, Sources: []string{filepath.Join(cwd, ".follow.json")}, Config: followConfig{Version: 1, DefaultNetwork: "egress", Network: map[string]networkProfile{"egress": p}}}
	var out bytes.Buffer
	if err := checkSetup(r, "", "", &out, &out); err != nil {
		t.Fatal(out.String(), err)
	}
	if got := setupStatuses(r)["egress/curl"]; got != "verified" {
		t.Fatal("verified status", got)
	}
	os.WriteFile(input, []byte("v2"), 0600)
	if got := setupStatuses(r)["egress/curl"]; got != "stale" {
		t.Fatal("changed client not stale", got)
	}
	// Successful process exit without an observed exchange must fail verification.
	fake := clientSetup{Check: []string{"true"}}
	if err := checkOneClient(cwd, networkProfile{}, fake); err == nil {
		t.Fatal("uncaptured client accepted")
	}
	// Disabling certificate verification must not pass the unrelated-CA test.
	insecure := clientSetup{Check: []string{"sh", "-c", `exec curl --insecure --silent --fail --max-time 3 --proxy "$HTTPS_PROXY" --noproxy '' "$FOLLOW_CHECK_URL"`}}
	if err := checkOneClient(cwd, networkProfile{}, insecure); err == nil {
		t.Fatal("insecure client accepted")
	}
}

func TestSetupPublicationRejectsChangedTarget(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	target := filepath.Join(t.TempDir(), ".follow.json")
	if err := publishSetupConfig(target, "missing", setupDefault()); err != nil {
		t.Fatal(err)
	}
	original, err := fileIdentity(target)
	if err != nil {
		t.Fatal(err)
	}
	changed := setupDefault()
	changed.Agent = "pi"
	if err := publishSetupConfig(target, original, changed); err != nil {
		t.Fatal(err)
	}
	if err := publishSetupConfig(target, original, setupDefault()); err == nil {
		t.Fatal("concurrent config change overwritten")
	}
	c, err := configAt(target)
	if err != nil || c.Agent != "pi" {
		t.Fatal("lost concurrent setting", err)
	}
}

func TestSetupDurableHelperPublicationAndCheck(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	backend := "/root/.cache/follow-network/venv/bin/mitmdump"
	if _, err := os.Stat(backend); err != nil {
		t.Skip("requires network backend")
	}
	t.Setenv("FOLLOW_MITMDUMP", backend)
	fakeSetupAgents(t)
	t.Setenv("FOLLOW_TEST_AGENT_REPORT", filepath.Join(t.TempDir(), "agent.json"))
	t.Setenv("FOLLOW_TEST_AGENT_MODE", "helper")
	dir := t.TempDir()
	target := filepath.Join(dir, ".follow.json")
	withWorkspace(t)
	p := terminalCLI(t, t.TempDir(), "setup", "--agent", "claude", "--config", target)
	select {
	case <-p.done:
	case <-time.After(8 * time.Second):
		t.Fatal("setup did not finish")
	}
	if p.err != nil {
		t.Fatal(p.err)
	}
	staging, err := filepath.Glob(filepath.Join(dir, ".follow-setup-*"))
	if err != nil || len(staging) != 0 {
		t.Fatalf("staging retained: %v %v", staging, err)
	}
	r, err := resolveConfigHome(dir, target, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := setupStatuses(r)["egress/app"]; got != "configured; unverified" {
		t.Fatal("publication claimed verification:", got)
	}
	var output bytes.Buffer
	if err := checkSetup(r, "egress", "app", &output, &output); err != nil {
		t.Fatal(output.String(), err)
	}
	if got := setupStatuses(r)["egress/app"]; got != "verified" {
		t.Fatal("durable helper check did not verify:", got)
	}
	helper := filepath.Join(dir, "follow-launch.py")
	file, err := os.OpenFile(helper, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = file.WriteString("# changed helper\n")
	file.Close()
	if err != nil {
		t.Fatal(err)
	}
	if got := setupStatuses(r)["egress/app"]; got != "stale" {
		t.Fatal("helper edit did not invalidate check:", got)
	}
}

func TestSetupDeclaredFileValidation(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, ".follow.json")
	input := filepath.Join(dir, "helper.py")
	if err := os.WriteFile(input, []byte("# helper\n"), 0600); err != nil {
		t.Fatal(err)
	}
	makeConfig := func(path string) followConfig {
		return followConfig{Version: 1, Network: map[string]networkProfile{"egress": {Clients: map[string]clientSetup{"app": {Check: []string{"true"}, Files: []string{path}}}}}}
	}
	for _, path := range []string{"helper.py", "${config.dir}/helper.py", input} {
		if err := validateSetupFiles(target, makeConfig(path)); err != nil {
			t.Fatal(path, err)
		}
	}
	if err := validateSetupFiles(target, makeConfig("missing.py")); err == nil {
		t.Fatal("missing input accepted")
	}
	if err := validateSetupFiles(target, makeConfig(dir)); err == nil {
		t.Fatal("directory accepted as file")
	}
	link := filepath.Join(dir, "linked.py")
	if err := os.Symlink(input, link); err != nil {
		t.Fatal(err)
	}
	if err := validateSetupFiles(target, makeConfig(link)); err == nil {
		t.Fatal("symlink accepted despite check fingerprint rejecting it")
	}
	staging := filepath.Join(dir, ".follow-setup-test")
	if err := os.Mkdir(staging, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, "helper.py"), []byte("# helper\n"), 0600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(dir, "staged")
	if err := os.Symlink(staging, alias); err != nil {
		t.Fatal(err)
	}
	if err := validateSetupFiles(target, makeConfig(filepath.Join(alias, "helper.py"))); err == nil {
		t.Fatal("helper inside staging accepted through parent link")
	}
	large := filepath.Join(dir, "large")
	f, err := os.Create(large)
	if err != nil {
		t.Fatal(err)
	}
	err = f.Truncate((16 << 20) + 1)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := validateSetupFiles(target, makeConfig(large)); err == nil {
		t.Fatal("oversized input accepted")
	}
	c := makeConfig("missing.py")
	p := c.Network["egress"]
	client := p.Clients["app"]
	client.NeedsAdapter = "not implemented"
	client.Check = nil
	p.Clients["app"] = client
	if err := validateSetupFiles(target, c); err != nil {
		t.Fatal("explicitly unresolved client blocked partial setup:", err)
	}
}
