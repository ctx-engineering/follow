package follow

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func managedFixture(t *testing.T, root string, s Session, name string, options ...string) (networkConfig, *networkFixture) {
	t.Helper()
	if _, err := findNetworkBackend(); err != nil {
		t.Skip("network integration requires scripts/install-network")
	}
	args := append([]string{"network", "start", "--session", s.ID, "--capture", "explicit"}, options...)
	data, err := cli(root, append(args, name)...)
	if err != nil {
		filepath.WalkDir(root, func(path string, d os.DirEntry, e error) error {
			if e == nil && (d.Name() == "backend.log" || d.Name() == "manager.log") {
				b, _ := os.ReadFile(path)
				if len(b) > 4096 {
					b = b[len(b)-4096:]
				}
				t.Logf("backend diagnostic: %s", b)
			}
			return nil
		})
		t.Fatalf("managed start: %s %v", data, err)
	}
	var ready struct{ ID, Name, Directory, Listen, CA string }
	if err := json.Unmarshal(data, &ready); err != nil || ready.ID == "" || ready.Name != name || ready.Listen == "" {
		t.Fatalf("ready: %s %v", data, err)
	}
	var c networkConfig
	if err := readJSON(filepath.Join(ready.Directory, "config.json"), &c); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if log, _ := os.ReadFile(filepath.Join(c.Runtime, "manager.log")); bytes.Contains(log, []byte("DATA RACE")) {
			t.Errorf("manager race: %s", log)
		}
		_, _ = requestManaged(c, "terminate", 10*time.Second)
	})
	return c, &networkFixture{dir: ready.Directory, listen: ready.Listen, ca: ready.CA}
}

