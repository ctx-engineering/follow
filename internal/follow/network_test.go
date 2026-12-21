package follow

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type networkFixture struct {
	cmd             *exec.Cmd
	dir, listen, ca string
	done            chan error
	waited          bool
	log             bytes.Buffer
}

func networkFixtureStart(t *testing.T, args ...string) *networkFixture {
	t.Helper()
	if _, err := findNetworkBackend(); err != nil {
		t.Skip("network integration requires scripts/install-network")
	}
	f := &networkFixture{dir: filepath.Join(t.TempDir(), "network capture"), done: make(chan error, 1)}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	f.cmd = exec.CommandContext(ctx, testBinary, append([]string{"network", "record", "--out", f.dir, "--listen", "127.0.0.1:0"}, args...)...)
	f.cmd.Env = append(cleanEnv(), "FOLLOW_SESSION=", "GORACE=atexit_sleep_ms=0")
	f.cmd.Stderr = &f.log
	pipe, err := f.cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { f.done <- f.cmd.Wait() }()
	t.Cleanup(func() {
		if !f.waited {
			_ = f.cmd.Process.Signal(os.Interrupt)
			select {
			case <-f.done:
			case <-time.After(6 * time.Second):
				_ = f.cmd.Process.Kill()
				<-f.done
			}
		}
		cancel()
	})
	ready := make(chan []byte, 1)
	go func() { b, _ := bufio.NewReader(pipe).ReadBytes('\n'); ready <- b }()
	select {
	case b := <-ready:
		var r struct{ Listen, CA string }
		if json.Unmarshal(b, &r) != nil || r.Listen == "" {
			err := <-f.done
			f.waited = true
			t.Fatalf("proxy startup: %s %s %v", b, f.log.String(), err)
		}
		f.listen, f.ca = r.Listen, r.CA
	case <-time.After(20 * time.Second):
		t.Fatal("proxy startup timeout")
	}
	return f
}

