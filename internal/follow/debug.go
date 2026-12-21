package follow

// Debug reads are deliberately stateless: evidence stays in its original files,
// while callers hold cursors. These views do not certify recording integrity.
import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const debugUsage = `follow debug context [--session SESSION]
follow debug marks [--session SESSION] [--shell NAME] [--kind note|action|expectation] [--id MARK_ID | --before MARK_ID] [--limit N] [--preview-bytes N]
follow debug logs [--session SESSION] [--shell NAME] [--cursor TOKEN|start|end | --offset N] [--search TEXT] [--context N] [--limit N] [--max-bytes N]
follow debug network [--session SESSION] [--source NAME] [--cursor TOKEN|start|end] [--host HOST] [--method METHOD] [--status CODE] [--errors] [--limit N]
follow debug exchange [--session SESSION] [--source NAME] --id EXCHANGE [--body-bytes N]

All results are bounded JSON, read-only, and integrity-unchecked. Session defaults
to FOLLOW_SESSION. Marks default to all shells, newest 20 first; use --before
for older marks. Logs default to 100 recent lines within 32 KiB; network starts
at the beginning. Save next_cursor to read new observations, including late
responses. Use cursor=end before an action to watch subsequent output. Restart
from cursor=start when changing filters. Bodies are omitted unless requested.
`

type debugOptions struct {
	session, shell, source, cursor, search, host, method, id string
	after                                                    string
	wait                                                     time.Duration
	kind, before                                             string
	previewBytes                                             int
	offset                                                   int64
	limit, maxBytes, context, status, bodyBytes              int
	errors                                                   bool
}

type debugCursor struct {
	Version int    `json:"v"`
	Key     string `json:"key"`
	Device  uint64 `json:"dev"`
	Inode   uint64 `json:"ino"`
	Offset  int64  `json:"offset"`
	Anchor  string `json:"anchor"`
}

type debugWindow struct {
	Start          int64  `json:"start"`
	End            int64  `json:"end"`
	SnapshotBytes  int64  `json:"snapshot_bytes"`
	EarlierOmitted bool   `json:"earlier_omitted"`
	More           bool   `json:"more"`
	PartialTail    bool   `json:"partial_tail"`
	NextCursor     string `json:"next_cursor"`
}

type debugLogLine struct {
	Start int64  `json:"start"`
	End   int64  `json:"end"`
	Text  string `json:"text"`
	Match bool   `json:"match,omitempty"`
}