func requireCLI(t *testing.T, root string, args ...string) []byte {
	t.Helper()
	b, err := cli(root, args...)
	if err != nil {
		t.Fatalf("%v: %s %v", args, b, err)
	}
	return b
}
func getBody(t *testing.T, client *http.Client, target string) string {
	t.Helper()
	r, err := client.Get(target)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	b, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil || r.StatusCode != 200 {
		t.Fatalf("HTTP: %d %s %v", r.StatusCode, b, err)
	}
	return string(b)
}
func proofHashes(t *testing.T, dir string) map[string]string {
	t.Helper()
	result := map[string]string{}
	for _, name := range []string{"config.json", "addon.py", "events.jsonl", "final.json"} {
		hash, _, err := digest(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		result[name] = hash
	}
	return result
}
func assertProofUnchanged(t *testing.T, dir string, before map[string]string) {
	t.Helper()
	for file, hash := range proofHashes(t, dir) {
		if before[file] != hash {
			t.Fatalf("sealed %s changed", file)
		}
	}
}

func TestManagedNetworkSessionLifecycle(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	readyCommands(t, s, dir)
	var upstream atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { upstream.Add(1); io.WriteString(w, "upstream") }))
	defer origin.Close()
	rules := filepath.Join(t.TempDir(), "rules.json")
	if err := atomicJSON(rules, networkRules{Schema: 1, DefaultAction: "observe", Rules: []networkRule{{ID: "fake", Method: "GET", URL: origin.URL + "/fake", Action: "respond", Response: &networkResponse{Status: 200, Body: "local"}}}}); err != nil {
		t.Fatal(err)
	}
	_, outbound := managedFixture(t, root, s, "egress", "--rules", rules)
	_, inbound := managedFixture(t, root, s, "ingress", "--upstream", origin.URL)
	client := networkClient(t, outbound, true)
	if getBody(t, client, origin.URL+"/live") != "upstream" || getBody(t, client, origin.URL+"/fake") != "local" {
		t.Fatal("policy routing")
	}
	direct := &http.Client{Timeout: 3 * time.Second}
	if getBody(t, direct, "http://"+inbound.listen+"/incoming") != "upstream" {
		t.Fatal("ingress")
	}
	if upstream.Load() != 2 {
		t.Fatal("local response contacted upstream")
	}
	requireCLI(t, root, "rename", s.ID, "managed")
	t.Setenv("FOLLOW_SESSION", s.ID)
	var env map[string]string
	if err := json.Unmarshal(requireCLI(t, root, "network", "env", "--json", "egress"), &env); err != nil {
		t.Fatal(err)
	}
	if env["HTTPS_PROXY"] != "http://"+outbound.listen || env["NO_PROXY"] != "" || env["SSL_CERT_FILE"] != outbound.ca {
		t.Fatalf("routing env: %v", env)
	}
	if _, err := cli(root, "network", "start", "--session", "managed", "egress"); err == nil {
		t.Fatal("duplicate source accepted")
	}
	var probe networkProbeResult
	if err := json.Unmarshal(requireCLI(t, root, "network", "probe", "--url", origin.URL+"/fake", "egress"), &probe); err != nil || !probe.Captured || probe.UpstreamObserved || probe.Route != "respond" {
		t.Fatalf("local probe: %+v %v", probe, err)
	}
	requireCLI(t, root, "network", "probe", "--url", "http://"+inbound.listen+"/check", "ingress")
	if _, err := cli(root, "network", "probe", "--url", origin.URL, "ingress"); err == nil {
		t.Fatal("inbound bypass probe accepted")
	}
	sendCommand(t, s, "printf 'network marker\\n'")
	commandRows(t, dir, 1, true)
	requireCLI(t, root, "mark", "--kind", "expectation", "HTTP response should be local")
	requireCLI(t, root, "network", "stop", "egress")
	beforeOut := proofHashes(t, outbound.dir)
	if getBody(t, client, origin.URL+"/fake") != "local" {
		t.Fatal("stopped source changed policy")
	}
	requireCLI(t, root, "network", "stop", "egress")
	if _, err := cli(root, "network", "probe", "--url", origin.URL, "egress"); err == nil {
		t.Fatal("post-stop probe accepted")
	}
	requireCLI(t, root, "stop", "managed")
	beforeIn := proofHashes(t, inbound.dir)
	final, _ := os.ReadFile(filepath.Join(dir, "recording-final.json"))
	requireCLI(t, root, "stop")
	final2, _ := os.ReadFile(filepath.Join(dir, "recording-final.json"))
	if !bytes.Equal(final, final2) {
		t.Fatal("repeat stop replaced manifest")
	}
	if _, err := cli(root, "network", "start", "late"); err == nil {
		t.Fatal("late source accepted")
	}
	if getBody(t, client, origin.URL+"/live") != "upstream" || getBody(t, client, origin.URL+"/fake") != "local" || getBody(t, direct, "http://"+inbound.listen+"/after") != "upstream" {
		t.Fatal("stop broke routing")
	}
	assertProofUnchanged(t, outbound.dir, beforeOut)
	assertProofUnchanged(t, inbound.dir, beforeIn)
	var i Inspection
	if err := json.Unmarshal(requireCLI(t, root, "inspect", "--network", "--timeline", "--json"), &i); err != nil {
		t.Fatal(err)
	}
	if i.State != "stopped" || i.Integrity != "verified" || i.Completeness != "scoped" || len(i.Network) != 2 || len(i.RecordingFinal.Networks) != 2 {
		t.Fatalf("aggregate: %+v", i)
	}
	kinds := map[string]bool{}
	for index, e := range i.Timeline {
		kinds[e.Kind] = true
		if e.SourceID == "" || e.Seq == 0 || (index > 0 && i.Timeline[index-1].Time.After(e.Time)) {
			t.Fatal("timeline references/order")
		}
	}
	if !kinds["mark"] || !kinds["command-start"] || !kinds["request"] || !strings.Contains(i.TimelineBasis, "not causality") {
		t.Fatalf("timeline: %v", kinds)
	}
	requireCLI(t, root, "terminate")
	for _, f := range []*networkFixture{outbound, inbound} {
		conn, err := net.DialTimeout("tcp", f.listen, 200*time.Millisecond)
		if err == nil {
			conn.Close()
			t.Fatal("proxy survived terminate")
		}
	}
	if getBody(t, direct, origin.URL) != "upstream" {
		t.Fatal("terminate affected unrelated server")
	}
	if err := json.Unmarshal(requireCLI(t, root, "inspect", "--network", "--timeline", "--json"), &i); err != nil || i.Integrity != "verified" {
		t.Fatal("offline inspect", err)
	}
	assertProofUnchanged(t, outbound.dir, beforeOut)
	registry, err := os.ReadFile(filepath.Join(dir, "networks.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "networks.json")); err != nil {
		t.Fatal(err)
	}
	broken, err := Inspect(dir, false)
	if err != nil || broken.State != "corrupt" {
		t.Fatal("missing registry accepted")
	}
	if err := os.WriteFile(filepath.Join(dir, "networks.json"), registry, 0600); err != nil {
		t.Fatal(err)
	}
	manifest, _ := os.ReadFile(filepath.Join(outbound.dir, "final.json"))
	if err := os.WriteFile(filepath.Join(outbound.dir, "final.json"), append(manifest, ' '), 0600); err != nil {
		t.Fatal(err)
	}
	broken, err = Inspect(dir, false)
	if err != nil || broken.State != "corrupt" {
		t.Fatal("changed source manifest accepted")
	}
}

