package follow

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const markTextLimit = 4096

// Keep interactive comments bounded; longer comments use the CLI.
const popupMarkLimit = 1024
const markByteLimit = 1 << 20

// OutputRange addresses bytes in this mark's shell output.bin, [Start, End).
type OutputRange struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

type Mark struct {
	ID        string       `json:"id"`
	SessionID string       `json:"session_id"`
	ShellID   string       `json:"shell_id"`
	Kind      string       `json:"kind"`
	Text      string       `json:"text"`
	Actor     string       `json:"actor"`
	Source    string       `json:"source"`
	Selection *OutputRange `json:"selection,omitempty"`
}

type MarkObservation struct {
	Mark
	Seq                int64     `json:"event_sequence"`
	Time               time.Time `json:"received_at"`
	Offset             int64     `json:"output_offset"`
	SelectedOutput     string    `json:"selected_output,omitempty"`
	SelectionTruncated bool      `json:"selection_truncated,omitempty"`
}

var markKeyPattern = regexp.MustCompile(`^[a-zA-Z0-9]$`)
var markActorPattern = regexp.MustCompile(`^uid:[0-9]+$`)

func validateMark(m *Mark) error {
	if m == nil || !idPattern.MatchString(m.ID) || !idPattern.MatchString(m.SessionID) || !idPattern.MatchString(m.ShellID) || !markActorPattern.MatchString(m.Actor) {
		return errors.New("invalid mark identity")
	}
	if !validMarkKind(m.Kind) {
		return errors.New("mark kind must be note, action, expectation or comment")
	}
	if len(m.Text) > markTextLimit || (strings.TrimSpace(m.Text) == "" && m.Selection == nil) || !utf8.ValidString(m.Text) || strings.ContainsRune(m.Text, 0) {
		return errors.New("mark requires text or an output selection; text must be UTF-8, at most 4096 bytes, without NUL")
	}
	if m.Selection != nil && (m.Selection.Start < 0 || m.Selection.End <= m.Selection.Start) {
		return errors.New("output selection must have 0 <= start < end")
	}
	if m.Source != "cli" && m.Source != "popup" {
		return errors.New("invalid mark source")
	}
	return nil
}

// A comment is a message from the session holder (the user or an agent acting
// for them) to the agent working in the session, optionally bound to output.
var markKinds = []string{"note", "action", "expectation", "comment"}

func validMarkKind(kind string) bool {
	for _, k := range markKinds {
		if k == kind {
			return true
		}
	}
	return false
}

func recordingID(s Session) string {
	if s.ParentID != "" {
		return s.ParentID
	}
	return s.ID
}

func (w *evidenceWriter) recordMark(s Session, m *Mark) controlResponse {
	w.mu.Lock()
	defer w.mu.Unlock()
	if s.Schema < 5 {
		return controlResponse{Error: "marks require a fresh Follow recording"}
	}
	if err := validateMark(m); err != nil {
		return controlResponse{Error: err.Error()}
	}
	if m.SessionID != recordingID(s) || m.ShellID != s.ID {
		return controlResponse{Error: "mark target does not match recorder"}
	}
	if m.Selection != nil && (s.Schema < 6 || m.Selection.End > w.offset) {
		return controlResponse{Error: "output selection requires a fresh recording and must be within recorded output"}
	}
	if w.commands.closed || w.admissionClosed.Load() {
		return controlResponse{Error: "recording is stopping or stopped; mark rejected"}
	}
	if w.markFailure != "" {
		return controlResponse{Error: w.markFailure}
	}
	if w.markIDs[m.ID] {
		return controlResponse{Error: "mark ID already recorded; inspect before retrying"}
	}
	e := Event{Schema: schemaVersion, Seq: w.seq + 1, Time: now(), Kind: "mark", Offset: w.offset, Mark: m}
	data, _ := json.Marshal(e)
	if w.markBytes+len(data) > markByteLimit {
		return controlResponse{Error: "mark retention limit reached; mark rejected"}
	}
	if err := w.event(e); err != nil {
		w.markFailure = "mark write failed"
		return controlResponse{Error: w.markFailure}
	}
	w.markBytes += len(data)
	if w.markIDs == nil {
		w.markIDs = map[string]bool{}
	}
	w.markIDs[m.ID] = true
	if err := w.output.Sync(); err != nil {
		w.markFailure = "mark output sync failed; acceptance is unconfirmed"
		return controlResponse{Error: w.markFailure}
	}
	if err := w.events.Sync(); err != nil {
		w.markFailure = "mark event sync failed; acceptance is unconfirmed"
		return controlResponse{Error: w.markFailure}
	}
	// The streams may have been created since the last directory sync. Persist
	// their directory entries too before promising that the mark is retained.
	dir, err := os.Open(filepath.Dir(w.events.Name()))
	if err == nil {
		err = dir.Sync()
		_ = dir.Close()
	}
	if err != nil {
		w.markFailure = "mark directory sync failed; acceptance is unconfirmed"
		return controlResponse{Error: w.markFailure}
	}
	return controlResponse{State: "recording", Mark: &MarkObservation{Mark: *m, Seq: e.Seq, Time: e.Time, Offset: e.Offset}}
}