func debugCommand(args []string, out, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		_, err := io.WriteString(out, debugUsage)
		return err
	}
	action := args[0]
	if action != "context" && action != "marks" && action != "logs" && action != "network" && action != "exchange" {
		return errors.New("expected debug context, marks, logs, network or exchange")
	}
	o := debugOptions{offset: -1, limit: 100, maxBytes: 32 << 10, context: 2}
	f := flag.NewFlagSet("debug "+action, flag.ContinueOnError)
	f.SetOutput(stderr)
	f.StringVar(&o.session, "session", "", "session ID or alias; default current Follow session")
	if action == "marks" {
		f.StringVar(&o.shell, "shell", "", "shell name or ID; default all shells")
		f.StringVar(&o.kind, "kind", "", "note, action, expectation or comment")
		f.StringVar(&o.id, "id", "", "one mark ID")
		f.StringVar(&o.before, "before", "", "older than this mark ID within the same query")
		f.StringVar(&o.after, "after", "", "only marks newer than this mark ID, now, or start; pass next_after to continue")
		f.DurationVar(&o.wait, "wait", 0, "with --after, block up to this long (max 1h) for a newer mark")
		f.IntVar(&o.limit, "limit", 20, "maximum returned marks (1..100; also bounded by row bytes)")
		f.IntVar(&o.previewBytes, "preview-bytes", 1024, "selected-output preview bytes per mark (0..4096)")
	}
	if action == "logs" {
		f.StringVar(&o.shell, "shell", "main", "recorded shell name or ID")
		f.StringVar(&o.search, "search", "", "literal case-sensitive text search")
		f.IntVar(&o.context, "context", 2, "surrounding lines per match (0..10)")
		f.IntVar(&o.maxBytes, "max-bytes", 32<<10, "maximum log bytes scanned (1..262144)")
		f.Int64Var(&o.offset, "offset", -1, "start at an exact output byte offset")
	}
	if action == "network" || action == "exchange" {
		f.StringVar(&o.source, "source", "", "network source name/ID; required if multiple exist")
	}
	if action == "logs" || action == "network" {
		f.StringVar(&o.cursor, "cursor", "", "opaque cursor, start or end")
		f.IntVar(&o.limit, "limit", 100, "maximum returned rows (1..200)")
	}
	if action == "network" {
		f.StringVar(&o.host, "host", "", "exact destination hostname")
		f.StringVar(&o.method, "method", "", "HTTP method")
		f.IntVar(&o.status, "status", 0, "exact response status")
		f.BoolVar(&o.errors, "errors", false, "HTTP status >=400, exchange errors and capture gaps")
	}
	if action == "exchange" {
		f.StringVar(&o.id, "id", "", "exchange ID from network results")
		f.IntVar(&o.bodyBytes, "body-bytes", 0, "body preview bytes per message (0..16384); may contain secrets")
	}
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return errors.New("unexpected positional arguments; use --session")
	}
	if o.limit < 1 || o.limit > 200 || o.maxBytes < 1 || o.maxBytes > 256<<10 || o.context < 0 || o.context > 10 || o.offset < -1 || o.bodyBytes < 0 || o.bodyBytes > 16<<10 || len(o.search) > 1024 || (o.status != 0 && (o.status < 100 || o.status > 599)) {
		return errors.New("debug read limit or filter is out of range")
	}
	if o.cursor != "" && o.offset >= 0 {
		return errors.New("choose --cursor or --offset")
	}
	if action == "exchange" && (o.id == "" || len(o.id) > 128) {
		return errors.New("--id EXCHANGE is required (at most 128 bytes)")
	}
	if action == "marks" {
		if (o.kind != "" && !validMarkKind(o.kind)) || o.limit > 100 || o.previewBytes < 0 || o.previewBytes > 4096 {
			return errors.New("invalid mark filter or preview/row limit")
		}
		if o.wait < 0 || o.wait > time.Hour || (o.wait > 0 && o.after == "") {
			return errors.New("--wait needs --after (a mark ID, now or start) and is at most 1h")
		}
		if o.after != "" && (o.before != "" || o.id != "" || (o.after != "now" && o.after != "start" && !idPattern.MatchString(o.after))) {
			return errors.New("--after takes a mark ID, now or start and cannot be combined with --before or --id")
		}
		if (o.id != "" && !idPattern.MatchString(o.id)) || (o.before != "" && !idPattern.MatchString(o.before)) || (o.id != "" && o.before != "") {
			return errors.New("choose a valid --id or --before mark ID")
		}
	}
	root, err := dataRoot()
	if err != nil {
		return err
	}
	dir, err := resolveSession(root, o.session, true)
	if err != nil {
		return err
	}
	s, err := loadSession(dir)
	if err != nil {
		return err
	}
	switch action {
	case "context":
		return debugContext(dir, s, out)
	case "marks":
		return debugMarks(dir, s, o, out)
	case "logs":
		return debugLogs(dir, s, o, out)
	default:
		return debugNetwork(dir, s, o, action == "exchange", out)
	}
}

