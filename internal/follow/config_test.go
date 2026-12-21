package follow

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func stringValue(s string) *string { return &s }
func TestConfigResolutionAndLiteralEnvironment(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	repo := filepath.Join(home, "project")
	sub := filepath.Join(repo, "app")
	cwd := filepath.Join(sub, "src")
	if err := os.MkdirAll(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	global := followConfig{Version: 1, Agent: "pi", Network: map[string]networkProfile{"egress": {Env: map[string]*string{"HTTPS_PROXY": stringValue("${proxy.url}"), "APP_CA_FILE": stringValue("${config.dir}/ca.pem")}}}}
	if err := atomicJSON(filepath.Join(home, ".follow.json"), global); err != nil {
		t.Fatal(err)
	}
	if err := atomicJSON(filepath.Join(repo, ".follow.json"), followConfig{Version: 1, Agent: "claude"}); err != nil {
		t.Fatal(err)
	}
	literal := "literal ' $(touch /tmp/not-executed) `not-executed`\nline"
	local := followConfig{Version: 1, Agent: "codex", Network: map[string]networkProfile{"egress": {Env: map[string]*string{"HTTPS_PROXY": nil, "APP_PROXY": &literal}, Clients: map[string]clientSetup{"app": {Files: []string{"lock.json"}, Check: []string{"node", "${config.dir}/check.js"}}}}}}
	path := filepath.Join(sub, ".follow.json")
	if err := atomicJSON(path, local); err != nil {
		t.Fatal(err)
	}
	r, err := resolveConfigHome(cwd, "", home)
	if err != nil || len(r.Sources) != 2 || r.Sources[1] != path || r.Config.Agent != "codex" {
		t.Fatalf("resolve %+v %v", r, err)
	}
	p := r.Config.Network["egress"]
	if *p.Env["APP_CA_FILE"] != filepath.Join(home, "ca.pem") || p.Clients["app"].Files[0] != filepath.Join(sub, "lock.json") {
		t.Fatal("path provenance")
	}
	env := profileEnvironment(p, managedNetworkStatus{Listen: "127.0.0.1:9999", CA: "/tmp/ca"}, "outbound")
	if env["HTTPS_PROXY"] != nil || *env["APP_PROXY"] != literal {
		t.Fatal("null/literal mapping")
	}
	merged := strings.Join(mergeEnvironment([]string{"HTTPS_PROXY=old", "KEEP=ok"}, env), "\n")
	if strings.Contains(merged, "HTTPS_PROXY=") || !strings.Contains(merged, "KEEP=ok") {
		t.Fatal("environment merge")
	}
	// An explicit file replaces the closest project file while retaining home defaults.
	r, err = resolveConfigHome(cwd, filepath.Join(repo, ".follow.json"), home)
	if err != nil || r.Config.Agent != "claude" {
		t.Fatal("explicit override", err)
	}
}
func TestConfigInvalidSettingsAndRepositoryBoundary(t *testing.T) {
	for _, raw := range []string{`{"version":3}`, `{"version":1,"unknown":true}`, `{"version":1,"agent":"invented"}`, `{"version":1,"network":{"egress":{"env":{"BASH_ENV":"evil"}}}}`, `{"version":1,"network":{"egress":{"env":{"HTTPS_PROXY":"${unknown}"}}}}`} {
		p := filepath.Join(t.TempDir(), ".follow.json")
		os.WriteFile(p, []byte(raw), 0600)
		if _, err := configAt(p); err == nil {
			t.Fatalf("invalid accepted %s", raw)
		}
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	repo := filepath.Join(root, "outer", "repo")
	cwd := filepath.Join(repo, "src")
	os.MkdirAll(home, 0700)
	os.MkdirAll(cwd, 0700)
	os.Mkdir(filepath.Join(repo, ".git"), 0700)
	atomicJSON(filepath.Join(root, "outer", ".follow.json"), followConfig{Version: 1, Agent: "pi"})
	r, err := resolveConfigHome(cwd, "", home)
	if err != nil || len(r.Sources) != 0 {
		t.Fatal("configuration escaped repository boundary", err)
	}
}
