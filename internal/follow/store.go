package follow

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const schemaVersion = 1
const sessionSchemaVersion = 10
const defaultMaxBytes = 256 << 20

type Session struct {
	Managed             bool                   `json:"managed,omitempty"`
	AutoNetwork         string                 `json:"auto_network,omitempty"`
	NetworkStartup      string                 `json:"network_startup,omitempty"`
	IgnoreFile          string                 `json:"ignore_file,omitempty"`
	IgnoreCommands      []string               `json:"ignore_commands,omitempty"`
	EnvironmentProtocol string                 `json:"environment_protocol,omitempty"`
	MarkKey             string                 `json:"mark_key,omitempty"`
	RepositoryProtocol  string                 `json:"repository_protocol,omitempty"`
	InitialRepository   *RepositoryObservation `json:"initial_repository,omitempty"`
	Schema              int                    `json:"schema"`
	ID                  string                 `json:"id"`
	Created             time.Time              `json:"created"`
	Cwd                 string                 `json:"cwd"`
	Command             []string               `json:"command"`
	Runtime             string                 `json:"runtime"`
	Pane                string                 `json:"pane"`
	Tmux                string                 `json:"tmux"`
	MaxBytes            int64                  `json:"max_bytes"`
	CaptureProtocol     string                 `json:"capture_protocol,omitempty"`
	MultiShell          bool                   `json:"multi_shell,omitempty"`
	ParentID            string                 `json:"parent_id,omitempty"`
	ShellName           string                 `json:"shell_name,omitempty"`
	CommandProtocol     string                 `json:"command_protocol,omitempty"`
}

type Event struct {
	Mark     *Mark         `json:"mark,omitempty"`
	Schema   int           `json:"schema"`
	Seq      int64         `json:"seq"`
	Time     time.Time     `json:"received_at"`
	Kind     string        `json:"kind"`
	Offset   int64         `json:"offset,omitempty"`
	Length   int           `json:"length,omitempty"`
	Reason   string        `json:"reason,omitempty"`
	Boundary *Boundary     `json:"boundary,omitempty"`
	Command  *CommandEvent `json:"command,omitempty"`
}

type Boundary struct {
	Method string `json:"method"`
	Offset int64  `json:"offset"`
	Token  string `json:"token,omitempty"`
}

type Final struct {
	MarkError    string    `json:"mark_error,omitempty"`
	Schema       int       `json:"schema"`
	SessionID    string    `json:"session_id"`
	State        string    `json:"state"`
	Reason       string    `json:"reason"`
	Ended        time.Time `json:"ended"`
	Bytes        int64     `json:"bytes"`
	Events       int64     `json:"events"`
	OutputSHA256 string    `json:"output_sha256"`
	EventsSHA256 string    `json:"events_sha256"`
	Boundary     *Boundary `json:"boundary,omitempty"`
	CommandError string    `json:"command_error,omitempty"`
}

type Inspection struct {
	Network           []managedNetworkInspection `json:"network,omitempty"`
	Timeline          []timelineEntry            `json:"timeline,omitempty"`
	TimelineBasis     string                     `json:"timeline_basis,omitempty"`
	TimelineTruncated bool                       `json:"timeline_truncated,omitempty"`
	MarkCount         int                        `json:"mark_count"`
	Marks             []MarkObservation          `json:"marks,omitempty"`
	Alias             string                     `json:"alias,omitempty"`
	Session           Session                    `json:"session"`
	State             string                     `json:"state"`
	Reason            string                     `json:"reason,omitempty"`
	Bytes             int64                      `json:"bytes"`
	IndexedBytes      int64                      `json:"indexed_bytes"`
	Events            int64                      `json:"events"`
	Integrity         string                     `json:"integrity"`
	Completeness      string                     `json:"capture_completeness"`
	Final             *Final                     `json:"final,omitempty"`
	OutputTail        string                     `json:"output_tail,omitempty"`
	Shells            []Inspection               `json:"shells,omitempty"`
	RecordingFinal    *RecordingFinal            `json:"recording_final,omitempty"`
	CommandMetadata   CommandSummary             `json:"command_metadata"`
	Commands          []CommandObservation       `json:"commands,omitempty"`
}

func now() time.Time { return time.Now().UTC() }

func newID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func dataRoot() (string, error) {
	if root := os.Getenv("FOLLOW_DATA_DIR"); root != "" {
		return filepath.Abs(root)
	}
	if root := os.Getenv("XDG_STATE_HOME"); root != "" {
		return filepath.Abs(filepath.Join(root, "follow"))
	}
	home, err := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "follow"), err
}

// Do not chmod an existing caller-selected directory or accept one exposing evidence.
func privateDir(path string) error {
	if err := os.MkdirAll(path, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("%s must be a private directory (mode 0700)", path)
	}
	return nil
}

var idPattern = regexp.MustCompile(`^[0-9a-f]{24}$`)

func sessionDir(root, id string) (string, error) {
	if !idPattern.MatchString(id) {
		return "", errors.New("invalid session ID")
	}
	return filepath.Join(root, "sessions", id), nil
}

