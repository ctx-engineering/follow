package follow

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type debugTestResult struct {
	Marks        []debugMark    `json:"marks"`
	HasMore      bool           `json:"has_more"`
	NextBefore   string         `json:"next_before"`
	SessionID    string         `json:"session_id"`
	Window       debugWindow    `json:"window"`
	Lines        []debugLogLine `json:"lines"`
	Observations []debugHTTPRow `json:"observations"`
	Snapshot     struct {
		Gaps int `json:"gaps"`
	} `json:"snapshot"`
}

func debugFixture(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	id := "0123456789abcdef01234567"
	dir := filepath.Join(root, "sessions", id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	s := Session{Schema: 8, ID: id, Runtime: "/tmp/follow-debug-fixture", Pane: "%0", MaxBytes: 8 << 20, MultiShell: true, MarkKey: "m", RepositoryProtocol: repositoryProtocol, InitialRepository: &RepositoryObservation{State: "not-repository", Started: now(), Finished: now()}}
	mustDebugJSON(t, filepath.Join(dir, "session.json"), s)
	mustDebugJSON(t, filepath.Join(dir, "shells.json"), Members{Schema: 1, SessionID: id, Shells: []ShellRef{{ID: id, Name: "main"}}})
	ref := networkRef{ID: "abcdef0123456789abcdef01", Name: "egress"}
	mustDebugJSON(t, filepath.Join(dir, "networks.json"), networkMembers{Schema: 1, SessionID: id, Sources: []networkRef{ref}})
	nd := networkSourceDir(dir, ref)
	if err := os.MkdirAll(nd, 0700); err != nil {
		t.Fatal(err)
	}
	mustDebugJSON(t, filepath.Join(nd, "config.json"), networkConfig{Schema: 1, ID: ref.ID, Name: ref.Name, SessionID: id, Runtime: filepath.Join(s.Runtime, "net-"+ref.ID), Direction: "outbound", Capture: "transparent", Ports: []int{80, 443}, MaxBytes: 64 << 20})
	for _, p := range []string{filepath.Join(dir, "output.bin"), filepath.Join(nd, "events.jsonl")} {
		if err := os.WriteFile(p, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("FOLLOW_DATA_DIR", root)
	t.Setenv("FOLLOW_SESSION", id)
	return dir, nd
}
func mustDebugJSON(t *testing.T, path string, v any) {
	t.Helper()
	if err := atomicJSON(path, v); err != nil {
		t.Fatal(err)
	}
}
func debugAppend(t *testing.T, path string, b []byte) {
	t.Helper()
	f, e := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	if _, e = f.Write(b); e != nil {
		t.Fatal(e)
	}
}
func debugEvents(t *testing.T, nd string, events ...networkEvent) {
	t.Helper()
	for _, e := range events {
		e.Schema = 1
		if e.Time == 0 {
			e.Time = float64(e.Seq)
		}
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		debugAppend(t, filepath.Join(nd, "events.jsonl"), append(b, '\n'))
	}
}
func callDebug(t *testing.T, args ...string) ([]byte, debugTestResult) {
	t.Helper()
	var out, stderr bytes.Buffer
	if code := Run(append([]string{"debug"}, args...), os.Stdin, &out, &stderr); code != 0 {
		t.Fatalf("debug %v: %d %s", args, code, stderr.String())
	}
	var r debugTestResult
	if err := json.Unmarshal(out.Bytes(), &r); err != nil {
		t.Fatal(err)
	}
	return out.Bytes(), r
}
func failDebug(t *testing.T, args ...string) {
	t.Helper()
	var out, stderr bytes.Buffer
	if Run(append([]string{"debug"}, args...), os.Stdin, &out, &stderr) == 0 {
		t.Fatalf("unexpected success: %v", args)
	}
	if out.Len() != 0 {
		t.Fatal("partial success response on error")
	}
}

func TestDebugLogTailIncrementalAndSearch(t *testing.T) {
	dir, _ := debugFixture(t)
	path := filepath.Join(dir, "output.bin")
	debugAppend(t, path, []byte("one\ntwo\nerror event=123\nfour\nfive\n"))
	_, tail := callDebug(t, "logs", "--limit", "2")
	if len(tail.Lines) != 2 || tail.Lines[0].Text != "four\n" || !tail.Window.EarlierOmitted {
		t.Fatalf("bad tail %+v", tail)
	}
	_, r := callDebug(t, "logs", "--cursor", "start", "--limit", "2")
	if !r.Window.More || len(r.Lines) != 2 {
		t.Fatal("missing pagination")
	}
	_, r = callDebug(t, "logs", "--cursor", r.Window.NextCursor, "--limit", "2")
	if r.Lines[0].Text != "error event=123\n" {
		t.Fatal("lost next line")
	}
	_, search := callDebug(t, "logs", "--cursor", "start", "--search", "event=123", "--context", "1")
	if len(search.Lines) != 3 || !search.Lines[1].Match {
		t.Fatalf("bad context %+v", search)
	}
	_, empty := callDebug(t, "logs", "--cursor", tail.Window.NextCursor)
	if len(empty.Lines) != 0 {
		t.Fatal("duplicate output")
	}
	debugAppend(t, path, []byte("new\n"))
	_, added := callDebug(t, "logs", "--cursor", empty.Window.NextCursor)
	if len(added.Lines) != 1 || added.Lines[0].Text != "new\n" {
		t.Fatal("missing appended output")
	}
	_, offset := callDebug(t, "logs", "--offset", "4", "--max-bytes", "3")
	if len(offset.Lines) != 1 || offset.Lines[0].Text != "two" || !offset.Window.More {
		t.Fatal("byte references wrong")
	}
}

func TestDebugCursorsRejectChangedOrWrongEvidence(t *testing.T) {
	dir, nd := debugFixture(t)
	path := filepath.Join(dir, "output.bin")
	debugAppend(t, path, []byte("original\n"))
	_, r := callDebug(t, "logs")
	failDebug(t, "network", "--cursor", r.Window.NextCursor)
	// Same-size edits around the cursor and inode replacements are both detected.
	if err := os.WriteFile(path, []byte("modified\n"), 0600); err != nil {
		t.Fatal(err)
	}
	failDebug(t, "logs", "--cursor", r.Window.NextCursor)
	_, r = callDebug(t, "logs")
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("modified\n"), 0600); err != nil {
		t.Fatal(err)
	}
	failDebug(t, "logs", "--cursor", r.Window.NextCursor)
	_, r = callDebug(t, "logs")
	if err := os.Truncate(path, 1); err != nil {
		t.Fatal(err)
	}
	failDebug(t, "logs", "--cursor", r.Window.NextCursor)
	for _, args := range [][]string{{"logs", "--limit", "0"}, {"logs", "--cursor", "bad"}, {"logs", "--offset", "500"}, {"logs", "--max-bytes", "999999999"}, {"exchange", "--id", "x", "--body-bytes", "20000"}} {
		failDebug(t, args...)
	}
	if err := os.Remove(filepath.Join(nd, "events.jsonl")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, filepath.Join(nd, "events.jsonl")); err != nil {
		t.Fatal(err)
	}
	failDebug(t, "network")
}

func TestDebugNetworkLateResponsesPartialTailAndFilters(t *testing.T) {
	_, nd := debugFixture(t)
	debugEvents(t, nd, networkEvent{Seq: 1, Kind: "capture-started"}, networkEvent{Seq: 2, Kind: "request", ID: "a", Method: "POST", URL: "https://example.test/one?access_token=hidden", Route: "observe"})
	raw, r := callDebug(t, "network", "--host", "example.test")
	if len(r.Observations) != 1 || bytes.Contains(raw, []byte("hidden")) {
		t.Fatalf("request view %s", raw)
	}
	cursor := r.Window.NextCursor
	line := []byte(`{"schema":1,"seq":3,"time":4,"kind":"response","id":"a","status":503}`)
	debugAppend(t, filepath.Join(nd, "events.jsonl"), line[:20])
	_, r = callDebug(t, "network", "--cursor", cursor, "--host", "example.test", "--errors")
	if len(r.Observations) != 0 || !r.Window.PartialTail || r.Window.NextCursor != cursor {
		t.Fatal("partial tail advanced cursor")
	}
	// An end bookmark must not consume the incomplete event either.
	_, bookmark := callDebug(t, "network", "--cursor", "end")
	if bookmark.Window.NextCursor != cursor {
		t.Fatal("end bookmark skipped partial event")
	}
	debugAppend(t, filepath.Join(nd, "events.jsonl"), append(line[20:], '\n'))
	_, r = callDebug(t, "network", "--cursor", cursor, "--host", "example.test", "--method", "POST", "--status", "503")
	if len(r.Observations) != 1 || r.Observations[0].Kind != "response" || r.Observations[0].Method != "POST" || *r.Observations[0].ElapsedMS != 2000 {
		t.Fatalf("late response lost %+v", r)
	}
	debugEvents(t, nd, networkEvent{Seq: 4, Kind: "gap", Error: "token=hidden"})
	_, r = callDebug(t, "network", "--cursor", r.Window.NextCursor, "--host", "unrelated.test")
	if len(r.Observations) != 1 || r.Observations[0].Kind != "gap" || r.Snapshot.Gaps != 1 {
		t.Fatal("filtered out capture gap")
	}
	_, page := callDebug(t, "network", "--limit", "1")
	seen := []int64{}
	for {
		for _, x := range page.Observations {
			seen = append(seen, x.Seq)
		}
		if !page.Window.More {
			break
		}
		_, page = callDebug(t, "network", "--cursor", page.Window.NextCursor, "--limit", "1")
	}
	if !reflect.DeepEqual(seen, []int64{2, 3, 4}) {
		t.Fatalf("pagination lost observations %v", seen)
	}
}

func TestDebugExchangeRedactionPreviewAndReadOnly(t *testing.T) {
	dir, nd := debugFixture(t)
	headers := [][2]string{{"Authorization", "credential-a"}, {"Cookie", "credential-b"}, {"Location", "https://user:credential-c@example.test/x?token=credential-d"}, {"X-Request-ID", "request-123"}}
	debugEvents(t, nd, networkEvent{Seq: 1, Kind: "capture-started"}, networkEvent{Seq: 2, Kind: "request", ID: "a", Method: "GET", URL: "https://user:credential-e@example.test/x?api_key=credential-f", Headers: headers}, networkEvent{Seq: 3, Kind: "request-body", ID: "a", Message: &networkMessage{Body: []byte("payload"), BodyBytes: 7, BodyAvailable: true, Headers: headers}}, networkEvent{Seq: 4, Kind: "response", ID: "a", Status: 200, Message: &networkMessage{Body: []byte{0, 1, 2, 3, 4}, BodyBytes: 5, BodyAvailable: true, Headers: headers}})
	before := debugTree(t, dir)
	raw, _ := callDebug(t, "exchange", "--id", "a")
	if bytes.Contains(raw, []byte("credential-")) || bytes.Contains(raw, []byte("body_base64")) || !bytes.Contains(raw, []byte("request-123")) {
		t.Fatalf("bad redaction %s", raw)
	}
	raw, _ = callDebug(t, "exchange", "--id", "a", "--body-bytes", "3")
	if !bytes.Contains(raw, []byte(`"body_base64": "AAEC"`)) || !bytes.Contains(raw, []byte(`"preview_truncated": true`)) {
		t.Fatalf("bad preview %s", raw)
	}
	callDebug(t, "context")
	callDebug(t, "logs")
	callDebug(t, "network")
	if !reflect.DeepEqual(before, debugTree(t, dir)) {
		t.Fatal("debug commands mutated evidence")
	}
	failDebug(t, "exchange", "--id", "missing")
}
func debugTree(t *testing.T, root string) map[string]string {
	t.Helper()
	m := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if !d.IsDir() {
			b, e := os.ReadFile(path)
			if e != nil {
				return e
			}
			m[path] = logSHA(b)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestDebugLogBoundsFinalStateAndBinary(t *testing.T) {
	dir, _ := debugFixture(t)
	path := filepath.Join(dir, "output.bin")
	debugAppend(t, path, append([]byte(strings.Repeat("a", 10000)), 0, 255, '\n'))
	_, r := callDebug(t, "logs", "--cursor", "start", "--max-bytes", "5000", "--limit", "1")
	if len(r.Lines) != 1 || r.Lines[0].End != 4096 || r.Window.End != 4096 || !r.Window.More {
		t.Fatalf("long line cursor %+v", r)
	}
	mustDebugJSON(t, filepath.Join(dir, "final.json"), Final{State: "exited"})
	callDebug(t, "logs", "--cursor", r.Window.NextCursor)
	debugAppend(t, path, []byte("x"))
	// Frozen metadata is reported, never promoted to verified integrity.
	raw, _ := callDebug(t, "logs")
	if !bytes.Contains(raw, []byte(`"integrity": "unchecked"`)) || !bytes.Contains(raw, []byte(`"state": "exited"`)) {
		t.Fatal("false integrity claim")
	}
}

func TestDebugNetworkInvalidAndFinalPartialEvidence(t *testing.T) {
	_, nd := debugFixture(t)
	debugEvents(t, nd, networkEvent{Seq: 1, Kind: "capture-started"})
	debugAppend(t, filepath.Join(nd, "events.jsonl"), []byte("{"))
	mustDebugJSON(t, filepath.Join(nd, "final.json"), networkFinal{State: "stopped"})
	failDebug(t, "network")
	if err := os.Remove(filepath.Join(nd, "final.json")); err != nil {
		t.Fatal(err)
	}
	debugAppend(t, filepath.Join(nd, "events.jsonl"), []byte("}\n"))
	failDebug(t, "network")
}

func TestDebugLiveSessionAndHTTP(t *testing.T) {
	s, dir, root := fixture(t, "1048576", "bash", "-c", "printf 'debug-live-marker\\n'; sleep 60")
	eventually(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
		return bytes.Contains(b, []byte("debug-live-marker"))
	})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Request-ID", "debug-live")
		io.WriteString(w, "small-reply")
	}))
	defer origin.Close()
	_, capture := managedFixture(t, root, s, "egress")
	client := networkClient(t, capture, true)
	if getBody(t, client, origin.URL+"/callback") != "small-reply" {
		t.Fatal("local response")
	}
	t.Setenv("FOLLOW_DATA_DIR", root)
	t.Setenv("FOLLOW_SESSION", s.ID)
	raw, _ := callDebug(t, "logs")
	if !bytes.Contains(raw, []byte("debug-live-marker")) {
		t.Fatal("live output not visible")
	}
	var rows debugTestResult
	eventually(t, func() bool { _, rows = callDebug(t, "network"); return len(rows.Observations) == 2 })
	if rows.Observations[1].Status != 200 || rows.Observations[1].Method != "GET" {
		t.Fatal("live exchange metadata")
	}
	raw, _ = callDebug(t, "exchange", "--id", rows.Observations[0].ID, "--body-bytes", "32")
	if !bytes.Contains(raw, []byte("c21hbGwtcmVwbHk=")) {
		t.Fatal("live body not visible")
	}
	requireCLI(t, root, "mark", "--session", s.ID, "--kind", "expectation", "--output-start", "0", "--output-end", "17", "local callback should succeed")
	_, marked := callDebug(t, "marks")
	if len(marked.Marks) != 1 || marked.Marks[0].Kind != "expectation" || marked.Marks[0].SelectedOutput != "debug-live-marker" {
		t.Fatal("live mark not resolved")
	}
	requireCLI(t, root, "stop", s.ID)
	before := proofHashes(t, capture.dir)
	callDebug(t, "context")
	callDebug(t, "marks")
	callDebug(t, "logs")
	callDebug(t, "network")
	assertProofUnchanged(t, capture.dir, before)
}

