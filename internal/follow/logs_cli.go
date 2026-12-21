package follow

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"reflect"
	"strings"
	"time"
)

const logsUsage = `follow logs — deterministic terminal-log comparison (no network data)

  follow logs prepare --artifact FILE [--agent codex|claude|pi | --policy FILE] [--shells NAME,...] [SESSION]
  follow logs inspect --artifact FILE [--bindings] [--baseline-dir DIR]
  follow logs accept --artifact FILE [--baseline-dir DIR]
  follow logs compare --artifact FILE [--json] [--bindings] [--diff] [--baseline-dir DIR] [SESSION]

SESSION accepts an ID, alias, session directory, or the inherited Follow session.
Prepare writes one new draft file; review its rules, then accept it explicitly.
Compare uses the frozen policy without invoking an agent. Exit 0 means matching
logs under an accepted policy, 1 means different logs, and 2 means unusable input.
--bindings exposes original values and raw output.bin byte spans. --diff shows
the first differing normalized byte per shell. Neither writes another file.
All selected shells must have verified finalized output. Default scope: all shells.
Headless preparation sends selected logs to the chosen agent/provider; it is not
secret redaction. No agent runs when --policy is supplied.
`

type logStreamComparison struct {
	Shell      string          `json:"shell"`
	Status     string          `json:"status"`
	Baseline   *logFingerprint `json:"baseline,omitempty"`
	Current    *logFingerprint `json:"current,omitempty"`
	Difference *logDifference  `json:"difference,omitempty"`
}
type logDifference struct {
	Offset   int    `json:"normalized_byte_offset"`
	Baseline string `json:"baseline_context"`
	Current  string `json:"current_context"`
}
type logComparison struct {
	Status         string                `json:"status"`
	Scope          string                `json:"scope"`
	ArtifactSHA256 string                `json:"artifact_sha256"`
	PolicySHA256   string                `json:"policy_sha256"`
	SessionID      string                `json:"session_id"`
	Directory      string                `json:"directory"`
	Streams        []logStreamComparison `json:"streams"`
	Bindings       []logBinding          `json:"bindings,omitempty"`
}

func logsCommand(args []string, out, stderr io.Writer) error {
	err := runLogs(args, out, stderr)
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return err
	}
	var code commandExit
	if errors.As(err, &code) {
		return err
	}
	fmt.Fprintln(stderr, "follow logs:", err)
	return commandExit(2)
}