func submitSelectedMark(dir string, s Session, kind, text, source string, selection *OutputRange) (MarkObservation, error) {
	if selection != nil && s.Schema < 6 {
		return MarkObservation{}, errors.New("output selections require a fresh Follow recording")
	}
	if s.Schema < 5 {
		return MarkObservation{}, errors.New("marks require a fresh Follow recording")
	}
	id, err := newID()
	if err != nil {
		return MarkObservation{}, err
	}
	m := Mark{ID: id, SessionID: recordingID(s), ShellID: s.ID, Kind: kind, Text: text, Actor: fmt.Sprintf("uid:%d", os.Getuid()), Source: source, Selection: selection}
	if err := validateMark(&m); err != nil {
		return MarkObservation{}, err
	}
	rootDir := dir
	if s.ParentID != "" {
		rootDir = filepath.Dir(filepath.Dir(dir))
	}
	unlock, err := fileLock(filepath.Join(rootDir, ".session.lock"))
	if err != nil {
		return MarkObservation{}, err
	}
	defer unlock()
	if _, err := os.Lstat(filepath.Join(rootDir, "recording-stop.json")); !errors.Is(err, os.ErrNotExist) {
		return MarkObservation{}, errors.New("recording is stopping or stopped; mark rejected")
	}
	conn, err := net.DialTimeout("unix", filepath.Join(captureRuntime(s), "recorder.sock"), time.Second)
	if err != nil {
		return MarkObservation{}, errors.New("recorder unavailable; mark not submitted")
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if err := json.NewEncoder(conn).Encode(controlRequest{Action: "mark", Mark: &m}); err != nil {
		return MarkObservation{}, fmt.Errorf("mark %s acceptance unconfirmed; inspect before retrying", id)
	}
	var response controlResponse
	if err := json.NewDecoder(io.LimitReader(conn, 64<<10)).Decode(&response); err != nil {
		return MarkObservation{}, fmt.Errorf("mark %s acceptance unconfirmed; inspect before retrying", id)
	}
	if response.Error != "" {
		return MarkObservation{}, fmt.Errorf("mark %s: %s", id, response.Error)
	}
	if response.Mark == nil || response.Mark.ID != id {
		return MarkObservation{}, errors.New("invalid mark acknowledgment; inspect before retrying")
	}
	return *response.Mark, nil
}

func markCommand(root string, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("mark", flag.ContinueOnError)
	fs.SetOutput(stderr)
	target := fs.String("session", "", "session ID or alias (defaults to current)")
	shell := fs.String("shell", "", "shell name or ID (defaults to current, otherwise main)")
	kind := fs.String("kind", "note", "note, action, expectation or comment (a message to the agent)")
	asJSON := fs.Bool("json", false, "print the persisted mark receipt")
	start := fs.Int64("output-start", -1, "selected output start byte (inclusive)")
	end := fs.Int64("output-end", -1, "selected output end byte (exclusive)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var selection *OutputRange
	var rangeFlags int
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "output-start" || f.Name == "output-end" {
			rangeFlags++
		}
	})
	if rangeFlags != 0 {
		if rangeFlags != 2 {
			return errors.New("output-start and output-end must be supplied together")
		}
		selection = &OutputRange{Start: *start, End: *end}
	}
	if fs.NArg() > 1 || (fs.NArg() == 0 && selection == nil) {
		return errors.New("usage: follow mark [--session SESSION] [--shell SHELL] [--kind KIND] [--output-start N --output-end N] [--json] [TEXT]")
	}
	dir, err := resolveSession(root, *target, true)
	if err != nil {
		return err
	}
	if *shell == "" && *target == "" {
		*shell = os.Getenv("FOLLOW_SHELL")
	}
	s, childDir, err := findShell(dir, *shell)
	if err != nil {
		return err
	}
	m, err := submitSelectedMark(childDir, s, *kind, fs.Arg(0), "cli", selection)
	if err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(stdout).Encode(m)
	}
	fmt.Fprintf(stdout, "Saved %s mark %s in shell %s (event %d)\n", m.Kind, m.ID, s.ShellName, m.Seq)
	return nil
}