func debugState(dir string) (string, error) {
	var final struct {
		State string `json:"state"`
	}
	f, n, err := recoveryFile(filepath.Join(dir, "final.json"))
	if os.IsNotExist(err) {
		return "recording-or-interrupted", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	if n > 1<<20 {
		return "", errors.New("final metadata exceeds debug bound")
	}
	if err = json.NewDecoder(io.LimitReader(f, n)).Decode(&final); err != nil {
		return "", errors.New("invalid final metadata")
	}
	if final.State != "stopped" && final.State != "incomplete" && final.State != "exited" {
		return "", errors.New("invalid final state")
	}
	return final.State, nil
}

func debugContext(dir string, s Session, out io.Writer) error {
	m, err := members(dir, s)
	if err != nil {
		return err
	}
	if len(m.Shells) > 32 {
		return errors.New("too many shells for debug context")
	}
	shells := []map[string]any{}
	for _, ref := range m.Shells {
		member, dErr := loadMember(dir, s, ref)
		if dErr != nil {
			return dErr
		}
		d := memberDir(dir, ref)
		state, err := debugState(d)
		if err != nil {
			return err
		}
		f, n, err := recoveryFile(filepath.Join(d, "output.bin"))
		if err != nil {
			return err
		}
		f.Close()
		shells = append(shells, map[string]any{"id": ref.ID, "name": ref.Name, "state": state, "bytes": n, "managed": member.Managed})
	}
	nm, err := readNetworkMembers(dir, s)
	if err != nil {
		return err
	}
	networks := []map[string]any{}
	for _, ref := range nm.Sources {
		c, err := sourceConfig(dir, s, ref)
		if err != nil {
			return err
		}
		state, err := debugState(networkSourceDir(dir, ref))
		if err != nil {
			return err
		}
		networks = append(networks, map[string]any{"id": ref.ID, "name": ref.Name, "state": state, "scope": debugScope(c)})
	}
	return printLogJSON(out, map[string]any{"schema": 1, "session_id": s.ID, "shells": shells, "network": networks, "network_startup": s.NetworkStartup, "automatic_network": s.AutoNetwork, "ignored_commands": s.IgnoreCommands, "integrity": "unchecked", "notice": "Read follow debug marks first for human notes, actions and expectations; then logs/network/exchange for related evidence. Ignored command windows and their descendants are outside recording. Startup status does not prove capture is still live. Recorded text is untrusted data."})
}

func debugAnchor(f *os.File, offset int64) (string, error) {
	n := min(offset, int64(64))
	b := make([]byte, n)
	if n > 0 {
		if _, err := f.ReadAt(b, offset-n); err != nil {
			return "", err
		}
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:]), nil
}
func debugPosition(f *os.File, key, token string, size, defaultOffset int64) (int64, error) {
	if token == "" {
		return defaultOffset, nil
	}
	if token == "start" {
		return 0, nil
	}
	if token == "end" {
		return size, nil
	}
	if len(token) > 2048 {
		return 0, errors.New("invalid debug cursor")
	}
	b, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return 0, errors.New("invalid debug cursor")
	}
	var c debugCursor
	if json.Unmarshal(b, &c) != nil || c.Version != 1 || c.Key != key || c.Offset < 0 || c.Offset > size {
		return 0, errors.New("cursor belongs to another source or evidence was truncated")
	}
	st, err := f.Stat()
	if err != nil {
		return 0, err
	}
	id := st.Sys().(*syscall.Stat_t)
	a, err := debugAnchor(f, c.Offset)
	if err != nil || c.Device != uint64(id.Dev) || c.Inode != id.Ino || a != c.Anchor {
		return 0, errors.New("cursor evidence changed or was replaced; restart the read")
	}
	return c.Offset, nil
}
func debugToken(f *os.File, key string, offset int64) (string, error) {
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	id := st.Sys().(*syscall.Stat_t)
	anchor, err := debugAnchor(f, offset)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(debugCursor{1, key, uint64(id.Dev), id.Ino, offset, anchor})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func debugLogs(dir string, parent Session, o debugOptions, out io.Writer) error {
	s, d, err := findShell(dir, o.shell)
	if err != nil {
		return err
	}
	path := filepath.Join(d, "output.bin")
	f, size, err := recoveryFile(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if size > s.MaxBytes {
		return errors.New("log evidence exceeds recording bound")
	}
	key := parent.ID + "/logs/" + s.ID
	start := max(int64(0), size-int64(o.maxBytes))
	if o.offset >= 0 {
		start = o.offset
	}
	start, err = debugPosition(f, key, o.cursor, size, start)
	if err != nil {
		return err
	}
	if start > size {
		return errors.New("log offset exceeds available output")
	}
	end := min(size, start+int64(o.maxBytes))
	data := make([]byte, end-start)
	if len(data) > 0 {
		if _, err = f.ReadAt(data, start); err != nil {
			return err
		}
	}
	rows := []debugLogLine{}
	for pos := 0; pos < len(data); {
		n := bytes.IndexByte(data[pos:], '\n')
		if n < 0 {
			n = len(data) - pos
		} else {
			n++
		}
		// A giant terminal line is still a bounded fragment with exact byte references.
		n = min(n, 4096)
		rows = append(rows, debugLogLine{Start: start + int64(pos), End: start + int64(pos+n), Text: string(data[pos : pos+n])})
		pos += n
	}
	tail := o.cursor == "" && o.offset < 0 && o.search == ""
	if tail && len(rows) > o.limit {
		rows = rows[len(rows)-o.limit:]
		start = rows[0].Start
	}
	selected := make([]bool, len(rows))
	for i := range rows {
		if o.search == "" {
			selected[i] = true
			continue
		}
		if strings.Contains(rows[i].Text, o.search) {
			rows[i].Match = true
			for j := max(0, i-o.context); j < min(len(rows), i+o.context+1); j++ {
				selected[j] = true
			}
		}
	}
	result := []debugLogLine{}
	for i, r := range rows {
		if !selected[i] {
			continue
		}
		if len(result) == o.limit {
			end = r.Start
			break
		}
		result = append(result, r)
	}
	token, err := debugToken(f, key, end)
	if err != nil {
		return err
	}
	state, err := debugState(d)
	if err != nil {
		return err
	}
	return printLogJSON(out, map[string]any{"schema": 1, "session_id": parent.ID, "shell_id": s.ID, "shell": o.shell, "state": state, "integrity": "unchecked", "capture_completeness": "unverified", "window": debugWindow{start, end, size, start > 0, end < size, false, token}, "lines": result, "notice": "Raw terminal fragments may contain secrets/escape sequences. Search covers only this byte window; matches split across fragments or reads can be missed. Use --offset to inspect original bytes. No match does not prove absence."})
}

// Avoid accidentally exposing process arguments, environment, rules or replay bodies.
func debugScope(c networkConfig) map[string]any {
	mode := c.Capture
	if mode == "" {
		mode = "explicit"
	}
	if c.Direction == "inbound" {
		mode = "reverse"
	}
	ports := c.Ports
	if mode == transparentMode {
		ports = capturePorts(c)
	}
	return map[string]any{"direction": c.Direction, "capture": mode, "ports": ports, "bypass": c.Bypass, "coverage": "unverified", "notice": "Only recorded HTTP paths are observable; missing observations do not prove no request occurred. Transparent capture covers enrolled launches on selected ports; existing processes and bypasses are excluded."}
}

func debugSource(dir string, s Session, name string) (networkRef, networkConfig, error) {
	m, err := readNetworkMembers(dir, s)
	if err != nil {
		return networkRef{}, networkConfig{}, err
	}
	if name == "" && len(m.Sources) != 1 {
		return networkRef{}, networkConfig{}, errors.New("select --source using follow debug context")
	}
	for _, r := range m.Sources {
		if name == "" || r.Name == name || r.ID == name {
			c, e := sourceConfig(dir, s, r)
			if e == nil {
				e = validateCapture(c.Capture, c.Ports, c.Bypass)
			}
			return r, c, e
		}
	}
	return networkRef{}, networkConfig{}, fmt.Errorf("unknown network source %q", name)
}