func readJSON(path string, value any) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	d := json.NewDecoder(io.LimitReader(file, 1<<20))
	if err := d.Decode(value); err != nil {
		return err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return errors.New("unexpected data after JSON document")
	}
	return nil
}

// Caller must serialize writers. The rename is the publication boundary; fsync the directory too.
func atomicJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".publish-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err = file.Write(append(data, '\n')); err != nil {
		return err
	}
	if err = file.Sync(); err != nil {
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	if err = os.Rename(file.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func loadSession(dir string) (Session, error) {
	var s Session
	err := readJSON(filepath.Join(dir, "session.json"), &s)
	if err == nil && ((s.Schema < 1 || s.Schema > sessionSchemaVersion) || !idPattern.MatchString(s.ID) || s.ID != filepath.Base(dir)) {
		err = errors.New("unsupported or invalid session metadata")
	}
	if err == nil && ((s.Schema == 1 && (s.MultiShell || s.ParentID != "")) || (s.Schema >= 2 && !s.MultiShell && s.ParentID == "")) {
		err = errors.New("invalid session schema capabilities")
	}
	if err == nil && (filepath.Dir(s.Runtime) != "/tmp" || !strings.HasPrefix(filepath.Base(s.Runtime), "follow-") || !panePattern.MatchString(s.Pane) || s.MaxBytes <= 0) {
		err = errors.New("invalid session runtime metadata")
	}
	if err == nil && s.ParentID != "" && (!idPattern.MatchString(s.ParentID) || filepath.Base(filepath.Dir(dir)) != "shells" || filepath.Base(filepath.Dir(filepath.Dir(dir))) != s.ParentID || validateAlias(s.ShellName) != nil) {
		err = errors.New("invalid shell identity")
	}
	if err == nil {
		err = validateSessionCapture(s)
	}
	if err == nil && s.Managed && (s.Schema < 10 || s.CommandProtocol != managedCommandProtocol) {
		err = errors.New("invalid managed shell capability")
	}
	if err == nil && s.CommandProtocol != "" && (s.Schema < 3 || (s.CommandProtocol != commandProtocol && !(s.Managed && s.CommandProtocol == managedCommandProtocol))) {
		err = errors.New("unsupported command metadata protocol")
	}
	if err == nil {
		if s.Schema >= 5 && (!markKeyPattern.MatchString(s.MarkKey) || s.MarkKey == "d") {
			err = errors.New("invalid mark shortcut")
		}
		if s.Schema >= 4 && (s.RepositoryProtocol != repositoryProtocol || s.InitialRepository == nil) {
			err = errors.New("missing repository capability")
		}
		if s.RepositoryProtocol != "" && (s.Schema < 4 || s.RepositoryProtocol != repositoryProtocol) {
			err = errors.New("unsupported repository protocol")
		}
		if e := validateRepository(s.InitialRepository); e != nil {
			err = e
		}
	}
	return s, err
}

func digest(path string) (string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	hash := sha256.New()
	n, err := io.Copy(hash, file)
	return hex.EncodeToString(hash.Sum(nil)), n, err
}

// Read a valid prefix. A partial trailing line is never invented into a complete event.
func eventPrefix(path string) (count, offset int64, err error) {
	count, offset, _, _, err = readEvents(path)
	return
}

type eventSequence struct {
	count, offset int64
	boundary      *Boundary
	ended         bool
	commands      commandTimeline
	markIDs       map[string]bool
}

func (v *eventSequence) accept(event Event) error {
	if event.Schema != schemaVersion || event.Seq != v.count+1 {
		return errors.New("invalid event sequence or schema")
	}
	if v.ended || (v.count == 0 && event.Kind != "capture-started") || (v.boundary != nil && event.Kind != "capture-ended") {
		return errors.New("invalid capture lifecycle")
	}
	switch event.Kind {
	case "capture-started":
		if v.count != 0 {
			return errors.New("duplicate capture start")
		}
	case "capture-ended":
		if v.count == 0 {
			return errors.New("capture end before start")
		}
		v.ended = true
	case "capture-boundary":
		if event.Boundary == nil || event.Boundary.Offset != v.offset {
			return errors.New("invalid capture boundary")
		}
		v.boundary = event.Boundary
	case "output":
		if v.count == 0 {
			return errors.New("output before capture start")
		}
		if event.Offset != v.offset || event.Length <= 0 || int64(event.Length) > (1<<63-1)-v.offset {
			return errors.New("invalid output offsets")
		}
		v.offset += int64(event.Length)
	case "command-hooks-ready", "command-start", "command-return", "command-gap":
		if err := v.commands.accept(event); err != nil {
			return err
		}
	case "mark":
		if validateMark(event.Mark) != nil || (event.Mark.Selection != nil && event.Mark.Selection.End > v.offset) || event.Offset != v.offset || event.Time.IsZero() || v.markIDs[event.Mark.ID] {
			return errors.New("invalid mark event")
		}
		if v.markIDs == nil {
			v.markIDs = map[string]bool{}
		}
		v.markIDs[event.Mark.ID] = true
	default:
		return errors.New("unknown event kind")
	}
	v.count++
	return nil
}

func readEvents(path string) (count, offset int64, boundary *Boundary, ended bool, err error) {
	file, err := os.Open(path)
	if err != nil {
		return 0, 0, nil, false, err
	}
	defer file.Close()
	r := bufio.NewReaderSize(file, 64<<10)
	v := eventSequence{}
	for {
		line, readErr := r.ReadSlice('\n')
		if readErr == io.EOF && len(line) == 0 {
			return v.count, v.offset, v.boundary, v.ended, nil
		}
		if readErr != nil {
			return v.count, v.offset, v.boundary, v.ended, errors.New("partial or oversized event record")
		}
		var event Event
		if json.Unmarshal(line, &event) != nil {
			return v.count, v.offset, v.boundary, v.ended, errors.New("invalid event sequence or schema")
		}
		if err := v.accept(event); err != nil {
			return v.count, v.offset, v.boundary, v.ended, err
		}
	}
}

func inspectSingle(dir string, includeOutput bool) (Inspection, error) {
	s, err := loadSession(dir)
	if err != nil {
		return Inspection{}, err
	}
	i := Inspection{Session: s, State: "interrupted", Reason: "no final manifest and recorder unavailable", Integrity: "unfinalized", Completeness: "unverified"}
	// A display label must not prevent ID-based evidence inspection or stopping
	// capture if the separate mutable registry is unavailable.
	i.Alias, _ = aliasFor(filepath.Dir(filepath.Dir(dir)), s.ID)
	outPath, eventsPath := filepath.Join(dir, "output.bin"), filepath.Join(dir, "events.jsonl")
	if info, err := os.Stat(outPath); err == nil {
		i.Bytes = info.Size()
	}
	count, indexed, boundary, ended, prefixErr := readEvents(eventsPath)
	i.Events, i.IndexedBytes = count, indexed
	marks, markErr := readMarks(dir, s)
	i.MarkCount = len(marks)
	if markErr != nil {
		prefixErr = markErr
	}
	var final Final
	finalErr := readJSON(filepath.Join(dir, "final.json"), &final)
	if finalErr == nil {
		i.Final, i.State, i.Reason, i.Integrity = &final, final.State, final.Reason, "verified"
		outHash, size, outErr := digest(outPath)
		eventHash, _, eventErr := digest(eventsPath)
		validState := final.State == "stopped" || final.State == "exited" || final.State == "incomplete"
		if !validState || final.Schema != schemaVersion || final.SessionID != s.ID || outErr != nil || eventErr != nil || prefixErr != nil ||
			final.Bytes != size || indexed != size || final.Events != count || final.OutputSHA256 != outHash || final.EventsSHA256 != eventHash {
			i.State, i.Integrity, i.Reason = "corrupt", "failed", "final manifest does not match the retained evidence"
		}
		if final.Boundary != nil {
			proof := final.Boundary
			valid := (final.State == "stopped" && proof.Method == "pty-output-fence-v1" && fenceToken.MatchString(proof.Token)) ||
				(final.State == "exited" && proof.Method == "tmux-pane-exit-drain-v1" && proof.Token == "")
			if !valid || !ended || boundary == nil || *boundary != *proof || proof.Offset != indexed || s.CaptureProtocol != captureProtocol {
				i.State, i.Integrity, i.Reason = "corrupt", "failed", "invalid or inconsistent capture boundary proof"
			} else if i.Integrity == "verified" {
				i.Completeness = "verified"
			}
		} else if boundary != nil || (s.CaptureProtocol == captureProtocol && (final.State == "stopped" || final.State == "exited")) {
			i.State, i.Integrity, i.Reason = "corrupt", "failed", "missing capture boundary proof"
		}
	} else if !errors.Is(finalErr, os.ErrNotExist) {
		i.State, i.Integrity, i.Reason = "corrupt", "failed", "invalid final manifest"
	} else if response, err := request(s, "status", 500*time.Millisecond); err == nil {
		i.State, i.Reason = response.State, response.Error
	}
	if prefixErr != nil && i.State == "interrupted" {
		i.Reason += "; " + prefixErr.Error()
	}
	if i.State == "incomplete" {
		i.Completeness = "incomplete"
	}
	if i.State == "corrupt" {
		i.Completeness = "failed"
	}
	i.CommandMetadata, _, err = inspectCommands(dir, s, i.State)
	if err != nil && i.Final != nil {
		i.State, i.Integrity, i.Completeness, i.Reason = "corrupt", "failed", "failed", "invalid command evidence: "+err.Error()
	}
	if i.Final != nil && i.Final.CommandError != "" {
		i.CommandMetadata.Coverage, i.CommandMetadata.Reason = "gapped", i.Final.CommandError
	}
	if includeOutput {
		file, err := os.Open(outPath)
		if err == nil {
			defer file.Close()
			const limit = 32 << 10
			start := max(int64(0), i.Bytes-limit)
			if _, err := file.Seek(start, io.SeekStart); err != nil {
				return i, err
			}
			data, err := io.ReadAll(io.LimitReader(file, limit))
			if err != nil {
				return i, err
			}
			i.OutputTail = string(data)
		}
	}
	return i, nil
}