func TestManagedNetworkTLSProbeAndRecoveryGuard(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "sleep", "60")
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "TLS upstream") }))
	defer origin.Close()
	ca := filepath.Join(t.TempDir(), "upstream.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	_, f := managedFixture(t, root, s, "secure", "--upstream-ca", ca)
	var p networkProbeResult
	if err := json.Unmarshal(requireCLI(t, root, "network", "probe", "--session", s.ID, "--url", origin.URL+"/check", "secure"), &p); err != nil || !p.Captured || !p.UpstreamObserved {
		t.Fatalf("TLS probe %+v %v", p, err)
	}
	if _, err := recoverRecording(dir, true); err == nil || !strings.Contains(err.Error(), "managed HTTP") {
		t.Fatalf("recovery guard: %v", err)
	}
	requireCLI(t, root, "network", "terminate", "--session", s.ID, "secure")
	requireCLI(t, root, "network", "terminate", "--session", s.ID, "secure")
	requireCLI(t, root, "network", "stop", "--session", s.ID, "secure")
	eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", f.listen, 100*time.Millisecond)
		if err == nil {
			conn.Close()
		}
		return err != nil
	})
	if shellProcess(s) == "unavailable" {
		t.Fatal("source terminate killed shell")
	}
	requireCLI(t, root, "stop", s.ID)
}

func TestManagedNetworkStopPendingExchange(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "sleep", "60")
	entered, release := make(chan struct{}, 1), make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			entered <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		io.WriteString(w, "done")
	}))
	defer origin.Close()
	defer close(release)
	_, f := managedFixture(t, root, s, "slow", "--timeout", "15")
	client := networkClient(t, f, true)
	client.Timeout = 12 * time.Second
	done := make(chan error, 1)
	go func() {
		r, e := client.Get(origin.URL + "/slow")
		if e == nil {
			_, e = io.Copy(io.Discard, r.Body)
			r.Body.Close()
		}
		done <- e
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("request not received")
	}
	b, err := cli(root, "stop", s.ID)
	if err == nil {
		t.Fatalf("unresolved stop reported success: %s", b)
	}
	i, err := Inspect(dir, false)
	if err != nil || i.State != "incomplete" || len(i.Network) != 1 || i.Network[0].Capture.Pending != 1 || i.Network[0].Capture.Gaps == 0 || i.Shells[0].State != "stopped" {
		t.Fatalf("pending capture: %+v %v", i, err)
	}
	before := proofHashes(t, f.dir)
	if getBody(t, client, origin.URL+"/fast") != "done" {
		t.Fatal("pending stop disabled routing")
	}
	assertProofUnchanged(t, f.dir, before)
	// Explicit termination must still close this proxy despite incomplete capture.
	_, _ = cli(root, "terminate", s.ID)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("termination left request alive")
	}
	assertProofUnchanged(t, f.dir, before)
}

func TestManagedNetworkFailedLaunchRemainsVisible(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "sleep", "60")
	t.Setenv("FOLLOW_MITMDUMP", "/nonexistent/follow-test-backend")
	if _, err := cli(root, "network", "start", "--session", s.ID, "broken"); err == nil {
		t.Fatal("failed launch succeeded")
	}
	i, err := Inspect(dir, false)
	if err != nil || i.State != "corrupt" || len(i.Network) != 1 || i.Network[0].Name != "broken" {
		t.Fatalf("failed source hidden: %+v %v", i, err)
	}
	if _, err := cli(root, "stop", s.ID); err == nil {
		t.Fatal("failed source stop reported success")
	}
	main, err := inspectSingle(dir, false)
	if err != nil || main.State != "stopped" {
		t.Fatal("failed source prevented healthy shell stop")
	}
	if _, err := os.Stat(filepath.Join(dir, "recording-final.json")); !os.IsNotExist(err) {
		t.Fatal("published aggregate without source proof")
	}
	if _, err := cli(root, "network", "start", "--session", s.ID, "broken"); err == nil {
		t.Fatal("failed source silently replaced")
	}
	_, _ = cli(root, "terminate", s.ID)
	if shellProcess(s) != "unavailable" {
		t.Fatal("failed source prevented shell cleanup")
	}
}

