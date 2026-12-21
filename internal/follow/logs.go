package follow

// Log normalization is a derived view. It never edits recording files and never
// interprets a matching fingerprint as an application/scenario verdict.
import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

const logByteLimit = 4 << 20
const logMatchLimit = 50000

type logRule struct {
	Name    string   `json:"name"`
	Kind    string   `json:"kind"` // identity preserves equality; volatile deliberately does not.
	Pattern string   `json:"pattern"`
	Shells  []string `json:"shells,omitempty"`
}
type logPolicy struct {
	Version int       `json:"version"`
	Rules   []logRule `json:"rules"`
}
type logFingerprint struct {
	Shell            string `json:"shell"`
	ShellID          string `json:"shell_id"`
	RawBytes         int    `json:"raw_bytes"`
	RawSHA256        string `json:"raw_sha256"`
	NormalizedBytes  int    `json:"normalized_bytes"`
	NormalizedSHA256 string `json:"normalized_sha256"`
}
type logBaseline struct {
	SessionID string           `json:"session_id"`
	Directory string           `json:"directory"` // locator only; hashes remain usable without it.
	Streams   []logFingerprint `json:"streams"`
}
type logArtifact struct {
	Version      int         `json:"version"`
	Accepted     bool        `json:"accepted"`
	AllShells    bool        `json:"all_shells"`
	Policy       logPolicy   `json:"policy"`
	PolicySHA256 string      `json:"policy_sha256"`
	Baseline     logBaseline `json:"baseline"`
}
type logOccurrence struct {
	Shell   string `json:"shell"`
	ShellID string `json:"shell_id"`
	Start   int    `json:"output_start"`
	End     int    `json:"output_end"` // exclusive raw output.bin byte offset.
}
type logBinding struct {
	Name        string          `json:"name"`
	Kind        string          `json:"kind"`
	Placeholder string          `json:"placeholder"`
	Value       string          `json:"value"`
	Occurrences []logOccurrence `json:"occurrences"`
}
type logStream struct {
	Name, ID string
	Raw      []byte
}
type logSource struct {
	Directory, SessionID string
	Streams              []logStream
}
type normalizedLogs struct {
	Fingerprints []logFingerprint
	Bindings     []logBinding
	Text         [][]byte
	RuleMatches  []int
}
type compiledLogRule struct {
	logRule
	re *regexp.Regexp
}

var logName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
var logPlaceholder = regexp.MustCompile(`<follow:[a-z][a-z0-9_]{0,31}(?::[0-9]+)?>`)
var logHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

func logSHA(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}
func logPolicySHA(p logPolicy) string { b, _ := json.Marshal(p); return logSHA(b) }

func compileLogPolicy(p logPolicy) ([]compiledLogRule, error) {
	if p.Version != 1 || p.Rules == nil || len(p.Rules) > 64 {
		return nil, errors.New("log policy needs version 1 and a rules array (at most 64 rules)")
	}
	var rules []compiledLogRule
	kinds := map[string]string{}
	for n, r := range p.Rules {
		if !logName.MatchString(r.Name) || (r.Kind != "identity" && r.Kind != "volatile") || (kinds[r.Name] != "" && kinds[r.Name] != r.Kind) {
			return nil, fmt.Errorf("invalid name/kind in log rule %d", n+1)
		}
		kinds[r.Name] = r.Kind
		if len(r.Pattern) == 0 || len(r.Pattern) > 2048 || len(r.Shells) > 32 {
			return nil, fmt.Errorf("log rule %d exceeds policy limits", n+1)
		}
		seen := map[string]bool{}
		for _, s := range r.Shells {
			if validateAlias(s) != nil || seen[s] {
				return nil, fmt.Errorf("invalid shell scope in log rule %d", n+1)
			}
			seen[s] = true
		}
		re, err := regexp.Compile(r.Pattern)
		if err != nil || re.NumSubexp() != 1 || re.SubexpIndex("value") != 1 || re.MatchString("") {
			return nil, fmt.Errorf("log rule %d needs a valid nonempty Go regexp with exactly one named capture (?P<value>...)", n+1)
		}
		rules = append(rules, compiledLogRule{r, re})
	}
	return rules, nil
}

