package follow

import (
	"bufio"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func readTransparentLine(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	done := make(chan string, 1)
	go func() { s, _ := r.ReadString('\n'); done <- s }()
	select {
	case s := <-done:
		return strings.TrimSpace(s)
	case <-time.After(8 * time.Second):
		t.Fatal("application output timed out")
	}
	return ""
}

func TestTransparentFreezeTerminateAndCrash(t *testing.T) {
	requireTransparentNamespace(t)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	for _, crash := range []string{"none", "manager", "helper"} {
		t.Run(fmt.Sprint("crash-", crash), func(t *testing.T) {
			s, _, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "direct") }))
			defer origin.Close()
			rules := filepath.Join(t.TempDir(), "rules.json")
			atomicJSON(rules, networkRules{Schema: 1, DefaultAction: "reject", Rules: []networkRule{{ID: "local", Method: "GET", URL: origin.URL + "/", Action: "respond", Response: &networkResponse{Status: 200, Body: "local"}}}})
			c, f := managedFixture(t, root, s, "egress", "--capture", "transparent", "--ports", urlPort(origin.URL), "--rules", rules)
			code := "import sys,urllib.request,os\nprint('ready '+str(os.getpid()),flush=True)\nfor line in sys.stdin:\n if line.strip()=='quit': break\n try: print(urllib.request.urlopen(sys.argv[1],timeout=2).read().decode(),flush=True)\n except Exception: print('blocked',flush=True)\n"
			cmd := exec.Command(testBinary, "run", "--session", s.ID, "--network", "egress", "--", "python3", "-u", "-c", code, origin.URL)
			cmd.Env = append(os.Environ(), "FOLLOW_DATA_DIR="+root)
			input, _ := cmd.StdinPipe()
			output, _ := cmd.StdoutPipe()
			if e := cmd.Start(); e != nil {
				t.Fatal(e)
			}
			t.Cleanup(func() { input.Close(); cmd.Process.Kill() })
			reader := bufio.NewReader(output)
			readyLine := readTransparentLine(t, reader)
			if !strings.HasPrefix(readyLine, "ready ") {
				t.Fatal(readyLine)
			}
			appPID, e := strconv.Atoi(strings.TrimPrefix(readyLine, "ready "))
			if e != nil {
				t.Fatal(e)
			}
			io.WriteString(input, "request\n")
			if got := readTransparentLine(t, reader); got != "local" {
				t.Fatal(got)
			}
			if crash != "none" {
				if crash == "helper" {
					b, e := os.ReadFile(fmt.Sprintf("/proc/%d/stat", appPID))
					if e != nil {
						t.Fatal(e)
					}
					fields := strings.Fields(string(b)[strings.LastIndex(string(b), ")")+1:])
					helperPID, e := strconv.Atoi(fields[1])
					if e != nil {
						t.Fatal(e)
					}
					if e = syscall.Kill(helperPID, syscall.SIGKILL); e != nil {
						t.Fatal(e)
					}
					// The live app retains routing even though its helper died.
					io.WriteString(input, "request\n")
					if got := readTransparentLine(t, reader); got != "local" {
						t.Fatal("helper loss changed routing", got)
					}
				}
				// Read only exact owned supervisor argv; never dump the host process list.
				entries, _ := os.ReadDir("/proc")
				killed := false
				for _, e := range entries {
					pid, err := strconv.Atoi(e.Name())
					if err != nil {
						continue
					}
					b, _ := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
					argv := strings.Split(string(b), "\x00")
					if len(argv) > 2 && argv[1] == "_network" && argv[2] == filepath.Join(c.Runtime, "launch.json") {
						syscall.Kill(pid, syscall.SIGKILL)
						killed = true
						break
					}
				}
				if !killed {
					t.Fatal("owned manager not found")
				}
				time.Sleep(time.Second)
				io.WriteString(input, "request\n")
				if got := readTransparentLine(t, reader); got != "blocked" {
					t.Fatal("failed capture fell back live", got)
				}
			} else {
				requireCLI(t, root, "network", "stop", "--session", s.ID, "egress")
				before := proofHashes(t, f.dir)
				io.WriteString(input, "request\n")
				if got := readTransparentLine(t, reader); got != "local" {
					t.Fatal("stop changed routing", got)
				}
				assertProofUnchanged(t, f.dir, before)
			}
			if crash == "helper" {
				os.WriteFile(filepath.Join(f.dir, "config.json"), []byte("broken"), 0600)
			}
			// A crashed/corrupt recording reports an incomplete capture on terminate.
			_, _ = cli(root, "network", "terminate", "--session", s.ID, "egress")
			io.WriteString(input, "request\n")
			if got := readTransparentLine(t, reader); got != "direct" {
				t.Fatal("explicit terminate failed to release routing", got)
			}
			io.WriteString(input, "quit\n")
			input.Close()
			done := make(chan error, 1)
			go func() { done <- cmd.Wait() }()
			select {
			case e := <-done:
				if crash == "none" && e != nil {
					t.Fatal(e)
				}
			case <-time.After(8 * time.Second):
				t.Fatal("scope cleanup timeout")
			}
			// A killed helper cannot remove its empty cgroup after the app exits.
			// Repeating source termination is the supported recovery operation.
			if crash == "helper" {
				eventually(t, func() bool {
					entries, _ := os.ReadDir("/sys/fs/cgroup")
					for _, v := range entries {
						if strings.HasPrefix(v.Name(), "follow_0_"+c.ID+"_") {
							b, _ := os.ReadFile(filepath.Join("/sys/fs/cgroup", v.Name(), "cgroup.events"))
							if !strings.Contains(string(b), "populated 0") {
								return false
							}
						}
					}
					return true
				})
				_, _ = cli(root, "network", "terminate", "--session", s.ID, "egress")
			}
			entries, _ := os.ReadDir("/sys/fs/cgroup")
			for _, v := range entries {
				if strings.HasPrefix(v.Name(), "follow_0_"+c.ID+"_") {
					t.Fatal("scope cleanup incomplete", v.Name())
				}
			}

		})
	}
}

