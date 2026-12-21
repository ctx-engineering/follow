package follow

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func smallReplayFixture(target string) replayFixture {
	return replayFixture{Schema: 1, Reviewed: true, Matching: "ordered-exact-v1", Unmatched: "reject", Source: fixtureProvenance{CaptureID: strings.Repeat("a", 24), FinalSHA256: strings.Repeat("b", 64)}, Entries: []fixtureExchange{{ID: "first", SourceExchangeID: "source-1", RequestSeq: 2, ResponseSeq: 4, Request: fixtureRequest{Method: "GET", URL: target, BodySHA256: bodyHash(nil)}, Response: fixtureResponse{Status: 200, Headers: [][2]string{{"Content-Type", "text/plain"}}, Body: []byte("first")}}}}
}
func saveReplayFixture(t *testing.T, f replayFixture) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fixture.json")
	if err := atomicJSON(path, f); err != nil {
		t.Fatal(err)
	}
	return path
}
func replayRequest(t *testing.T, c *http.Client, method, target, body, flavor string) (int, []byte, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Flavor", flavor)
	req.Header.Set("Authorization", "Bearer fixture-private-header")
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, b, resp.Header
}

func TestNetworkFixtureExportAndReplay(t *testing.T) {
	var accepts, requests atomic.Int32
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	_, _ = gz.Write([]byte("small compressed response"))
	_ = gz.Close()
	payloads := [][]byte{compressed.Bytes(), {0, 255, 1, 128, 42}}
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1) - 1
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Add("X-Duplicate", "one")
		w.Header().Add("X-Duplicate", "two")
		w.Header().Set("Set-Cookie", "fixture-private-cookie")
		if n == 0 {
			w.Header().Set("Content-Encoding", "gzip")
		}
		if int(n) < len(payloads) {
			_, _ = w.Write(payloads[n])
		} else {
			w.WriteHeader(500)
		}
	}))
	origin.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			accepts.Add(1)
		}
	}
	origin.Start()
	defer origin.Close()
	capture := networkFixtureStart(t)
	client := networkClient(t, capture, false)
	client.Transport.(*http.Transport).DisableCompression = true
	target := origin.URL + "/data?access_token=fixture-private-query&q=1"
	for _, want := range payloads {
		code, b, _ := replayRequest(t, client, "POST", target, "tiny request", "vanilla")
		if code != 200 || !bytes.Equal(b, want) {
			t.Fatalf("capture %d %q", code, b)
		}
	}
	if err := exportFixture(capture.dir, filepath.Join(t.TempDir(), "active.json"), nil, nil, nil); err == nil {
		t.Fatal("exported active capture")
	}
	captured := capture.stop(t)
	if captured.State != "stopped" {
		t.Fatalf("capture: %+v", captured)
	}
	before := proofHashes(t, capture.dir)
	path := filepath.Join(t.TempDir(), "draft.json")
	if err := fixtureCommand([]string{"export", "--out", path, "--match-headers", "content-type,x-flavor", capture.dir}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	for _, secret := range []string{"fixture-private-header", "fixture-private-cookie", "fixture-private-query"} {
		if bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("export leaked %s", secret)
		}
	}
	st, _ := os.Stat(path)
	if st.Mode().Perm() != 0600 {
		t.Fatal("fixture permissions")
	}
	if _, err := loadFixture(path, true); err == nil {
		t.Fatal("accepted draft")
	}
	if err := exportFixture(capture.dir, path, nil, nil, nil); err == nil {
		t.Fatal("overwrote fixture")
	}
	if err := exportFixture(capture.dir, filepath.Join(t.TempDir(), "missing.json"), []string{"missing"}, nil, nil); err == nil {
		t.Fatal("accepted missing exchange")
	}
	draft, err := loadFixture(path, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(draft.Entries) != 2 || len(draft.Entries[0].Request.IgnoreQuery) != 1 {
		t.Fatalf("draft: %+v", draft)
	}
	draft.Reviewed = true
	path = saveReplayFixture(t, draft)
	if err := fixtureCommand([]string{"validate", path}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	replay := networkFixtureStart(t, "--replay", path)
	c := networkClient(t, replay, true)
	c.Transport.(*http.Transport).DisableCompression = true
	connections := accepts.Load()
	for _, want := range payloads {
		code, b, h := replayRequest(t, c, "POST", origin.URL+"/data?access_token=different&q=1", "tiny request", "vanilla")
		if code != 200 || !bytes.Equal(b, want) || len(h.Values("X-Duplicate")) != 2 || h.Get("Set-Cookie") != "" {
			t.Fatalf("replay %d %q %v", code, b, h)
		}
	}
	result := replay.stop(t)
	if err := assertReplayPassed(result); err != nil {
		t.Fatalf("%v: %+v", err, result.Replay)
	}
	if result.Replay.Matched != 2 || result.LocalResponses != 2 {
		t.Fatalf("result: %+v", result)
	}
	if accepts.Load() != connections || requests.Load() != 2 {
		t.Fatal("replay contacted upstream")
	}
	if err := networkCommand([]string{"inspect", "--assert-replay", replay.dir}, io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	assertProofUnchanged(t, capture.dir, before)
	// An internally rehashed log must still obey replay semantics.
	events, _ := os.ReadFile(filepath.Join(replay.dir, "events.jsonl"))
	var lines [][]byte
	for _, line := range bytes.Split(bytes.TrimSpace(events), []byte("\n")) {
		var e networkEvent
		if err := json.Unmarshal(line, &e); err != nil {
			t.Fatal(err)
		}
		if e.Kind == "replay-decision" {
			e.Replay.Position++
		}
		encoded, _ := json.Marshal(e)
		lines = append(lines, encoded)
	}
	_ = os.WriteFile(filepath.Join(replay.dir, "events.jsonl"), append(bytes.Join(lines, []byte("\n")), '\n'), 0600)
	var final networkFinal
	_ = readJSON(filepath.Join(replay.dir, "final.json"), &final)
	final.Hashes["events.jsonl"], _, _ = digest(filepath.Join(replay.dir, "events.jsonl"))
	_ = atomicJSON(filepath.Join(replay.dir, "final.json"), final)
	if _, err := inspectNetwork(replay.dir, false); err == nil || !strings.Contains(err.Error(), "cursor") {
		t.Fatalf("accepted contradictory decision: %v", err)
	}
}

func TestNetworkReplayMismatchExhaustionAndTLS(t *testing.T) {
	var accepts atomic.Int32
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("replay reached upstream") }))
	origin.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		if s == http.StateNew {
			accepts.Add(1)
		}
	}
	origin.StartTLS()
	defer origin.Close()
	f := smallReplayFixture(origin.URL + "/expected?q=1")
	f.Entries[0].Request.Method = "POST"
	f.Entries[0].Request.BodySHA256 = bodyHash([]byte("right"))
	f.Entries[0].Request.Headers = [][2]string{{"X-Flavor", "vanilla"}}
	replay := networkFixtureStart(t, "--replay", saveReplayFixture(t, f))
	client := networkClient(t, replay, true)
	cases := []struct{ method, target, body, flavor string }{
		{"GET", f.Entries[0].Request.URL, "right", "vanilla"},
		{"POST", origin.URL + "/expected?q=2", "right", "vanilla"},
		{"POST", f.Entries[0].Request.URL, "wrong", "vanilla"},
		{"POST", f.Entries[0].Request.URL, "right", "chocolate"},
	}
	for _, x := range cases {
		code, _, h := replayRequest(t, client, x.method, x.target, x.body, x.flavor)
		if code != 409 || h.Get("X-Follow-Replay") != "mismatch" {
			t.Fatalf("mismatch %d %v", code, h)
		}
	}
	code, b, _ := replayRequest(t, client, "POST", f.Entries[0].Request.URL, "right", "vanilla")
	if code != 200 || string(b) != "first" {
		t.Fatalf("cursor advanced after mismatch: %d %q", code, b)
	}
	code, _, h := replayRequest(t, client, "POST", f.Entries[0].Request.URL, "right", "vanilla")
	if code != 409 || h.Get("X-Follow-Replay") != "exhausted" {
		t.Fatalf("exhaustion %d %v", code, h)
	}
	i := replay.stop(t)
	if i.State != "stopped" || i.Replay.Matched != 1 || i.Replay.Mismatches != 5 || len(i.Replay.Unused) != 0 || assertReplayPassed(i) == nil {
		t.Fatalf("result: %+v", i)
	}
	if err := networkCommand([]string{"inspect", "--assert-replay", replay.dir}, io.Discard, io.Discard); err == nil {
		t.Fatal("assertion passed")
	}
	if accepts.Load() != 0 {
		t.Fatalf("upstream TCP connections: %d", accepts.Load())
	}
}

