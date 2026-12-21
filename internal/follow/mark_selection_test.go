package follow

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestSelectedMarksStoreReferencesAndResolveOffline(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "bash", "-c", `printf 'same\nsame λ\n'; sleep 60`)
	eventually(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
		return bytes.Contains(b, []byte("λ"))
	})
	child := addFixtureShell(t, root, s.ID, "worker", t.TempDir(), "bash", "-c", `printf 'child\n'; sleep 60`)
	childDir := filepath.Join(dir, "shells", child.ID)
	eventually(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(childDir, "output.bin"))
		return bytes.Contains(b, []byte("child"))
	})
	output, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
	start := bytes.LastIndex(output, []byte("same"))
	end := len(output)
	data, err := cli(root, "mark", "--session", s.ID, "--kind", "expectation", "--output-start", strconv.Itoa(start), "--output-end", strconv.Itoa(end), "--json")
	if err != nil {
		t.Fatalf("selected mark: %s %v", data, err)
	}
	var receipt MarkObservation
	if err := json.Unmarshal(data, &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt.Text != "" || receipt.Selection == nil || receipt.Selection.Start != int64(start) || receipt.Selection.End != int64(end) {
		t.Fatalf("receipt %+v", receipt)
	}
	if _, err := cli(root, "mark", "--session", s.ID, "--shell", "worker", "--kind", "action", "--output-start", "0", "--output-end", "5", "child comment"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--output-start", "0"}, {"--output-end", "1"}, {"--output-start", "-1", "--output-end", "3"}, {"--output-start", "2", "--output-end", "2"}, {"--output-start", "3", "--output-end", "2"}, {"--output-start", "0", "--output-end", strconv.Itoa(end + 100)}} {
		if data, err := cli(root, append([]string{"mark", "--session", s.ID}, args...)...); err == nil {
			t.Fatalf("bad range accepted %s", data)
		}
	}
	if _, err := cli(root, "stop", s.ID); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	for _, line := range bytes.Split(raw, []byte("\n")) {
		var event Event
		if json.Unmarshal(line, &event) == nil && event.Kind == "mark" {
			if bytes.Contains(line, []byte("same")) || bytes.Contains(line, []byte("selected_output")) {
				t.Fatal("selection text duplicated in event")
			}
		}
	}
	if data, err := cli(root, "mark", "--session", s.ID, "--output-start", "0", "--output-end", "1"); err == nil {
		t.Fatalf("late selection saved %s", data)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if !bytes.Equal(raw, after) {
		t.Fatal("late selection changed evidence")
	}
	if _, err := cli(root, "terminate", s.ID); err != nil {
		t.Fatal(err)
	}
	data, err = cli(root, "inspect", "--marks", "--json", s.ID)
	if err != nil {
		t.Fatalf("offline %s %v", data, err)
	}
	var inspection Inspection
	if err := json.Unmarshal(data, &inspection); err != nil {
		t.Fatal(err)
	}
	main := inspection.Shells[0].Marks[0]
	worker := inspection.Shells[1].Marks[0]
	if inspection.Completeness != "verified" || main.SelectedOutput != string(output[start:end]) || main.Selection.Start != int64(start) || worker.SelectedOutput != "child" || worker.ShellID != child.ID {
		t.Fatalf("offline range resolution %+v %+v", main, worker)
	}
	// An endpoint beyond the mark's receipt position is invalid even before hash verification.
	lines := bytes.Split(raw, []byte("\n"))
	for index, line := range lines {
		var event Event
		if json.Unmarshal(line, &event) == nil && event.Kind == "mark" {
			event.Mark.Selection.End = event.Offset + 1
			lines[index], _ = json.Marshal(event)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), bytes.Join(lines, []byte("\n")), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readMarks(dir, s); err == nil {
		t.Fatal("invalid retained selection accepted")
	}
}

func TestMarkPopupBracketedPasteCannotInvokeControlsOrSave(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "sleep", "60")
	client := terminalCLI(t, root, "attach", s.ID)
	eventually(t, func() bool { c, e := terminalClients(s); return e == nil && len(c) == 1 })
	_, _ = client.master.WriteString("\x02m")
	eventually(t, func() bool { return popupRunning(s) })
	pasted := "literal\t\x13\nsecond line"
	_, _ = client.master.WriteString("\x1b[200~" + pasted + "\x1b[201~")
	time.Sleep(100 * time.Millisecond)
	if m, _ := readMarks(dir, s); len(m) != 0 {
		t.Fatal("paste saved without Enter")
	}
	_, _ = client.master.WriteString("\r")
	eventually(t, func() bool {
		m, e := readMarks(dir, s)
		return e == nil && len(m) == 1 && m[0].Kind == "note" && m[0].Text == pasted && m[0].Selection == nil
	})
	_, _ = client.master.WriteString("\r")
	eventually(t, func() bool { return !popupRunning(s) })
}

func TestMarkSelectionCapabilityAndPreviewBounds(t *testing.T) {
	dir := t.TempDir()
	out, err := os.Create(filepath.Join(dir, "output.bin"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	events, err := os.Create(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	w := evidenceWriter{output: out, events: events}
	if err := w.event(Event{Kind: "capture-started"}); err != nil {
		t.Fatal(err)
	}
	if err := w.chunk(bytes.Repeat([]byte("x"), 5000)); err != nil {
		t.Fatal(err)
	}
	s := Session{Schema: 5, ID: "0123456789abcdef01234567"}
	m := Mark{ID: "1123456789abcdef01234567", SessionID: s.ID, ShellID: s.ID, Kind: "expectation", Actor: "uid:0", Source: "popup", Selection: &OutputRange{0, 5000}}
	if r := w.recordMark(s, &m); r.Error == "" {
		t.Fatal("old capability accepted selection")
	}
	s.Schema = 6
	r := w.recordMark(s, &m)
	if r.Error != "" || r.Mark == nil {
		t.Fatalf("range refused %+v", r)
	}
	marks := []MarkObservation{*r.Mark}
	if err := resolveMarkSelections(marks, dir); err != nil {
		t.Fatal(err)
	}
	if len(marks[0].SelectedOutput) != 4096 || !marks[0].SelectionTruncated || marks[0].Selection.End != 5000 {
		t.Fatal("preview changed reference")
	}
}