func TestTransparentSetupCheckAndMigration(t *testing.T) {
	requireTransparentNamespace(t)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("FOLLOW_MITMDUMP", "/root/.cache/follow-network/venv/bin/mitmdump")
	target := filepath.Join(t.TempDir(), ".follow.json")
	c := followConfig{Version: 1, DefaultNetwork: "egress", Network: map[string]networkProfile{"egress": {Env: map[string]*string{"HTTPS_PROXY": stringValue("${proxy.url}")}, Clients: map[string]clientSetup{"urllib": {Check: []string{"python3", "-c", `import os,urllib.request; r=urllib.request.urlopen(os.environ['FOLLOW_CHECK_URL'],timeout=3); assert r.status==200`}}}}}}
	atomicJSON(target, c)
	requireCLI(t, t.TempDir(), "setup", "--config", target, "--transparent")
	migrated, e := configAt(target)
	if e != nil {
		t.Fatal(e)
	}
	if migrated.Version != 2 || migrated.Network["egress"].Capture != transparentMode || migrated.Network["egress-explicit"].Capture != "explicit" {
		t.Fatalf("migration: %+v", migrated)
	}
	requireCLI(t, t.TempDir(), "setup", "--config", target, "--check")
}

func requireTransparentNamespace(t *testing.T) {
	t.Helper()
	if os.Getenv("FOLLOW_TRANSPARENT_TEST") != "1" {
		t.Skip("run explicitly in a private net namespace")
	}
	a, _ := os.Readlink("/proc/self/ns/net")
	b, _ := os.Readlink("/proc/1/ns/net")
	if os.Geteuid() != 0 || a == b {
		t.Fatal("transparent integration requires root in a private net namespace")
	}
	cmd := exec.Command("ip", "link", "set", "lo", "up")
	if b, e := cmd.CombinedOutput(); e != nil {
		t.Fatalf("loopback: %s %v", b, e)
	}
}
func urlPort(raw string) string {
	_, p, _ := net.SplitHostPort(strings.TrimPrefix(strings.TrimPrefix(raw, "https://"), "http://"))
	return p
}