func TestNetworkReplayManagedStopFreezesVerdict(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, _, root := fixture(t, "1048576", "sleep", "60")
	f := smallReplayFixture("http://127.0.0.1:1/unused")
	f.Entries[0].Response.Headers = nil
	path := saveReplayFixture(t, f)
	_, proxy := managedFixture(t, root, s, "replay", "--replay", path)
	requireCLI(t, root, "network", "stop", "--session", s.ID, "replay")
	i, err := inspectNetwork(proxy.dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if i.Replay.Verdict != "failed" || len(i.Replay.Unused) != 1 {
		t.Fatalf("unused: %+v", i.Replay)
	}
	proof := proofHashes(t, proxy.dir)
	if body := getBody(t, networkClient(t, proxy, false), f.Entries[0].Request.URL); body != "first" {
		t.Fatal(body)
	}
	assertProofUnchanged(t, proxy.dir, proof)
	i, err = inspectNetwork(proxy.dir, false)
	if err != nil || i.Replay.Matched != 0 || len(i.Replay.Unused) != 1 {
		t.Fatalf("poststop %+v %v", i.Replay, err)
	}
	requireCLI(t, root, "network", "terminate", "--session", s.ID, "replay")
}

func TestNetworkFixtureValidation(t *testing.T) {
	edits := map[string]func(*replayFixture){
		"draft":      func(f *replayFixture) { f.Reviewed = false },
		"fallback":   func(f *replayFixture) { f.Unmatched = "observe" },
		"duplicate":  func(f *replayFixture) { f.Entries = append(f.Entries, f.Entries[0]) },
		"head":       func(f *replayFixture) { f.Entries[0].Request.Method = "HEAD" },
		"hash":       func(f *replayFixture) { f.Entries[0].Request.BodySHA256 = "anything" },
		"injection":  func(f *replayFixture) { f.Entries[0].Response.Headers = [][2]string{{"X-Header", "ok\r\nbad"}} },
		"credential": func(f *replayFixture) { f.Entries[0].Response.Headers = [][2]string{{"Set-Cookie", "secret"}} },
		"large":      func(f *replayFixture) { f.Entries[0].Response.Body = make([]byte, 65537) },
		"bodyless":   func(f *replayFixture) { f.Entries[0].Response.Status = 204 },
		"query":      func(f *replayFixture) { f.Entries[0].Request.IgnoreQuery = []string{"q"} },
	}
	for name, edit := range edits {
		t.Run(name, func(t *testing.T) {
			f := smallReplayFixture("http://example.test/?q=1")
			edit(&f)
			if err := validateFixture(f, true); err == nil {
				t.Fatal("accepted invalid fixture")
			}
		})
	}
	path := saveReplayFixture(t, smallReplayFixture("http://example.test/"))
	if err := networkCommand([]string{"record", "--out", filepath.Join(t.TempDir(), "out"), "--rules", path, "--replay", path}, io.Discard, io.Discard); err == nil {
		t.Fatal("accepted combined policies")
	}
}

func TestNetworkFixtureExportRejectsTruncationAndTrailers(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Trailer", "X-End")
		_, _ = w.Write([]byte("tiny"))
		w.Header().Set("X-End", "finished")
	}))
	defer origin.Close()
	for _, limit := range []string{"2", "64"} {
		t.Run(limit, func(t *testing.T) {
			f := networkFixtureStart(t, "--body-bytes", limit)
			networkGet(t, networkClient(t, f, false), origin.URL)
			f.stop(t)
			if err := exportFixture(f.dir, filepath.Join(t.TempDir(), "out.json"), nil, nil, nil); err == nil {
				t.Fatal("exported incomplete/trailer exchange")
			}
		})
	}
}