func runLogs(args []string, out, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "help" {
		_, err := io.WriteString(out, logsUsage)
		return err
	}
	action := args[0]
	if action != "prepare" && action != "inspect" && action != "accept" && action != "compare" {
		return errors.New("expected logs prepare, inspect, accept or compare")
	}
	f := flag.NewFlagSet("logs "+action, flag.ContinueOnError)
	f.SetOutput(stderr)
	path := f.String("artifact", "", "external log artifact JSON file")
	var agent, policy, shells, baseDir string
	var asJSON, bindings, diff bool
	var timeout time.Duration
	if action == "prepare" {
		f.StringVar(&agent, "agent", "", "headless codex, claude or pi")
		f.StringVar(&policy, "policy", "", "use a local policy without invoking an agent")
		f.StringVar(&shells, "shells", "", "comma-separated selected shell names; default all")
		f.DurationVar(&timeout, "timeout", 2*time.Minute, "agent deadline, between 1s and 10m")
	} else {
		f.StringVar(&baseDir, "baseline-dir", "", "relocated baseline session directory (inspection/diff only)")
	}
	if action == "compare" {
		f.BoolVar(&asJSON, "json", false, "print a comparison report")
		f.BoolVar(&diff, "diff", false, "first normalized difference per shell")
	}
	if action == "inspect" || action == "compare" {
		f.BoolVar(&bindings, "bindings", false, "include original values and byte references")
	}
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if *path == "" {
		return errors.New("--artifact FILE is required")
	}
	if f.NArg() > 1 || ((action == "accept" || action == "inspect") && f.NArg() != 0) {
		return errors.New("unexpected positional arguments; options precede SESSION")
	}
	if action == "prepare" {
		if agent != "" && policy != "" {
			return errors.New("choose --agent or --policy")
		}
		if timeout < time.Second || timeout > 10*time.Minute {
			return errors.New("--timeout must be between 1s and 10m")
		}
		if _, err := os.Lstat(*path); !os.IsNotExist(err) {
			return errors.New("artifact already exists or cannot be inspected; choose a new file")
		}
		dir, err := resolveLogSource(f.Arg(0))
		if err != nil {
			return err
		}
		var selected []string
		if shells != "" {
			seen := map[string]bool{}
			for _, s := range strings.Split(shells, ",") {
				if validateAlias(s) != nil || seen[s] {
					return errors.New("--shells needs unique valid shell names")
				}
				seen[s] = true
				selected = append(selected, s)
			}
		}
		source, err := readLogSource(dir, selected)
		if err != nil {
			return err
		}
		var p logPolicy
		if policy != "" {
			err = readLogJSON(policy, &p)
		} else {
			p, err = proposeLogPolicy(agent, timeout, source)
		}
		if err != nil {
			return err
		}
		n, err := normalizeLogs(p, source.Streams)
		if err != nil {
			return err
		}
		for i, count := range n.RuleMatches {
			if count == 0 {
				return fmt.Errorf("rule %d has no baseline matches; remove untested rules", i+1)
			}
		}
		// A harness cannot swap the baseline underneath publication.
		again, err := readLogSource(dir, selected)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(source, again) {
			return errors.New("baseline changed during preparation")
		}
		a := logArtifact{Version: 1, AllShells: len(selected) == 0, Policy: p, PolicySHA256: logPolicySHA(p), Baseline: logBaseline{source.SessionID, source.Directory, n.Fingerprints}}
		if err = createLogArtifact(*path, a); err != nil {
			return err
		}
		fmt.Fprintf(out, "Created draft %s (%d shells, %d rules).\nReview: follow logs inspect --artifact %s\nAccept: follow logs accept --artifact %s\n", *path, len(n.Fingerprints), len(p.Rules), *path, *path)
		return nil
	}
	a, err := readLogArtifact(*path)
	if err != nil {
		return err
	}
	if action == "inspect" {
		// Portable inspection works without raw baseline files. Bindings require them.
		if !bindings {
			return printLogJSON(out, a)
		}
		n, err := baselineLogs(a, baseDir)
		if err != nil {
			return err
		}
		return printLogJSON(out, struct {
			Artifact    logArtifact  `json:"artifact"`
			Bindings    []logBinding `json:"bindings"`
			RuleMatches []int        `json:"rule_matches"`
		}{a, n.Bindings, n.RuleMatches})
	}
	if action == "accept" {
		identity, err := fileIdentity(*path)
		if err != nil {
			return err
		}
		if _, err = baselineLogs(a, baseDir); err != nil {
			return err
		}
		current, err := readLogArtifact(*path)
		if err != nil {
			return err
		}
		next, err := fileIdentity(*path)
		if err != nil {
			return err
		}
		if identity != next || !reflect.DeepEqual(a, current) {
			return errors.New("artifact changed while accepting; review again")
		}
		a.Accepted = true
		if err = atomicJSON(*path, a); err != nil {
			return err
		}
		fmt.Fprintln(out, "Accepted log policy and baseline. Matching logs do not establish a scenario verdict.")
		return nil
	}
	if !a.Accepted {
		return errors.New("log policy is a draft; review with logs inspect, then logs accept")
	}
	dir, err := resolveLogSource(f.Arg(0))
	if err != nil {
		return err
	}
	source, err := readLogSource(dir, logSelected(a))
	if err != nil {
		return err
	}
	n, err := normalizeLogs(a.Policy, source.Streams)
	if err != nil {
		return err
	}
	again, err := readLogSource(dir, logSelected(a))
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(source, again) {
		return errors.New("recording changed during comparison")
	}
	report := compareLogFingerprints(a, n)
	report.SessionID, report.Directory = source.SessionID, source.Directory
	report.PolicySHA256 = a.PolicySHA256
	// Hash the exact parsed object, not a potentially concurrently edited path.
	ab, err := readLogFile(*path, 1<<20)
	if err != nil {
		return err
	}
	var current logArtifact
	if err = decodeLogJSON(ab, &current); err != nil || !reflect.DeepEqual(a, current) {
		return errors.New("artifact changed during comparison")
	}
	report.ArtifactSHA256 = logSHA(ab)
	if bindings {
		report.Bindings = n.Bindings
	}
	if diff && report.Status != "same" {
		baseline, err := baselineLogs(a, baseDir)
		if err != nil {
			return fmt.Errorf("diff needs the verified baseline recording (use --baseline-dir after moving it): %w", err)
		}
		for i := range report.Streams {
			s := &report.Streams[i]
			if s.Status != "different" {
				continue
			}
			var before, after []byte
			for j, f := range baseline.Fingerprints {
				if f.Shell == s.Shell {
					before = baseline.Text[j]
				}
			}
			for j, f := range n.Fingerprints {
				if f.Shell == s.Shell {
					after = n.Text[j]
				}
			}
			s.Difference = firstLogDifference(before, after)
		}
	}
	if asJSON {
		err = json.NewEncoder(out).Encode(report)
	} else {
		fmt.Fprintf(out, "Logs: %s (%s; reviewed policy %s)\n", report.Status, report.Scope, a.PolicySHA256[:12])
		for _, s := range report.Streams {
			fmt.Fprintf(out, "  %s: %s\n", s.Shell, s.Status)
			if d := s.Difference; d != nil {
				fmt.Fprintf(out, "    normalized byte %d: baseline=%q current=%q\n", d.Offset, d.Baseline, d.Current)
			}
		}
		if bindings {
			err = json.NewEncoder(out).Encode(report.Bindings)
		}
		fmt.Fprintln(out, "This compares terminal logs only; scenario assertions remain separate.")
	}
	if err != nil {
		return err
	}
	if report.Status != "same" {
		return commandExit(1)
	}
	return nil
}