func (f *networkFixture) stop(t *testing.T) networkInspection {
	t.Helper()
	if err := f.cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.done:
		f.waited = true
	case <-time.After(7 * time.Second):
		t.Fatal("network shutdown timeout")
	}
	i, err := inspectNetwork(f.dir, true)
	if err != nil {
		t.Fatalf("inspection: %v; backend: %s", err, readNetworkLog(f.dir))
	}
	if strings.Contains(f.log.String(), "DATA RACE") {
		t.Fatal(f.log.String())
	}
	return i
}
func readNetworkLog(dir string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "backend.log"))
	return string(b)
}
func networkClient(t *testing.T, f *networkFixture, trust bool) *http.Client {
	t.Helper()
	p, _ := url.Parse("http://" + f.listen)
	tr := &http.Transport{Proxy: http.ProxyURL(p), DisableKeepAlives: true}
	if trust {
		data, err := os.ReadFile(f.ca)
		if err != nil {
			t.Fatal(err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(data) {
			t.Fatal("invalid proxy CA")
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
func networkGet(t *testing.T, c *http.Client, target string) (int, []byte) {
	t.Helper()
	r, err := c.Get(target)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	return r.StatusCode, b
}
func networkRulesFile(t *testing.T, r networkRules) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "rules.json")
	if err := atomicJSON(p, r); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestNetworkObserveRespondAndIntegrity(t *testing.T) {
	var accepts, requests atomic.Int32
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Add("X-Duplicate", "one")
		w.Header().Add("X-Duplicate", "two")
		body, _ := io.ReadAll(r.Body)
		if len(body) == 0 {
			body = []byte("upstream")
		}
		_, _ = w.Write(body)
	}))
	upstream.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			accepts.Add(1)
		}
	}
	upstream.Start()
	defer upstream.Close()
	rules := networkRules{Schema: 1, DefaultAction: "reject", Rules: []networkRule{
		{ID: "local", Method: "GET", URL: upstream.URL + "/local", Action: "respond", Response: &networkResponse{Status: 201, Body: "local-body"}},
		{ID: "observe", Method: "POST", URL: upstream.URL + "/observe?q=a%2Fb", Action: "observe"},
	}}
	f := networkFixtureStart(t, "--rules", networkRulesFile(t, rules))
	client := networkClient(t, f, false)
	status, body := networkGet(t, client, upstream.URL+"/local")
	if status != 201 || string(body) != "local-body" {
		t.Fatal(status, string(body))
	}
	if accepts.Load() != 0 || requests.Load() != 0 {
		t.Fatal("local response contacted upstream")
	}
	status, _ = networkGet(t, client, upstream.URL+"/unmatched")
	if status != 502 || accepts.Load() != 0 {
		t.Fatal("unmatched policy contacted upstream")
	}
	payload := []byte{0, 1, 2, 255, 128, '\r', '\n'}
	response, err := client.Post(upstream.URL+"/observe?q=a%2Fb", "application/octet-stream", bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if !bytes.Equal(payload, got) || requests.Load() != 1 {
		t.Fatal("forwarded bytes differ")
	}
	i := f.stop(t)
	if i.State != "stopped" || i.Integrity != "verified" || i.Requests != 3 || i.Responses != 3 || i.LocalResponses != 1 || i.Errors != 0 || i.Gaps != 0 {
		t.Fatalf("summary %+v; backend %s", i, readNetworkLog(f.dir))
	}
	found := false
	for _, e := range i.Records {
		if e.Kind == "response" && e.Route == "observe" {
			found = bytes.Equal(e.Message.Body, payload) && len(e.Message.Headers) >= 2
		}
	}
	if !found {
		t.Fatal("binary body not retained")
	}
	if err := os.WriteFile(filepath.Join(f.dir, "events.jsonl"), []byte("tampered\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := inspectNetwork(f.dir, false); err == nil {
		t.Fatal("tamper accepted")
	}
}

func TestNetworkHTTPSBothTrustLegsAndLocalNoContact(t *testing.T) {
	var accepts, requests atomic.Int32
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests.Add(1); _, _ = w.Write([]byte("tls-upstream")) }))
	upstream.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			accepts.Add(1)
		}
	}
	upstream.StartTLS()
	defer upstream.Close()
	ca := filepath.Join(t.TempDir(), "upstream.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: upstream.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	rules := networkRules{Schema: 1, DefaultAction: "observe", Rules: []networkRule{{ID: "tls-local", Method: "GET", URL: upstream.URL + "/local", Action: "respond", Response: &networkResponse{Status: 200, Body: "tls-local"}}}}
	f := networkFixtureStart(t, "--rules", networkRulesFile(t, rules), "--upstream-ca", ca)
	untrusted := networkClient(t, f, false)
	if response, err := untrusted.Get(upstream.URL + "/trust-fail"); err == nil {
		response.Body.Close()
		t.Fatal("untrusted interception accepted")
	}
	trusted := networkClient(t, f, true)
	_, body := networkGet(t, trusted, upstream.URL+"/local")
	if string(body) != "tls-local" || accepts.Load() != 0 || requests.Load() != 0 {
		t.Fatalf("local TLS contacted upstream: %d %d", accepts.Load(), requests.Load())
	}
	_, body = networkGet(t, trusted, upstream.URL+"/observe")
	if string(body) != "tls-upstream" || requests.Load() != 1 {
		t.Fatal("trusted upstream failed")
	}
	i := f.stop(t)
	if i.Gaps == 0 || i.State != "incomplete" || i.LocalResponses != 1 {
		t.Fatalf("missing TLS gap %+v", i)
	}
	// A separately owned proxy with no upstream CA must reject the test origin.
	f2 := networkFixtureStart(t)
	status, _ := networkGet(t, networkClient(t, f2, true), upstream.URL+"/untrusted-origin")
	if status != 502 || requests.Load() != 1 {
		t.Fatal("upstream verification bypassed")
	}
	j := f2.stop(t)
	if j.Errors == 0 && j.Gaps == 0 {
		t.Fatal("missing upstream trust failure")
	}
}

func TestNetworkReverseIngressAndBodyLimit(t *testing.T) {
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(202)
		_, _ = w.Write([]byte("0123456789"))
	}))
	defer upstream.Close()
	f := networkFixtureStart(t, "--upstream", upstream.URL, "--body-bytes", "4")
	client := &http.Client{Timeout: 5 * time.Second}
	status, body := networkGet(t, client, "http://"+f.listen+"/inbound")
	if status != 202 || string(body) != "0123456789" || requests.Load() != 1 {
		t.Fatal("ingress forwarding failed")
	}
	large, err := client.Post("http://"+f.listen+"/too-large", "application/octet-stream", bytes.NewReader(bytes.Repeat([]byte("x"), (1<<20)+1)))
	if err == nil {
		_, _ = io.Copy(io.Discard, large.Body)
		large.Body.Close()
		if large.StatusCode < 400 {
			t.Fatal("oversized request accepted")
		}
	}
	if requests.Load() != 1 {
		t.Fatal("oversized request reached origin application")
	}
	i := f.stop(t)
	if i.Config.Direction != "inbound" || i.Truncated != 1 || i.State != "incomplete" {
		t.Fatalf("body truncation missing: %+v", i)
	}
	for _, e := range i.Records {
		if e.Kind == "response" && (string(e.Message.Body) != "0123" || e.Message.BodyBytes != 10) {
			t.Fatal("invalid bounded body")
		}
	}
}