func TestTransparentValidation(t *testing.T) {
	for _, p := range []networkProfile{{Capture: "invalid"}, {Capture: transparentMode, Ports: []int{0}}, {Capture: transparentMode, Ports: []int{443, 443}}, {Capture: transparentMode, Bypass: []string{"example.com"}}, {Capture: transparentMode, CommandPrefix: []string{"node"}}} {
		if validateConfig(followConfig{Version: 2, Network: map[string]networkProfile{"egress": p}}) == nil {
			t.Fatalf("accepted invalid profile: %+v", p)
		}
	}
	status := managedNetworkStatus{Listen: "127.0.0.1:12345", Listen6: "[::1]:12346"}
	c := networkConfig{Capture: transparentMode, Ports: []int{443}, Bypass: []string{"127.0.0.0/8", "::1/128"}}
	rules, e := scopeRules("follow_0_"+strings.Repeat("0", 24)+"_"+strings.Repeat("1", 24), c, status, true)
	if e != nil {
		t.Fatal(e)
	}
	for _, v := range []string{"cgroupv2 level 1", "ipv4", "ipv6", "tcp reset", "ip daddr 127.0.0.0/8 return", "ip6 daddr ::1/128 return"} {
		if !strings.Contains(rules, v) {
			t.Fatal("missing rule", v)
		}
	}
	if _, e := scopeRules("follow_bad; injected", c, status, false); e == nil {
		t.Fatal("accepted unsafe scope")
	}
}

func TestTransparentOrderedReplay(t *testing.T) {
	requireTransparentNamespace(t)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, _, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	var upstream atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { upstream.Add(1); fmt.Fprint(w, "live") }))
	defer origin.Close()
	path := saveReplayFixture(t, smallReplayFixture(origin.URL+"/replay"))
	_, f := managedFixture(t, root, s, "replay", "--capture", "transparent", "--ports", urlPort(origin.URL), "--replay", path)
	b := requireCLI(t, root, "run", "--session", s.ID, "--network", "replay", "--", "curl", "-fsS", origin.URL+"/replay")
	if string(b) != "first" || upstream.Load() != 0 {
		t.Fatalf("replay reached upstream: %s %d", b, upstream.Load())
	}
	requireCLI(t, root, "network", "stop", "--session", s.ID, "replay")
	requireCLI(t, root, "network", "inspect", "--assert-replay", f.dir)
}