func printLogJSON(out io.Writer, value any) error {
	e := json.NewEncoder(out)
	e.SetIndent("", "  ")
	return e.Encode(value)
}

func compareLogFingerprints(a logArtifact, n normalizedLogs) logComparison {
	r := logComparison{Status: "same", Scope: "selected shells", Streams: []logStreamComparison{}}
	if a.AllShells {
		r.Scope = "all shells"
	}
	for i := range a.Baseline.Streams {
		b := &a.Baseline.Streams[i]
		s := logStreamComparison{Shell: b.Shell, Status: "missing", Baseline: b}
		for j := range n.Fingerprints {
			c := &n.Fingerprints[j]
			if c.Shell != b.Shell {
				continue
			}
			s.Current = c
			s.Status = "different"
			if c.NormalizedBytes == b.NormalizedBytes && c.NormalizedSHA256 == b.NormalizedSHA256 {
				s.Status = "same"
			}
			break
		}
		r.Streams = append(r.Streams, s)
		if s.Status != "same" {
			r.Status = "different"
		}
	}
	for i := range n.Fingerprints {
		c := &n.Fingerprints[i]
		found := false
		for _, b := range a.Baseline.Streams {
			if b.Shell == c.Shell {
				found = true
				break
			}
		}
		if !found {
			r.Status = "different"
			r.Streams = append(r.Streams, logStreamComparison{Shell: c.Shell, Status: "added", Current: c})
		}
	}
	return r
}
func firstLogDifference(before, after []byte) *logDifference {
	i := 0
	for i < len(before) && i < len(after) && before[i] == after[i] {
		i++
	}
	if i == len(before) && i == len(after) {
		return nil
	}
	start := max(0, i-60)
	return &logDifference{i, string(before[start:min(len(before), i+100)]), string(after[start:min(len(after), i+100)])}
}