func installMarkPopup(s Session) error {
	_, err := tmux(s, "set-option", "-w", "-t", s.Pane, "@follow_mark_runtime", captureRuntime(s))
	return err
}

func readMarks(dir string, s Session) ([]MarkObservation, error) {
	f, err := os.Open(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 64<<10), 64<<10)
	var marks []MarkObservation
	for scan.Scan() {
		var e Event
		if err := json.Unmarshal(scan.Bytes(), &e); err != nil {
			return marks, err
		}
		if e.Kind != "mark" {
			continue
		}
		if err := validateMark(e.Mark); err != nil {
			return marks, err
		}
		if s.Schema < 5 || (e.Mark.Selection != nil && (s.Schema < 6 || e.Mark.Selection.End > e.Offset)) || e.Mark.SessionID != recordingID(s) || e.Mark.ShellID != s.ID {
			return marks, errors.New("invalid mark owner or session capability")
		}
		marks = append(marks, MarkObservation{Mark: *e.Mark, Seq: e.Seq, Time: e.Time, Offset: e.Offset})
	}
	return marks, scan.Err()
}

func includeMarks(i *Inspection, dir string) error {
	var err error
	i.Marks, err = readMarks(dir, i.Session)
	if err != nil {
		return err
	}
	if err := resolveMarkSelections(i.Marks, dir); err != nil {
		return err
	}
	for index := range i.Shells {
		child := &i.Shells[index]
		child.Marks, err = readMarks(memberDir(dir, ShellRef{ID: child.Session.ID}), child.Session)
		if err != nil {
			return err
		}
		if err := resolveMarkSelections(child.Marks, memberDir(dir, ShellRef{ID: child.Session.ID})); err != nil {
			return err
		}
	}
	return nil
}

func printMarks(out io.Writer, i Inspection) {
	fmt.Fprintf(out, "Marks: %d\n", i.MarkCount)
	if i.Final != nil && i.Final.MarkError != "" {
		fmt.Fprintf(out, "Mark persistence error: %s\n", i.Final.MarkError)
	}
	for _, m := range i.Marks {
		fmt.Fprintf(out, "  %s #%d %s offset=%d actor=%s source=%s text=%q\n", m.ID, m.Seq, m.Kind, m.Offset, m.Actor, m.Source, m.Text)
		if m.Selection != nil {
			fmt.Fprintf(out, "    output bytes [%d, %d): %q", m.Selection.Start, m.Selection.End, m.SelectedOutput)
			if m.SelectionTruncated {
				fmt.Fprint(out, " (preview truncated)")
			}
			fmt.Fprintln(out)
		}
	}
}

// Previews are derived on inspection, never persisted in mark events.
func resolveMarkSelections(marks []MarkObservation, dir string) error {
	for index := range marks {
		m := &marks[index]
		if m.Selection == nil {
			continue
		}
		file, err := os.Open(filepath.Join(dir, "output.bin"))
		if err != nil {
			return err
		}
		size := m.Selection.End - m.Selection.Start
		limit := min(size, int64(4096))
		data := make([]byte, int(limit))
		_, err = file.ReadAt(data, m.Selection.Start)
		_ = file.Close()
		if err != nil {
			return fmt.Errorf("selected output unavailable: %w", err)
		}
		m.SelectedOutput, m.SelectionTruncated = string(data), size > limit
	}
	return nil
}