func TestTransparentConcurrentSessionsAndDefaults(t *testing.T) {
	requireTransparentNamespace(t)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	var upstream atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { upstream.Add(1); fmt.Fprint(w, "unexpected") }))
	defer origin.Close()
	type result struct {
		output []byte
		err    error
		want   string
	}
	results := make(chan result, 2)
	for _, body := range []string{"first", "second"} {
		s, _, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
		rules := filepath.Join(t.TempDir(), "rules.json")
		atomicJSON(rules, networkRules{Schema: 1, DefaultAction: "reject", Rules: []networkRule{{ID: "reply", Method: "GET", URL: origin.URL + "/", Action: "respond", Response: &networkResponse{Status: 200, Body: body}}}})
		// Exercise the no-config default, rather than passing --capture.
		ready := requireCLI(t, root, "network", "start", "--session", s.ID, "--ports", urlPort(origin.URL), "--rules", rules, "egress")
		if !strings.Contains(string(ready), `"capture_mode":"transparent"`) {
			t.Fatalf("default mode: %s", ready)
		}
		go func(root, id, want string) {
			b, e := cli(root, "run", "--session", id, "--network", "egress", "--", "python3", "-u", "-c", `import urllib.request,sys,time
for _ in range(3):
 print(urllib.request.urlopen(sys.argv[1],timeout=3).read().decode());time.sleep(.1)`, origin.URL)
			results <- result{b, e, want}
		}(root, s.ID, body)
	}
	for range 2 {
		select {
		case r := <-results:
			if r.err != nil || strings.TrimSpace(string(r.output)) != strings.TrimSuffix(strings.Repeat(r.want+"\n", 3), "\n") {
				t.Fatalf("scope mixup: %s %v", r.output, r.err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("concurrent launch deadline")
		}
	}
	if upstream.Load() != 0 {
		t.Fatal("local rules reached upstream")
	}
	legacy := filepath.Join(t.TempDir(), ".follow.json")
	atomicJSON(legacy, followConfig{Version: 1, Network: map[string]networkProfile{"egress": {}}})
	t.Setenv("FOLLOW_CONFIG", legacy)
	s, _, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	ready := requireCLI(t, root, "network", "start", "--session", s.ID, "egress")
	if !strings.Contains(string(ready), `"capture_mode":"explicit"`) {
		t.Fatalf("legacy changed mode: %s", ready)
	}
}

func TestTransparentInheritedScopeAndCompatibility(t *testing.T) {
	requireTransparentNamespace(t)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, _, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	var upstream atomic.Int32
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { upstream.Add(1); fmt.Fprint(w, "live") }))
	defer origin.Close()
	ca := filepath.Join(t.TempDir(), "origin.pem")
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw}), 0600)
	t.Setenv("SSL_CERT_FILE", ca) // Must remain trusted on the bypassed TLS leg too.
	rules := filepath.Join(t.TempDir(), "rules.json")
	atomicJSON(rules, networkRules{Schema: 1, DefaultAction: "observe", Rules: []networkRule{{ID: "local", Method: "GET", URL: origin.URL + "/local", Action: "respond", Response: &networkResponse{Status: 200, Body: "local"}}}})
	c, f := managedFixture(t, root, s, "egress", "--capture", "transparent", "--ports", urlPort(origin.URL), "--upstream-ca", ca, "--rules", rules)
	run := func(command ...string) []byte {
		return requireCLI(t, root, append([]string{"run", "--session", s.ID, "--network", "egress", "--"}, command...)...)
	}
	out := run("sh", "-c", `curl -fsS "$1/local"; python3 -c 'import urllib.request,sys;print(urllib.request.urlopen(sys.argv[1]).read().decode())' "$1/python"`, "probe", origin.URL)
	if !strings.Contains(string(out), "locallive") {
		t.Fatalf("child output: %s", out)
	}
	if upstream.Load() != 1 {
		t.Fatalf("local response reached origin: %d", upstream.Load())
	}
	i, e := scanNetwork(f.dir, true)
	if e != nil || i.Requests != 2 || i.Coverage != "observed-scoped-ports" {
		t.Fatalf("child capture: %+v %v", i, e)
	}
	// Same curl process name outside the cgroup is not intercepted.
	b, e := exec.Command("curl", "--cacert", ca, "-fsS", origin.URL+"/unselected").CombinedOutput()
	if e != nil || string(b) != "live" {
		t.Fatalf("control: %s %v", b, e)
	}
	i, _ = scanNetwork(f.dir, false)
	if i.Requests != 2 {
		t.Fatal("unselected request captured")
	}
	goClient := filepath.Join(t.TempDir(), "client")
	build := exec.Command("go", "build", "-p", "1", "-o", goClient, "./testdata/capture_client")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off", "GOMAXPROCS=2")
	if b, e := build.CombinedOutput(); e != nil {
		t.Fatalf("tiny Go fixture: %s %v", b, e)
	}
	run("sh", "-c", `"$1" "$2/go" payload`, "probe", goClient, origin.URL)
	run("node", "-e", `fetch(process.argv[1]).then(async r=>{if(r.status!==200)process.exit(2);console.log(await r.text())}).catch(()=>process.exit(1))`, origin.URL+"/node")
	i, e = scanNetwork(f.dir, false)
	if e != nil || i.Requests != 4 {
		t.Fatalf("Go/Node captured: %d %v", i.Requests, e)
	}
	// Other ports pass through, including real TLS using the caller's CA.
	direct := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "direct-tls") }))
	defer direct.Close()
	out = run("python3", "-c", `import urllib.request,sys;print(urllib.request.urlopen(sys.argv[1]).read().decode())`, direct.URL)
	if !strings.Contains(string(out), "direct-tls") {
		t.Fatal(string(out))
	}
	tcp, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer tcp.Close()
	go func() {
		conn, e := tcp.Accept()
		if e != nil {
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(5 * time.Second))
		b := make([]byte, 4)
		io.ReadFull(conn, b)
		conn.Write(b)
	}()
	_, port, _ := net.SplitHostPort(tcp.Addr().String())
	run("python3", "-c", `import socket,sys;s=socket.create_connection(('127.0.0.1',int(sys.argv[1])),3);s.sendall(b'abc\x00');assert s.recv(4)==b'abc\x00'`, port)
	// Stop seals evidence but leaves the existing routing backend alive.
	requireCLI(t, root, "network", "stop", "--session", s.ID, "egress")
	before := proofHashes(t, f.dir)
	if _, e := cli(root, "run", "--session", s.ID, "--network", "egress", "--", "true"); e == nil {
		t.Fatal("new launch after recording stop accepted")
	}
	assertProofUnchanged(t, f.dir, before)
	requireCLI(t, root, "network", "terminate", "--session", s.ID, "egress")
	entries, _ := os.ReadDir("/sys/fs/cgroup")
	for _, v := range entries {
		if strings.HasPrefix(v.Name(), "follow_0_"+c.ID+"_") {
			t.Fatal("scope left behind", v.Name())
		}
	}
}