func TestManagedNetworkStopDrainsAdmittedExchange(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "sleep", "60")
	entered, release := make(chan struct{}, 1), make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		select {
		case <-release:
			io.WriteString(w, "drained")
		case <-r.Context().Done():
		}
	}))
	defer origin.Close()
	c, f := managedFixture(t, root, s, "drain")
	client := networkClient(t, f, true)
	responseDone := make(chan error, 1)
	go func() {
		r, err := client.Get(origin.URL)
		if err == nil {
			_, err = io.Copy(io.Discard, r.Body)
			r.Body.Close()
		}
		responseDone <- err
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("request not admitted")
	}
	// Hold the request until capture control connects, then release well inside
	// the five-second drain. The control call is the actual freeze admission.
	stopDone := make(chan error, 1)
	go func() { _, err := requestManaged(c, "freeze", 10*time.Second); stopDone <- err }()
	time.Sleep(100 * time.Millisecond)
	close(release)
	select {
	case err := <-responseDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("response timeout")
	}
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("freeze timeout")
	}
	n, err := inspectNetwork(f.dir, true)
	if err != nil || n.State != "stopped" || n.Responses != 1 || n.Pending != 0 || n.Gaps != 0 {
		t.Fatalf("drain: %+v %v", n, err)
	}
	requireCLI(t, root, "stop", s.ID)
	i, err := Inspect(dir, false)
	if err != nil || i.State != "stopped" || i.Integrity != "verified" {
		t.Fatal("drained aggregate", err)
	}
}

func TestManagedNetworkLegacySessionGuard(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "sleep", "60")
	s.Schema = 7
	if err := atomicJSON(filepath.Join(dir, "session.json"), s); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "networks.json")); err != nil {
		t.Fatal(err)
	}
	if b, err := cli(root, "network", "start", "--session", s.ID, "legacy"); err == nil || !strings.Contains(string(b), "fresh schema-8") {
		t.Fatalf("legacy start: %s %v", b, err)
	}
	requireCLI(t, root, "stop", s.ID)
	i, err := Inspect(dir, false)
	if err != nil || i.State != "stopped" || i.Completeness != "verified" || i.RecordingFinal.NetworkRegistryHash != "" {
		t.Fatalf("legacy: %+v %v", i, err)
	}
}

func TestNetworkInspectionRetainsLatestBoundedRecords(t *testing.T) {
	dir := t.TempDir()
	id, _ := newID()
	c := networkConfig{Schema: 1, ID: id, BodyBytes: 1024, MaxBytes: 1 << 20, Rules: networkRules{Schema: 1, DefaultAction: "observe", Rules: []networkRule{}}}
	if err := atomicJSON(filepath.Join(dir, "config.json"), c); err != nil {
		t.Fatal(err)
	}
	var events bytes.Buffer
	// Tiny synthetic records exercise the view bound without network load.
	for n := 1; n <= 1005; n++ {
		kind := "gap"
		why := "bounded fixture"
		if n == 1 {
			kind = "capture-started"
			why = ""
		}
		if n == 1005 {
			kind = "capture-ended"
			why = ""
		}
		if err := json.NewEncoder(&events).Encode(networkEvent{Schema: 1, Seq: int64(n), Time: float64(n), Kind: kind, Error: why}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), events.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	i, err := scanNetwork(dir, true)
	if err != nil || !i.RecordsTruncated || len(i.Records) != 1000 || i.Records[0].Seq != 6 || i.Records[999].Seq != 1005 {
		t.Fatalf("bounded records: count=%d %v", len(i.Records), err)
	}
}

func TestManagedNetworkStreamingIsNotInterrupted(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, _, root := fixture(t, "1048576", "sleep", "60")
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "a")
		w.(http.Flusher).Flush()
		time.Sleep(2500 * time.Millisecond)
		io.WriteString(w, "b")
	}))
	defer origin.Close()
	// A one-second deadline would kill this exchange; streaming imposes none.
	_, f := managedFixture(t, root, s, "live", "--timeout", "1", "--stream")
	client := networkClient(t, f, true)
	client.Timeout = 10 * time.Second
	start := time.Now()
	r, err := client.Get(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	first := make([]byte, 1)
	if _, err := io.ReadFull(r.Body, first); err != nil || string(first) != "a" || time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("first chunk not relayed live: %q after %v: %v", first, time.Since(start), err)
	}
	rest, err := io.ReadAll(r.Body)
	if err != nil || string(rest) != "b" {
		t.Fatalf("stream interrupted: %q %v", rest, err)
	}
}