func TestNetworkDeadlineQuotaAndUnsupportedUpgrade(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
		_, _ = w.Write(bytes.Repeat([]byte("x"), 1024))
	}))
	defer upstream.Close()
	f := networkFixtureStart(t, "--timeout", "1")
	client := networkClient(t, f, false)
	req, _ := http.NewRequest("GET", upstream.URL+"/upgrade", nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 502 {
		t.Fatal("upgrade not rejected")
	}
	response, err = client.Get(upstream.URL + "/slow")
	if err == nil {
		response.Body.Close()
	}
	i := f.stop(t)
	if i.Errors == 0 {
		t.Fatal("deadline not retained")
	}
	f2 := networkFixtureStart(t, "--max-bytes", "8192")
	c2 := networkClient(t, f2, false)
	for range 8 {
		response, err := c2.Get(upstream.URL + "/quota")
		if err != nil {
			break
		}
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
	}
	select {
	case <-f2.done:
		f2.waited = true
	case <-time.After(5 * time.Second):
		t.Fatal("quota did not stop backend")
	}
	j, err := inspectNetwork(f2.dir, false)
	if err != nil || j.State != "incomplete" || j.Gaps == 0 {
		t.Fatalf("quota evidence %+v %v; %s", j, err, readNetworkLog(f2.dir))
	}
	info, _ := os.Stat(filepath.Join(f2.dir, "events.jsonl"))
	if info.Size() > 8192 {
		t.Fatal("evidence cap exceeded")
	}
}

func TestNetworkRuleValidationAndImmutableOutput(t *testing.T) {
	good := networkRules{Schema: 1, DefaultAction: "observe", Rules: []networkRule{}}
	if err := validateNetworkRules(good); err != nil {
		t.Fatal(err)
	}
	if canonicalNetworkURL("https://EXAMPLE.test:443/a?x=%2F") != "https://example.test/a?x=%2F" {
		t.Fatal("URL normalization changed path/query")
	}
	duplicate := networkRules{Schema: 1, DefaultAction: "reject", Rules: []networkRule{
		{ID: "one", Method: "GET", URL: "https://EXAMPLE.test:443/a", Action: "observe"},
		{ID: "two", Method: "GET", URL: "https://example.test/a", Action: "observe"},
	}}
	if validateNetworkRules(duplicate) == nil {
		t.Fatal("normalized duplicate selector accepted")
	}

	for _, r := range []networkRules{{Schema: 1}, {Schema: 1, DefaultAction: "replay"}, {Schema: 1, DefaultAction: "reject", Rules: []networkRule{{ID: "bad", Method: "GET", URL: "http://example.test/", Action: "respond", Response: &networkResponse{Status: 200, Headers: map[string]string{"Content-Length": "5"}}}}}} {
		if validateNetworkRules(r) == nil {
			t.Fatal("invalid rule accepted")
		}
	}
	dir := t.TempDir()
	var stdout, stderr bytes.Buffer
	err := networkCommand([]string{"record", "--out", dir, "--listen", "0.0.0.0:0"}, &stdout, &stderr)
	if err == nil {
		t.Fatal("public listener accepted")
	}
	if _, err := findNetworkBackend(); err == nil {
		err = networkCommand([]string{"record", "--out", dir}, &stdout, &stderr)
		if err == nil || !strings.Contains(err.Error(), "new directory") {
			t.Fatalf("existing output overwritten: %v", err)
		}
	}
}

func TestNetworkAbruptSupervisorDeath(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(4 * time.Second):
		}
	}))
	defer upstream.Close()
	f := networkFixtureStart(t)
	client := networkClient(t, f, false)
	result := make(chan struct{})
	go func() {
		defer close(result)
		response, err := client.Get(upstream.URL + "/pending")
		if err == nil {
			response.Body.Close()
		}
	}()
	eventually(t, func() bool {
		i, err := inspectNetwork(f.dir, false)
		return err == nil && i.Requests == 1 && i.Pending == 1
	})
	if err := f.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	<-f.done
	f.waited = true
	eventually(t, func() bool {
		c, err := net.DialTimeout("tcp", f.listen, 100*time.Millisecond)
		if err == nil {
			c.Close()
		}
		return err != nil
	})
	select {
	case <-result:
	case <-time.After(5 * time.Second):
		t.Fatal("client outlived killed backend")
	}
	i, err := inspectNetwork(f.dir, false)
	if err != nil || i.State != "interrupted" || i.Integrity != "unfinalized" || i.Pending != 1 {
		t.Fatalf("interruption misreported: %+v %v", i, err)
	}
}