func TestTransparentTerminalAndUnprivilegedApplication(t *testing.T) {
	requireTransparentNamespace(t)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, _, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "live") }))
	defer origin.Close()
	c, f := managedFixture(t, root, s, "egress", "--capture", "transparent", "--ports", urlPort(origin.URL))
	marker := filepath.Join(t.TempDir(), "input")
	p := terminalCLI(t, root, "run", "--session", s.ID, "--network", "egress", "--", "sh", "-c", `read value; printf '%s' "$value" > "$1"`, "probe", marker)
	p.master.WriteString("terminal-input\n")
	select {
	case <-p.done:
		if p.err != nil {
			t.Fatal(p.err)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("terminal stdin blocked")
	}
	b, e := os.ReadFile(marker)
	if e != nil || string(b) != "terminal-input" {
		t.Fatalf("terminal input: %s %v", b, e)
	}
	status, e := requestManaged(c, "status", time.Second)
	if e != nil {
		t.Fatal(e)
	}
	file, e := os.CreateTemp("", "follow-unprivileged-launch-")
	if e != nil {
		t.Fatal(e)
	}
	path := file.Name()
	file.Close()
	defer os.Remove(path)
	atomicJSON(path, transparentLaunch{Config: c, Status: status, Argv: []string{"/bin/sh", "-c", `test "$(id -u)" = 65534 && curl -fsS "$1"`, "probe", origin.URL}, Env: []string{"PATH=/usr/bin:/bin"}, Directory: "/tmp"})
	if e := os.Chown(path, 65534, 65534); e != nil {
		t.Fatal(e)
	}
	cmd := exec.Command(testBinary, "_transparent_run", path)
	cmd.Env = append(os.Environ(), "SUDO_UID=65534", "SUDO_GID=65534")
	if b, e := cmd.CombinedOutput(); e != nil || string(b) != "live" {
		t.Fatalf("credential drop: %s %v", b, e)
	}
	i, e := scanNetwork(f.dir, false)
	if e != nil || i.Requests != 1 {
		t.Fatalf("unprivileged request missing: %d %v", i.Requests, e)
	}
}

func TestTransparentIPv6AndCIDRBypass(t *testing.T) {
	requireTransparentNamespace(t)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, _, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	listener, e := net.Listen("tcp6", "[::1]:0")
	if e != nil {
		t.Fatal(e)
	}
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ipv6") }))
	origin.Listener = listener
	origin.Start()
	defer origin.Close()
	_, f := managedFixture(t, root, s, "v6", "--capture", "transparent", "--ports", urlPort(origin.URL))
	requireCLI(t, root, "run", "--session", s.ID, "--network", "v6", "--", "sh", "-c", `curl -gfsS "$1"`, "probe", origin.URL)
	i, e := scanNetwork(f.dir, false)
	if e != nil || i.Requests != 1 {
		t.Fatalf("IPv6 capture: %d %v", i.Requests, e)
	}
	_, bypass := managedFixture(t, root, s, "bypass", "--capture", "transparent", "--ports", urlPort(origin.URL), "--bypass", "::1/128")
	requireCLI(t, root, "run", "--session", s.ID, "--network", "bypass", "--", "curl", "-gfsS", origin.URL)
	i, e = scanNetwork(bypass.dir, false)
	if e != nil || i.Requests != 0 {
		t.Fatalf("CIDR bypass: %d %v", i.Requests, e)
	}
	if b, e := cli(root, "run", "--session", s.ID, "--network", "v6", "--", "sh", "-c", "exit 23"); e == nil || !strings.Contains(e.Error(), strconv.Itoa(23)) {
		t.Fatalf("exit status: %s %v", b, e)
	}
}