func normalizeLogs(p logPolicy, streams []logStream) (normalizedLogs, error) {
	rules, err := compileLogPolicy(p)
	if err != nil {
		return normalizedLogs{}, err
	}
	// Stable stream order also determines the first-seen identity numbering.
	streams = append([]logStream(nil), streams...)
	sort.Slice(streams, func(i, j int) bool { return streams[i].Name < streams[j].Name })
	out := normalizedLogs{Fingerprints: []logFingerprint{}, Bindings: []logBinding{}, RuleMatches: make([]int, len(rules))}
	bindings, ordinals := map[string]int{}, map[string]int{}
	total, matches := 0, 0
	for si, s := range streams {
		total += len(s.Raw)
		if len(streams) > 32 || total > logByteLimit || !utf8.Valid(s.Raw) || (si > 0 && streams[si-1].Name == s.Name) {
			return out, errors.New("logs require unique shells, UTF-8 output, at most 32 shells and 4 MiB total output")
		}
		if logPlaceholder.Match(s.Raw) {
			return out, fmt.Errorf("shell %q contains reserved <follow:...> placeholders", s.Name)
		}
		type capture struct{ start, end, rule int }
		var captures []capture
		for ri, r := range rules {
			if len(r.Shells) > 0 && !containsLogShell(r.Shells, s.Name) {
				continue
			}
			for _, m := range r.re.FindAllSubmatchIndex(s.Raw, logMatchLimit+1) {
				matches++
				if matches > logMatchLimit {
					return out, errors.New("normalization exceeds 50000 matches")
				}
				start, end := m[2], m[3]
				if start < 0 || start == end || (start == m[0] && end == m[1]) || bytes.IndexAny(s.Raw[start:end], "\r\n\x00\x1b") >= 0 {
					return out, fmt.Errorf("log rule %d must capture a nonempty single-line value and retain surrounding context", ri+1)
				}
				out.RuleMatches[ri]++
				captures = append(captures, capture{start, end, ri})
			}
		}
		sort.Slice(captures, func(i, j int) bool { return captures[i].start < captures[j].start })
		var normalized bytes.Buffer
		previous := 0
		for _, c := range captures {
			if c.start < previous {
				return out, fmt.Errorf("overlapping normalization captures in shell %q", s.Name)
			}
			r := rules[c.rule]
			value := string(s.Raw[c.start:c.end])
			key := r.Name + "\x00" + value
			bi, ok := bindings[key]
			if !ok {
				placeholder := "<follow:" + r.Name + ">"
				if r.Kind == "identity" {
					ordinals[r.Name]++
					placeholder = fmt.Sprintf("<follow:%s:%d>", r.Name, ordinals[r.Name])
				}
				bi = len(out.Bindings)
				bindings[key] = bi
				out.Bindings = append(out.Bindings, logBinding{Name: r.Name, Kind: r.Kind, Placeholder: placeholder, Value: value})
			}
			b := &out.Bindings[bi]
			b.Occurrences = append(b.Occurrences, logOccurrence{Shell: s.Name, ShellID: s.ID, Start: c.start, End: c.end})
			normalized.Write(s.Raw[previous:c.start])
			normalized.WriteString(b.Placeholder)
			previous = c.end
		}
		normalized.Write(s.Raw[previous:])
		text := normalized.Bytes()
		out.Text = append(out.Text, text)
		out.Fingerprints = append(out.Fingerprints, logFingerprint{s.Name, s.ID, len(s.Raw), logSHA(s.Raw), len(text), logSHA(text)})
	}
	return out, nil
}

func containsLogShell(names []string, name string) bool {
	for _, n := range names {
		if n == name {
			return true
		}
	}
	return false
}