func TestDebugNamedSourcesAndExplicitSession(t *testing.T) {
	dir, nd := debugFixture(t)
	var s Session
	if err := readJSON(filepath.Join(dir, "session.json"), &s); err != nil {
		t.Fatal(err)
	}
	child := s
	child.ID = "111111111111111111111111"
	child.ParentID = s.ID
	child.ShellName = "worker"
	child.MultiShell = false
	childDir := filepath.Join(dir, "shells", child.ID)
	if err := os.MkdirAll(childDir, 0700); err != nil {
		t.Fatal(err)
	}
	mustDebugJSON(t, filepath.Join(childDir, "session.json"), child)
	if err := os.WriteFile(filepath.Join(childDir, "output.bin"), []byte("worker-only\n"), 0600); err != nil {
		t.Fatal(err)
	}
	mustDebugJSON(t, filepath.Join(dir, "shells.json"), Members{Schema: 1, SessionID: s.ID, Shells: []ShellRef{{ID: s.ID, Name: "main"}, {ID: child.ID, Name: "worker"}}})
	_, worker := callDebug(t, "logs", "--shell", "worker")
	if len(worker.Lines) != 1 || worker.Lines[0].Text != "worker-only\n" {
		t.Fatal("wrong shell")
	}
	failDebug(t, "logs", "--shell", "main", "--cursor", worker.Window.NextCursor)
	var c networkConfig
	if err := readJSON(filepath.Join(nd, "config.json"), &c); err != nil {
		t.Fatal(err)
	}
	other := networkRef{ID: "222222222222222222222222", Name: "other"}
	otherDir := networkSourceDir(dir, other)
	if err := os.MkdirAll(otherDir, 0700); err != nil {
		t.Fatal(err)
	}
	c.ID, c.Name, c.Runtime = other.ID, other.Name, filepath.Join(s.Runtime, "net-"+other.ID)
	mustDebugJSON(t, filepath.Join(otherDir, "config.json"), c)
	if err := os.WriteFile(filepath.Join(otherDir, "events.jsonl"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	mustDebugJSON(t, filepath.Join(dir, "networks.json"), networkMembers{Schema: 1, SessionID: s.ID, Sources: []networkRef{{ID: filepath.Base(nd), Name: "egress"}, other}})
	failDebug(t, "network")
	_, first := callDebug(t, "network", "--source", "egress")
	failDebug(t, "network", "--source", "other", "--cursor", first.Window.NextCursor)
	root := filepath.Dir(filepath.Dir(dir))
	mustDebugJSON(t, filepath.Join(root, "aliases.json"), map[string]string{"debug-example": s.ID})
	t.Setenv("FOLLOW_SESSION", "")
	failDebug(t, "context")
	raw, _ := callDebug(t, "context", "--session", "debug-example")
	if !bytes.Contains(raw, []byte("worker")) || !bytes.Contains(raw, []byte("other")) {
		t.Fatal("missing discovery")
	}
}

func debugMarkEvents(t *testing.T, dir string, events ...Event) {
	t.Helper()
	for _, e := range events {
		e.Schema = 1
		if e.Time.IsZero() {
			e.Time = now()
		}
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		debugAppend(t, filepath.Join(dir, "events.jsonl"), append(b, '\n'))
	}
}
func TestDebugMarksAllShellsFiltersAndPaging(t *testing.T) {
	dir, _ := debugFixture(t)
	var s Session
	if err := readJSON(filepath.Join(dir, "session.json"), &s); err != nil {
		t.Fatal(err)
	}
	child := s
	child.ID = "111111111111111111111111"
	child.ParentID = s.ID
	child.ShellName = "worker"
	child.MultiShell = false
	cd := filepath.Join(dir, "shells", child.ID)
	if err := os.MkdirAll(cd, 0700); err != nil {
		t.Fatal(err)
	}
	mustDebugJSON(t, filepath.Join(cd, "session.json"), child)
	mustDebugJSON(t, filepath.Join(dir, "shells.json"), Members{Schema: 1, SessionID: s.ID, Shells: []ShellRef{{ID: s.ID, Name: "main"}, {ID: child.ID, Name: "worker"}}})
	for _, d := range []string{dir, cd} {
		if err := os.WriteFile(filepath.Join(d, "events.jsonl"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "output.bin"), []byte("expected output\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	first := Mark{ID: "aaaaaaaaaaaaaaaaaaaaaaaa", SessionID: s.ID, ShellID: s.ID, Kind: "note", Text: "read this first", Actor: "uid:0", Source: "cli"}
	second := first
	second.ID = "bbbbbbbbbbbbbbbbbbbbbbbb"
	second.ShellID = child.ID
	second.Kind = "expectation"
	second.Text = "expect worker success"
	second.Selection = &OutputRange{Start: 0, End: 15}
	debugMarkEvents(t, dir, Event{Seq: 1, Kind: "mark", Offset: 16, Mark: &first})
	debugMarkEvents(t, cd, Event{Seq: 1, Kind: "mark", Offset: 16, Mark: &second})
	before := debugTree(t, dir)
	_, page := callDebug(t, "marks", "--limit", "1", "--preview-bytes", "3")
	if len(page.Marks) != 1 || page.Marks[0].ID != second.ID || page.Marks[0].Shell != "worker" || page.Marks[0].SelectedOutput != "exp" || !page.Marks[0].SelectionTruncated || !page.HasMore {
		t.Fatalf("wrong mark page %+v", page)
	}
	_, older := callDebug(t, "marks", "--before", page.NextBefore)
	if len(older.Marks) != 1 || older.Marks[0].ID != first.ID || older.HasMore {
		t.Fatal("older mark pagination")
	}
	_, filtered := callDebug(t, "marks", "--shell", "worker", "--kind", "expectation")
	if len(filtered.Marks) != 1 || filtered.Marks[0].SelectedOutput != "expected output" {
		t.Fatal("mark filter or selection resolution")
	}
	_, single := callDebug(t, "marks", "--id", first.ID)
	if len(single.Marks) != 1 || single.Marks[0].Text != first.Text {
		t.Fatal("mark ID lookup")
	}
	if !reflect.DeepEqual(before, debugTree(t, dir)) {
		t.Fatal("marks read mutated evidence")
	}
	third := first
	third.ID = "cccccccccccccccccccccccc"
	third.Kind = "action"
	debugMarkEvents(t, dir, Event{Seq: 2, Kind: "mark", Offset: 16, Mark: &third})
	_, older = callDebug(t, "marks", "--before", page.NextBefore)
	if len(older.Marks) != 1 || older.Marks[0].ID != first.ID {
		t.Fatal("new marks shifted older page")
	}
	for _, args := range [][]string{{"marks", "--shell", "missing"}, {"marks", "--kind", "invalid"}, {"marks", "--preview-bytes", "9999"}, {"marks", "--limit", "101"}, {"marks", "--before", third.ID, "--kind", "note"}, {"marks", "--id", "bad"}} {
		failDebug(t, args...)
	}
}
func TestDebugMarksPartialAndInvalidEvidence(t *testing.T) {
	dir, _ := debugFixture(t)
	path := filepath.Join(dir, "events.jsonl")
	m := Mark{ID: "aaaaaaaaaaaaaaaaaaaaaaaa", SessionID: filepath.Base(dir), ShellID: filepath.Base(dir), Kind: "note", Text: "partial mark", Actor: "uid:0", Source: "cli"}
	b, _ := json.Marshal(Event{Schema: 1, Seq: 1, Time: now(), Kind: "mark", Mark: &m})
	if err := os.WriteFile(path, b[:20], 0600); err != nil {
		t.Fatal(err)
	}
	raw, r := callDebug(t, "marks")
	if len(r.Marks) != 0 || !bytes.Contains(raw, []byte(`"partial_tail": true`)) {
		t.Fatal("partial mark falsely complete")
	}
	debugAppend(t, path, append(b[20:], '\n'))
	_, r = callDebug(t, "marks")
	if len(r.Marks) != 1 {
		t.Fatal("completed mark lost")
	}
	debugAppend(t, path, []byte("{"))
	mustDebugJSON(t, filepath.Join(dir, "final.json"), Final{State: "stopped"})
	failDebug(t, "marks")
	if err := os.Remove(filepath.Join(dir, "final.json")); err != nil {
		t.Fatal(err)
	}
	m.ShellID = "bbbbbbbbbbbbbbbbbbbbbbbb"
	b, _ = json.Marshal(Event{Schema: 1, Seq: 1, Time: now(), Kind: "mark", Mark: &m})
	if err := os.WriteFile(path, append(b, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	failDebug(t, "marks")
	m.ShellID = m.SessionID
	m.Selection = &OutputRange{Start: 0, End: 10}
	b, _ = json.Marshal(Event{Schema: 1, Seq: 1, Time: now(), Kind: "mark", Offset: 10, Mark: &m})
	if err := os.WriteFile(path, append(b, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	failDebug(t, "marks") // output.bin is empty even though metadata claims a range.
}
func TestDebugMarksResponseBudget(t *testing.T) {
	dir, _ := debugFixture(t)
	path := filepath.Join(dir, "events.jsonl")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		id, err := newID()
		if err != nil {
			t.Fatal(err)
		}
		m := Mark{ID: id, SessionID: filepath.Base(dir), ShellID: filepath.Base(dir), Kind: "note", Text: strings.Repeat("<", 4096), Actor: "uid:0", Source: "cli"}
		debugMarkEvents(t, dir, Event{Seq: int64(i + 1), Kind: "mark", Mark: &m})
	}
	_, page := callDebug(t, "marks", "--limit", "100")
	if len(page.Marks) != 2 || !page.HasMore || page.NextBefore == "" {
		t.Fatal("encoded row budget not applied")
	}
	count := len(page.Marks)
	for page.HasMore {
		_, page = callDebug(t, "marks", "--before", page.NextBefore)
		count += len(page.Marks)
	}
	if count != 5 {
		t.Fatal("byte-limited pagination lost marks")
	}
}