// Read via regular-file handles and reject rather than silently truncating.
func readLogFile(path string, limit int64) ([]byte, error) {
	f, size, err := recoveryFile(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if size > limit {
		return nil, fmt.Errorf("%s exceeds log input limit (%d bytes)", filepath.Base(path), limit)
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if len(b) > int(limit) {
		return nil, errors.New("log input grew beyond limit")
	}
	return b, err
}
func decodeLogJSON(data []byte, target any) error {
	if len(data) > 1<<20 {
		return errors.New("log JSON exceeds 1 MiB")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("unexpected data after log JSON")
	}
	return nil
}
func readLogJSON(path string, target any) error {
	b, err := readLogFile(path, 1<<20)
	if err != nil {
		return err
	}
	return decodeLogJSON(b, target)
}

func resolveLogSource(target string) (string, error) {
	if strings.ContainsRune(target, os.PathSeparator) {
		return filepath.Abs(target)
	}
	root, err := dataRoot()
	if err != nil {
		return "", err
	}
	return resolveSession(root, target, true)
}

func readLogSource(dir string, selected []string) (logSource, error) {
	out := logSource{Directory: dir}
	// Preflight before the existing inspectors, which also validate event history.
	metadataBytes := int64(0)
	preflight := func(d string) error {
		for _, n := range []string{"session.json", "final.json", "events.jsonl", "output.bin"} {
			limit := int64(1 << 20)
			if n == "events.jsonl" {
				limit = 16 << 20
			}
			if n == "output.bin" {
				limit = logByteLimit
			}
			f, size, err := recoveryFile(filepath.Join(d, n))
			if err != nil {
				return err
			}
			f.Close()
			if size > limit {
				return fmt.Errorf("%s exceeds log inspection limit", n)
			}
			if n != "output.bin" {
				metadataBytes += size
			}
			if metadataBytes > 16<<20 {
				return errors.New("selected shell metadata exceeds 16 MiB")
			}
		}
		return nil
	}
	if _, err := readLogFile(filepath.Join(dir, "session.json"), 1<<20); err != nil {
		return out, err
	}
	parent, err := loadSession(dir)
	if err != nil {
		return out, err
	}
	out.SessionID = parent.ID
	if parent.MultiShell {
		if _, err = readLogFile(filepath.Join(dir, "shells.json"), 1<<20); err != nil {
			return out, err
		}
	}
	m, err := members(dir, parent)
	if err != nil {
		return out, err
	}
	if len(m.Shells) > 32 {
		return out, errors.New("logs support at most 32 shells")
	}
	var stopped Members
	stopErr := readLogJSON(filepath.Join(dir, "recording-stop.json"), &stopped)
	if stopErr == nil && !reflect.DeepEqual(stopped, m) {
		return out, errors.New("shell membership differs from the recording stop boundary")
	}
	if stopErr != nil && !os.IsNotExist(stopErr) {
		return out, stopErr
	}
	var frozen RecordingFinal
	err = readLogJSON(filepath.Join(dir, "recording-final.json"), &frozen)
	if err != nil && !os.IsNotExist(err) {
		return out, err
	}
	if err == nil {
		if stopErr != nil || frozen.Schema != schemaVersion || frozen.SessionID != parent.ID || len(frozen.Shells) != len(m.Shells) || (frozen.State != "stopped" && frozen.State != "incomplete") {
			return out, errors.New("recording shell membership changed")
		}
		for i, ref := range m.Shells {
			if frozen.Shells[i].ShellRef != ref {
				return out, errors.New("recording shell membership changed")
			}
		}
	}
	found := map[string]bool{}
	total := 0
	for i, ref := range m.Shells {
		if len(selected) > 0 && !containsLogShell(selected, ref.Name) {
			continue
		}
		found[ref.Name] = true
		d := memberDir(dir, ref)
		if err := preflight(d); err != nil {
			return out, fmt.Errorf("shell %q: %w", ref.Name, err)
		}
		if _, err := loadMember(dir, parent, ref); err != nil {
			return out, err
		}
		if len(frozen.Shells) > 0 {
			metaHash, _, e1 := digest(filepath.Join(d, "session.json"))
			finalHash, _, e2 := digest(filepath.Join(d, "final.json"))
			if e1 != nil || e2 != nil || metaHash != frozen.Shells[i].MetadataSHA256 || finalHash != frozen.Shells[i].FinalSHA256 {
				return out, errors.New("shell proof differs from recording final manifest")
			}
		}
		inspection, err := inspectSingle(d, false)
		if err != nil {
			return out, err
		}
		if inspection.Integrity != "verified" || inspection.Completeness != "verified" || inspection.Final == nil || (inspection.State != "stopped" && inspection.State != "exited") {
			return out, fmt.Errorf("shell %q requires verified finalized terminal evidence (integrity=%s, completeness=%s)", ref.Name, inspection.Integrity, inspection.Completeness)
		}
		raw, err := readLogFile(filepath.Join(d, "output.bin"), int64(logByteLimit-total))
		if err != nil {
			return out, err
		}
		total += len(raw)
		if logSHA(raw) != inspection.Final.OutputSHA256 {
			return out, errors.New("output changed while reading")
		}
		out.Streams = append(out.Streams, logStream{ref.Name, ref.ID, raw})
	}
	for _, name := range selected {
		if !found[name] {
			return out, fmt.Errorf("required shell %q is missing", name)
		}
	}
	sort.Slice(out.Streams, func(i, j int) bool { return out.Streams[i].Name < out.Streams[j].Name })
	return out, nil
}

func readLogArtifact(path string) (logArtifact, error) {
	var a logArtifact
	if err := readLogJSON(path, &a); err != nil {
		return a, err
	}
	if a.Version != 1 || a.PolicySHA256 != logPolicySHA(a.Policy) || !idPattern.MatchString(a.Baseline.SessionID) || len(a.Baseline.Streams) == 0 || len(a.Baseline.Streams) > 32 {
		return a, errors.New("invalid log artifact or changed policy; prepare a new baseline")
	}
	if _, err := compileLogPolicy(a.Policy); err != nil {
		return a, err
	}
	for i, s := range a.Baseline.Streams {
		if validateAlias(s.Shell) != nil || !idPattern.MatchString(s.ShellID) || !logHash.MatchString(s.RawSHA256) || !logHash.MatchString(s.NormalizedSHA256) || s.RawBytes < 0 || s.RawBytes > logByteLimit || s.NormalizedBytes < 0 || (i > 0 && a.Baseline.Streams[i-1].Shell >= s.Shell) {
			return a, errors.New("invalid baseline stream")
		}
	}
	return a, nil
}
func logSelected(a logArtifact) []string {
	if a.AllShells {
		return nil
	}
	var names []string
	for _, s := range a.Baseline.Streams {
		names = append(names, s.Shell)
	}
	return names
}
func baselineLogs(a logArtifact, dir string) (normalizedLogs, error) {
	if dir == "" {
		dir = a.Baseline.Directory
	}
	s, err := readLogSource(dir, logSelected(a))
	if err != nil {
		return normalizedLogs{}, err
	}
	n, err := normalizeLogs(a.Policy, s.Streams)
	if err != nil {
		return n, err
	}
	for i, count := range n.RuleMatches {
		if count == 0 {
			return n, fmt.Errorf("baseline rule %d has no matches", i+1)
		}
	}
	if s.SessionID != a.Baseline.SessionID || !reflect.DeepEqual(n.Fingerprints, a.Baseline.Streams) {
		return n, errors.New("baseline source no longer matches the artifact")
	}
	return n, nil
}

// Link a fully written temp file into place: publication is atomic and never
// overwrites an existing artifact (including dangling symlinks).
func createLogArtifact(path string, a logArtifact) error {
	b, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".follow-logs-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err = f.Write(append(b, '\n')); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = os.Link(f.Name(), path); err != nil {
		return err
	}
	return syncRecoveryDir(filepath.Dir(path))
}
