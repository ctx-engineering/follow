package follow

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	artifactReportFormat = "follow-agent-report/v1"
	artifactMaxWait      = 300 // seconds; shell exec/result waits are bounded to 5m
)

// Run outcomes and the exit codes documented in artifactUsage.
const (
	exitPassed      = 0
	exitFailed      = 1
	exitBlocked     = 2
	exitNeedsAgent  = 3
	exitInterrupted = 4
)

type stepRecord struct {
	ID         string    `json:"id"`
	Phase      string    `json:"phase"`
	Scope      string    `json:"scope,omitempty"`
	Kind       string    `json:"kind"`
	Shell      string    `json:"shell,omitempty"`
	Argv       []string  `json:"argv,omitempty"`
	RequestID  string    `json:"request_id,omitempty"`
	ShellID    string    `json:"shell_id,omitempty"`
	CommandID  int64     `json:"command_id,omitempty"`
	State      string    `json:"state,omitempty"`
	ExitStatus *int      `json:"exit_status,omitempty"`
	ExpectExit *int      `json:"expect_exit,omitempty"`
	Status     string    `json:"status"`
	Reason     string    `json:"reason,omitempty"`
	Started    time.Time `json:"started,omitempty"`
	Finished   time.Time `json:"finished,omitempty"`
}

type networkSourceState struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Directory string `json:"directory"`
	Ready     string `json:"ready"`
}

// attemptState is the durable checkpoint (run.json) that `eval` reads back.
type attemptState struct {
	AttemptID  string                        `json:"attempt_id"`
	Manifest   string                        `json:"manifest"`
	Snapshot   string                        `json:"snapshot"`
	Inputs     map[string]any                `json:"inputs"`
	SessionID  string                        `json:"session_id,omitempty"`
	SessionDir string                        `json:"session_dir,omitempty"`
	Shells     map[string]string             `json:"shells,omitempty"`
	Sources    map[string]networkSourceState `json:"sources,omitempty"`
	Steps      []stepRecord                  `json:"steps"`
	Stopped    bool                          `json:"stopped"`
	Awaiting   string                        `json:"awaiting,omitempty"`
	Env        *envState                     `json:"environment,omitempty"`
	HandedOff  bool                          `json:"handed_off,omitempty"`
	Hold       bool                          `json:"hold,omitempty"`
	StartedAt  time.Time                     `json:"started_at"`
}

type evidenceRef struct {
	Kind    string `json:"kind"`
	Path    string `json:"path"`
	Locator string `json:"locator"`
	SHA256  string `json:"sha256,omitempty"`
}

type reportExpectation struct {
	ID        string        `json:"id"`
	Status    string        `json:"status"`
	DecidedBy string        `json:"decided_by"`
	Reason    string        `json:"reason"`
	Evidence  []evidenceRef `json:"evidence,omitempty"`
	Needs     string        `json:"needs,omitempty"`
}

type reportCleanup struct {
	Status string       `json:"status"`
	Reason string       `json:"reason,omitempty"`
	Steps  []stepRecord `json:"steps,omitempty"`
}

type reportCapture struct {
	Integrity    string   `json:"integrity"`
	Completeness string   `json:"completeness"`
	Limitations  []string `json:"limitations,omitempty"`
}

type artifactRunReport struct {
	Format          string              `json:"format"`
	Executor        string              `json:"executor"`
	AttemptID       string              `json:"attempt_id"`
	Artifact        reportArtifact      `json:"artifact"`
	Inputs          map[string]any      `json:"inputs"`
	Sessions        []reportSession     `json:"sessions,omitempty"`
	Capture         reportCapture       `json:"capture"`
	Execution       string              `json:"execution"`
	ProcedureStatus string              `json:"procedure_status"`
	Steps           []stepRecord        `json:"steps"`
	Expectations    []reportExpectation `json:"expectations"`
	Cleanup         reportCleanup       `json:"cleanup"`
	Environment     *reportEnvironment  `json:"environment,omitempty"`
	Handoff         *reportHandoff      `json:"handoff,omitempty"`
	Verdict         string              `json:"verdict,omitempty"`
	Needs           []string            `json:"needs_agent,omitempty"`
	Deviations      []string            `json:"deviations,omitempty"`
	Limitations     []string            `json:"limitations,omitempty"`
	StartedAt       time.Time           `json:"started_at"`
	FinishedAt      *time.Time          `json:"finished_at,omitempty"`
	EvaluatedFrom   string              `json:"evaluated_from,omitempty"`
}

type reportArtifact struct {
	ID     string `json:"id"`
	Format string `json:"format"`
	// Workspace is the key of the workspace the manifest came from, if any.
	Workspace string            `json:"workspace,omitempty"`
	Snapshot  string            `json:"snapshot"`
	Hashes    map[string]string `json:"hashes"`
}

type reportSession struct {
	ID        string `json:"id"`
	Directory string `json:"directory"`
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

func artifactRunsRoot() (string, error) {
	if v := os.Getenv("FOLLOW_ARTIFACT_RUNS"); v != "" {
		return v, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "follow-artifact-runs"), nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// bindInputs applies --input NAME=VALUE overrides to declared defaults.
func bindInputs(a *artifactV1, overrides []string) (map[string]any, error) {
	values := map[string]any{}
	types := map[string]string{}
	for _, in := range a.Inputs {
		values[in.ID] = in.Default
		types[in.ID] = in.Type
	}
	for _, o := range overrides {
		name, raw, ok := strings.Cut(o, "=")
		if !ok {
			return nil, fmt.Errorf("--input %q must be NAME=VALUE", o)
		}
		kind, declared := types[name]
		if !declared {
			return nil, fmt.Errorf("--input %s is not a declared input", name)
		}
		switch kind {
		case "string":
			values[name] = raw
		case "boolean":
			b, err := strconv.ParseBool(raw)
			if err != nil {
				return nil, fmt.Errorf("--input %s: %q is not a boolean", name, raw)
			}
			values[name] = b
		case "integer":
			n, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("--input %s: %q is not an integer", name, raw)
			}
			values[name] = json.Number(strconv.FormatInt(n, 10))
		case "number":
			f, err := strconv.ParseFloat(raw, 64)
			if err != nil {
				return nil, fmt.Errorf("--input %s: %q is not a number", name, raw)
			}
			values[name] = json.Number(strconv.FormatFloat(f, 'g', -1, 64))
		}
	}
	return values, nil
}

func placeholderValues(state *attemptState) map[string]any {
	vars := map[string]any{
		"attempt.id":  state.AttemptID,
		"snapshot":    state.Snapshot,
		"session":     state.SessionID,
		"attempt.dir": filepath.Dir(state.Snapshot),
	}
	for name, v := range state.Inputs {
		vars["input."+name] = v
	}
	for id, src := range state.Sources {
		vars["network."+id+".ready"] = src.Ready
	}
	return vars
}

func valueText(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case bool:
		return strconv.FormatBool(t)
	case json.Number:
		return t.String()
	}
	return fmt.Sprint(v)
}

// expandValue returns a typed value when the whole string is one placeholder.
func expandValue(s string, vars map[string]any) (any, error) {
	if m := placeholderPattern.FindStringSubmatchIndex(s); m != nil && m[0] == 0 && m[1] == len(s) {
		name := strings.TrimSpace(s[m[2]:m[3]])
		v, ok := vars[name]
		if !ok {
			return nil, fmt.Errorf("placeholder {{%s}} has no value", name)
		}
		return v, nil
	}
	text, err := expandText(s, vars)
	return text, err
}

func expandText(s string, vars map[string]any) (string, error) {
	var failure error
	out := placeholderPattern.ReplaceAllStringFunc(s, func(m string) string {
		name := strings.TrimSpace(m[2 : len(m)-2])
		v, ok := vars[name]
		if !ok {
			failure = fmt.Errorf("placeholder {{%s}} has no value", name)
			return m
		}
		return valueText(v)
	})
	return out, failure
}

type selfResult struct {
	Stdout   []byte
	Stderr   string
	ExitCode int
}

// runSelf executes this same binary so the runner and the skill share one
// definition of every control operation.
func runSelf(ctx context.Context, self string, args ...string) (selfResult, error) {
	cmd := exec.CommandContext(ctx, self, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &limitedBuffer{buf: &stderr, max: 4096}
	err := cmd.Run()
	res := selfResult{Stdout: stdout.Bytes(), Stderr: strings.TrimSpace(stderr.String())}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		return res, nil
	}
	return res, err
}

type limitedBuffer struct {
	buf *bytes.Buffer
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if room := l.max - l.buf.Len(); room > 0 {
		if len(p) > room {
			l.buf.Write(p[:room])
		} else {
			l.buf.Write(p)
		}
	}
	return len(p), nil
}

type attemptRunner struct {
	ctx    context.Context
	self   string
	art    *artifactV1
	dir    string
	state  *attemptState
	vars   map[string]any
	report *artifactRunReport
	stderr io.Writer
	envArt *artifactV1
	// envVars are the placeholder values while an environment's steps run.
	envVars map[string]any
	scope   string // "" for the main artifact, "environment" for its environment
	// viewer, when set, shows the run live (--watch); it never affects results.
	viewer stepViewer
}

// currentVars returns the placeholder values for the scope being executed.
func (r *attemptRunner) currentVars() map[string]any {
	if r.scope == "environment" && r.envVars != nil {
		return r.envVars
	}
	return r.vars
}

func (r *attemptRunner) save() error {
	if err := atomicJSON(filepath.Join(r.dir, "run.json"), r.state); err != nil {
		return err
	}
	return atomicJSON(filepath.Join(r.dir, "report.json"), r.report)
}

func artifactRunCommand(args []string, out, stderr io.Writer) error {
	return artifactRunOrStart(false, args, out, stderr)
}

func artifactStartCommand(args []string, out, stderr io.Writer) error {
	return artifactRunOrStart(true, args, out, stderr)
}

func artifactRunOrStart(hold bool, args []string, out, stderr io.Writer) error {
	name := "run"
	if hold {
		name = "start"
	}
	fs := flag.NewFlagSet("artifact "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print the final report as JSON")
	attemptDir := fs.String("attempt-dir", "", "private attempt directory (default: a new directory under the runs root)")
	keep := fs.Bool("keep-session", false, "leave the recorded shells alive after the run")
	watch := fs.Bool("watch", false, "show every shell of the run side by side in this terminal, read-only; Ctrl-b d stops watching")
	ws := fs.String("workspace", "", "workspace key or name to look an artifact id up in")
	var inputs multiFlag
	fs.Var(&inputs, "input", "bind a declared input as NAME=VALUE (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: follow artifact %s [--json] [--watch] [--workspace W] [--input NAME=VALUE]... [--attempt-dir DIR] [--keep-session] MANIFEST|ID", name)
	}
	manifest, err := resolveArtifactArg(fs.Arg(0), *ws)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return commandExit(exitBlocked)
	}
	validation, err := validateArtifactFile(manifest)
	if err != nil {
		fmt.Fprintf(stderr, "Invalid artifact: %v\n", err)
		return commandExit(exitBlocked)
	}
	if !validation.Runnable {
		fmt.Fprintf(stderr, "%s is %s and agent-run; use follow-artifact-run, or convert it to %s.\n", manifest, validation.Format, artifactFormatV1)
		return commandExit(exitBlocked)
	}
	_, art, _, err := loadArtifact(manifest)
	if err != nil {
		return err
	}
	bound, err := bindInputs(art, inputs)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return commandExit(exitBlocked)
	}
	var viewer stepViewer
	if *watch {
		if err := watchPreflight(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(stderr, err)
			return commandExit(exitBlocked)
		}
		viewer = newWatcher(os.Stdin, os.Stdout, stderr)
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	code, err := executeAttemptWatched(ctx, self, manifest, art, bound, *attemptDir, *keep, *asJSON, hold, viewer, out, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "follow:", err)
		return commandExit(exitBlocked)
	}
	if code == exitPassed {
		return nil
	}
	return commandExit(code)
}

func attemptSlug(id string) string {
	slug := regexp.MustCompile(`[^A-Za-z0-9]+`).ReplaceAllString(id, "-")
	slug = strings.Trim(slug, "-")
	if len(slug) > 28 {
		slug = slug[:28]
	}
	if slug == "" {
		slug = "artifact"
	}
	return slug
}

func executeAttempt(ctx context.Context, self, manifest string, art *artifactV1, inputs map[string]any, attemptDir string, keep, asJSON, hold bool, out, stderr io.Writer) (int, error) {
	return executeAttemptWatched(ctx, self, manifest, art, inputs, attemptDir, keep, asJSON, hold, nil, out, stderr)
}

func executeAttemptWatched(ctx context.Context, self, manifest string, art *artifactV1, inputs map[string]any, attemptDir string, keep, asJSON, hold bool, viewer stepViewer, out, stderr io.Writer) (int, error) {
	attemptID := fmt.Sprintf("%s-%s-%s", attemptSlug(art.ID), time.Now().UTC().Format("20060102T150405Z"), randomHex(3))
	if attemptDir == "" {
		root, err := artifactRunsRoot()
		if err != nil {
			return 0, err
		}
		if err := os.MkdirAll(root, 0o700); err != nil {
			return 0, err
		}
		attemptDir = filepath.Join(root, attemptID)
	} else {
		abs, err := filepath.Abs(attemptDir)
		if err != nil {
			return 0, err
		}
		attemptDir = abs
	}
	if err := os.Mkdir(attemptDir, 0o700); err != nil {
		return 0, fmt.Errorf("attempt directory: %w (each attempt needs a fresh directory)", err)
	}
	snapshot := filepath.Join(attemptDir, "snapshot")
	hashes, err := snapshotArtifact(manifest, art.Files, snapshot)
	if err != nil {
		return 0, err
	}
	state := &attemptState{AttemptID: attemptID, Manifest: manifest, Snapshot: snapshot, Inputs: inputs,
		Shells: map[string]string{}, Sources: map[string]networkSourceState{}, Hold: hold, StartedAt: time.Now().UTC()}
	report := &artifactRunReport{
		Format: artifactReportFormat, Executor: "runner", AttemptID: attemptID,
		Artifact: reportArtifact{ID: art.ID, Format: art.Format, Snapshot: snapshot, Hashes: hashes},
		Inputs:   inputs, Execution: "running", ProcedureStatus: "not_started",
		Capture: reportCapture{Integrity: "unverified", Completeness: "unverified"},
		Cleanup: reportCleanup{Status: "not_started"}, StartedAt: state.StartedAt,
		Steps: []stepRecord{}, Expectations: []reportExpectation{},
		Limitations: append([]string(nil), art.Limits...),
	}
	if w, ok := workspaceOfManifest(manifest); ok {
		report.Artifact.Workspace = w.Key
	}
	r := &attemptRunner{ctx: ctx, self: self, art: art, dir: attemptDir, state: state, report: report, stderr: stderr, viewer: viewer}
	if art.Environment != nil {
		env, envArt, err := prepareEnvironment(manifest, art, inputs, snapshot, hashes)
		if err != nil {
			return 0, err
		}
		state.Env, r.envArt = env, envArt
		report.Artifact.Hashes = hashes
		report.Limitations = append(report.Limitations, envArt.Limits...)
	}
	r.vars = placeholderValues(state)
	r.envVars = environmentValues(state, r.vars)
	// The header is written before any application action; an unfinished
	// header carries no verdict and is never success.
	if err := r.save(); err != nil {
		return 0, err
	}
	code := r.execute(keep)
	// The viewer is detached before anything is printed to this terminal.
	r.closeViewer()
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(r.report)
	} else {
		printReportSummary(out, r.report, attemptDir)
	}
	return code, nil
}

func snapshotArtifact(manifest string, files []string, dest string) (map[string]string, error) {
	if err := os.MkdirAll(dest, 0o700); err != nil {
		return nil, err
	}
	hashes := map[string]string{}
	base := filepath.Dir(manifest)
	copyOne := func(rel string) error {
		src := filepath.Join(base, filepath.FromSlash(rel))
		dst := filepath.Join(dest, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return err
		}
		info, err := os.Stat(src)
		if err != nil {
			return err
		}
		if err := os.WriteFile(dst, data, info.Mode().Perm()&0o700|0o600); err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		hashes[rel] = hex.EncodeToString(sum[:])
		return nil
	}
	if err := copyOne(filepath.Base(manifest)); err != nil {
		return nil, err
	}
	for _, f := range files {
		if err := copyOne(f); err != nil {
			return nil, err
		}
	}
	return hashes, nil
}

func (r *attemptRunner) interrupted() bool { return r.ctx.Err() != nil }

func (r *attemptRunner) execute(keep bool) int {
	r.report.Execution = "running"
	if err := r.setup(); err != nil {
		r.report.Execution = "blocked"
		r.report.Deviations = append(r.report.Deviations, err.Error())
		r.markSkipped(r.art.Procedure, "procedure", "setup failed")
		r.report.Verdict = "unknown"
		r.finalize()
		r.teardown(keep)
		return exitBlocked
	}
	r.startViewer()
	if r.envArt != nil && !r.runEnvironmentProcedure() {
		return r.blockedByEnvironment(keep)
	}
	return r.runFrom(0, keep)
}

// runFrom executes the procedure from index start, then cleanup, stop and
// evaluation. A checkpoint step pauses the attempt instead: the recording and
// shells stay alive and `follow artifact resume` continues after it.
func (r *attemptRunner) runFrom(start int, keep bool) int {
	procedureOK := true
	for i := start; i < len(r.art.Procedure); i++ {
		step := r.art.Procedure[i]
		if step.Kind == "checkpoint" && !r.interrupted() && procedureOK {
			r.record(stepRecord{ID: step.ID, Phase: "procedure", Kind: "checkpoint", Status: "pending", Reason: step.Instructions, Started: time.Now().UTC()})
			r.state.Awaiting = step.ID
			r.report.Execution = "awaiting_human"
			r.report.Verdict = ""
			_ = r.save()
			return exitInterrupted
		}
		if r.interrupted() || !procedureOK {
			reason := "an earlier step failed"
			if r.interrupted() {
				reason = "run interrupted"
			}
			r.markSkipped(r.art.Procedure[i:], "procedure", reason)
			break
		}
		rec := r.runStep("procedure", step)
		if rec.Status != "pass" {
			procedureOK = false
		}
	}
	if (r.art.Kind == "environment" || r.state.Hold) && procedureOK && !r.interrupted() {
		if code := r.handoff(); code == exitPassed {
			return code
		}
		// Not ready: never hand off a broken environment. Clean up and stop.
		r.report.Verdict = ""
	}
	// Cleanup always runs, even after a failure or interruption, and only for
	// resources this attempt created.
	cleanupCtxOK := true
	for _, step := range r.art.Cleanup.Steps {
		rec := r.runStepCtx(context.Background(), "cleanup", step)
		if rec.Status != "pass" {
			cleanupCtxOK = false
		}
	}
	envCleanup := 0
	if r.envArt != nil {
		envCleanup = len(r.envArt.Cleanup.Steps)
		if !r.runEnvironmentCleanup() {
			cleanupCtxOK = false
		}
	}
	interrupted := r.interrupted()
	r.report.Execution = "completed"
	if interrupted {
		r.report.Execution = "interrupted"
	}
	r.report.ProcedureStatus = "followed"
	if !procedureOK {
		r.report.ProcedureStatus = "deviated"
	}
	switch {
	case len(r.art.Cleanup.Steps)+envCleanup == 0:
		r.report.Cleanup = reportCleanup{Status: "not_required"}
	case cleanupCtxOK:
		r.report.Cleanup.Status = "completed"
	default:
		r.report.Cleanup.Status = "failed"
		r.report.Cleanup.Reason = "one or more cleanup steps failed; remaining state was preserved for diagnosis"
	}
	_ = r.save()
	if r.state.SessionID != "" {
		if res, err := runSelf(context.Background(), r.self, "stop", r.state.SessionID); err != nil || res.ExitCode != 0 {
			r.report.Deviations = append(r.report.Deviations, "follow stop failed: "+firstNonEmpty(res.Stderr, errText(err)))
		} else {
			r.state.Stopped = true
		}
	}
	r.finalize()
	r.teardown(keep)
	switch r.report.Verdict {
	case "passed":
		return exitPassed
	case "failed":
		return exitFailed
	case "interrupted":
		return exitInterrupted
	}
	return exitNeedsAgent
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (r *attemptRunner) teardown(keep bool) {
	// Detach a watching terminal before its server goes away.
	r.closeViewer()
	if keep || r.state.SessionID == "" {
		return
	}
	// Evidence is retained; only the shells and their processes end.
	_, _ = runSelf(context.Background(), r.self, "terminate", r.state.SessionID)
}

func (r *attemptRunner) markSkipped(steps []artifactStep, phase, reason string) {
	for _, s := range steps {
		r.record(stepRecord{ID: s.ID, Phase: phase, Scope: r.scope, Kind: s.Kind, Shell: s.Shell, Status: "skip", Reason: reason})
	}
}

func (r *attemptRunner) record(rec stepRecord) {
	r.state.Steps = append(r.state.Steps, rec)
	r.report.Steps = r.state.Steps
	_ = r.save()
}

func (r *attemptRunner) finalize() {
	r.watchEvaluate()
	evaluateWithEnvironment(r.ctx, r.self, r.art, r.envArt, r.state, r.report)
	now := time.Now().UTC()
	r.report.FinishedAt = &now
	r.report.Steps = r.state.Steps
	cleanup := []stepRecord{}
	for _, s := range r.state.Steps {
		if s.Phase == "cleanup" {
			cleanup = append(cleanup, s)
		}
	}
	r.report.Cleanup.Steps = cleanup
	if r.interrupted() {
		r.report.Verdict = "interrupted"
	}
	_ = r.save()
}

// setup starts the session, shells and network sources declared by the
// manifest. Anything that fails here blocks the run before application actions.
func (r *attemptRunner) setup() error {
	ctx := r.ctx
	alias := attemptSlug(r.art.ID)
	if len(alias) > 30 {
		alias = alias[:30]
	}
	alias += "-" + r.state.AttemptID[len(r.state.AttemptID)-6:]
	args := []string{"start", "--detach", "--alias", alias, "--cwd", r.state.Snapshot}
	if r.art.Session == nil || !r.art.Session.AutoNetwork {
		args = append(args[:2], append([]string{"--no-network"}, args[2:]...)...)
	}
	res, err := runSelf(ctx, r.self, args...)
	if err != nil || res.ExitCode != 0 {
		return fmt.Errorf("could not start a Follow session: %s", firstNonEmpty(res.Stderr, errText(err)))
	}
	var started struct {
		Session struct {
			ID string `json:"id"`
		} `json:"session"`
	}
	if err := json.Unmarshal(res.Stdout, &started); err != nil || started.Session.ID == "" {
		return errors.New("follow start returned no session ID")
	}
	root, err := dataRoot()
	if err != nil {
		return err
	}
	dir, err := sessionDir(root, started.Session.ID)
	if err != nil {
		return err
	}
	r.state.SessionID, r.state.SessionDir = started.Session.ID, dir
	r.report.Sessions = []reportSession{{ID: started.Session.ID, Directory: dir}}
	r.vars = placeholderValues(r.state)
	r.envVars = environmentValues(r.state, r.vars)
	units := []struct {
		art   *artifactV1
		scope string
	}{{r.art, ""}}
	if r.envArt != nil {
		units = []struct {
			art   *artifactV1
			scope string
		}{{r.envArt, "environment"}, {r.art, ""}}
	}
	if err := os.MkdirAll(filepath.Join(r.dir, "network"), 0o700); err != nil {
		return err
	}
	for _, u := range units {
		r.scope = u.scope
		if err := r.startUnit(ctx, u.art); err != nil {
			r.scope = ""
			return err
		}
	}
	r.scope = ""
	return r.save()
}

// startUnit creates one artifact's managed shells and network sources.
func (r *attemptRunner) startUnit(ctx context.Context, art *artifactV1) error {
	for _, sh := range art.Shells {
		cwd := r.state.Snapshot
		if r.scope == "environment" {
			cwd = r.state.Env.Snapshot
		}
		if sh.Cwd != "" {
			var err error
			if cwd, err = expandText(sh.Cwd, r.currentVars()); err != nil {
				return err
			}
		}
		res, err := runSelf(ctx, r.self, "shell", "new", "--session", r.state.SessionID, "--managed", "--detach", "--cwd", cwd, sh.Name)
		if err != nil || res.ExitCode != 0 {
			return fmt.Errorf("could not create managed shell %q: %s", sh.Name, firstNonEmpty(res.Stderr, errText(err)))
		}
		var shell struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(res.Stdout, &shell); err != nil || shell.ID == "" {
			return fmt.Errorf("managed shell %q returned no shell ID", sh.Name)
		}
		r.state.Shells[sh.Name] = shell.ID
	}
	for _, n := range art.Network {
		args := []string{"network", "start", "--session", r.state.SessionID, "--capture", n.Capture}
		if n.MaxBytes > 0 {
			args = append(args, "--max-bytes", strconv.FormatInt(n.MaxBytes, 10))
		}
		if n.BodyBytes > 0 {
			args = append(args, "--body-bytes", strconv.FormatInt(n.BodyBytes, 10))
		}
		args = append(args, n.ID)
		res, err := runSelf(ctx, r.self, args...)
		if err != nil || res.ExitCode != 0 {
			return fmt.Errorf("could not start network source %q: %s", n.ID, firstNonEmpty(res.Stderr, errText(err)))
		}
		var started struct {
			ID        string `json:"id"`
			Name      string `json:"name"`
			Directory string `json:"directory"`
		}
		if err := json.Unmarshal(res.Stdout, &started); err != nil || started.ID == "" {
			return fmt.Errorf("network source %q returned unusable startup JSON", n.ID)
		}
		ready := filepath.Join(r.dir, "network", n.ID+".json")
		if err := os.WriteFile(ready, res.Stdout, 0o600); err != nil {
			return err
		}
		r.state.Sources[n.ID] = networkSourceState{ID: started.ID, Name: started.Name, Directory: started.Directory, Ready: ready}
		r.vars = placeholderValues(r.state)
		r.envVars = environmentValues(r.state, r.vars)
	}
	return nil
}

func (r *attemptRunner) runStep(phase string, step artifactStep) stepRecord {
	return r.runStepCtx(r.ctx, phase, step)
}

func (r *attemptRunner) expandArgv(step artifactStep) ([]string, error) {
	var argv []string
	for _, a := range step.Argv {
		v, err := expandText(a, r.currentVars())
		if err != nil {
			return nil, err
		}
		argv = append(argv, v)
	}
	for _, cond := range step.ArgvIf {
		if valuesEqual(r.state.Inputs[cond.Input], cond.Equals) {
			for _, a := range cond.Argv {
				v, err := expandText(a, r.currentVars())
				if err != nil {
					return nil, err
				}
				argv = append(argv, v)
			}
		}
	}
	return argv, nil
}

func (r *attemptRunner) runStepCtx(ctx context.Context, phase string, step artifactStep) stepRecord {
	r.watchStep(phase, step)
	rec := stepRecord{ID: step.ID, Phase: phase, Kind: step.Kind, Shell: step.Shell, Started: time.Now().UTC()}
	rec.Scope = r.scope
	finish := func(status, reason string) stepRecord {
		rec.Status, rec.Reason, rec.Finished = status, reason, time.Now().UTC()
		r.record(rec)
		r.watchDone(step, rec)
		return rec
	}
	wait := step.TimeoutSeconds
	if wait > artifactMaxWait {
		wait = artifactMaxWait
	}
	expect := 0
	if step.ExpectExit != nil {
		expect = *step.ExpectExit
	}
	switch step.Kind {
	case "command", "service":
		argv, err := r.expandArgv(step)
		if err != nil {
			return finish("fail", err.Error())
		}
		rec.Argv = argv
		rec.RequestID = randomHex(12)
		args := []string{"shell", "exec", "--session", r.state.SessionID, "--request-id", rec.RequestID}
		if step.Kind == "command" {
			rec.ExpectExit = &expect
			args = append(args, "--wait", fmt.Sprintf("%ds", wait))
		}
		args = append(args, step.Shell, "--")
		args = append(args, argv...)
		res, err := runSelf(ctx, r.self, args...)
		result, parsed := parseShellResult(res.Stdout)
		if (err != nil || res.ExitCode != 0) && !parsed {
			// Admission is ambiguous after a lost response: ask for the exact
			// request ID before concluding anything.
			q, qerr := runSelf(context.Background(), r.self, "shell", "result", "--session", r.state.SessionID, "--wait", "1s", step.Shell, rec.RequestID)
			if qerr == nil && q.ExitCode == 0 {
				result, parsed = parseShellResult(q.Stdout)
			}
			if !parsed {
				return finish("unknown", "command admission could not be confirmed: "+firstNonEmpty(res.Stderr, errText(err)))
			}
		}
		r.applyResult(&rec, result)
		if step.Kind == "service" {
			if result.State == "returned" {
				return finish("fail", fmt.Sprintf("service exited immediately with status %s", exitText(result.ExitStatus)))
			}
			return finish("pass", "service submitted; readiness is checked by a later step")
		}
		return r.judgeCommand(&rec, result, expect, finish)
	case "await":
		target := r.findStep(step.Step)
		if target == nil || target.RequestID == "" {
			return finish("fail", "the awaited service step was not submitted")
		}
		rec.ExpectExit = &expect
		rec.RequestID, rec.Shell = target.RequestID, target.Shell
		res, err := runSelf(ctx, r.self, "shell", "result", "--session", r.state.SessionID, "--wait", fmt.Sprintf("%ds", wait), target.Shell, target.RequestID)
		result, parsed := parseShellResult(res.Stdout)
		if !parsed {
			return finish("unknown", "could not read the service result: "+firstNonEmpty(res.Stderr, errText(err)))
		}
		r.applyResult(&rec, result)
		return r.judgeCommand(&rec, result, expect, finish)
	}
	return finish("fail", "unsupported step kind "+step.Kind)
}

func (r *attemptRunner) judgeCommand(rec *stepRecord, result shellResult, expect int, finish func(string, string) stepRecord) stepRecord {
	if result.State != "returned" {
		return finish("fail", fmt.Sprintf("did not return in time (state %s); the command keeps running and is unresolved", result.State))
	}
	if result.ExitStatus == nil {
		return finish("unknown", "returned without an exit status")
	}
	if *result.ExitStatus != expect {
		return finish("fail", fmt.Sprintf("exit status %d, expected %d", *result.ExitStatus, expect))
	}
	return finish("pass", fmt.Sprintf("exit status %d", *result.ExitStatus))
}

func exitText(p *int) string {
	if p == nil {
		return "unknown"
	}
	return strconv.Itoa(*p)
}

func (r *attemptRunner) findStep(id string) *stepRecord {
	for i := range r.state.Steps {
		if r.state.Steps[i].ID == id && r.state.Steps[i].Scope == r.scope {
			return &r.state.Steps[i]
		}
	}
	return nil
}

type shellResult struct {
	ShellID    string `json:"shell_id"`
	CommandID  int64  `json:"command_id"`
	State      string `json:"state"`
	ExitStatus *int   `json:"exit_status"`
	RequestID  string `json:"request_id"`
}

func parseShellResult(data []byte) (shellResult, bool) {
	var res shellResult
	if len(bytes.TrimSpace(data)) == 0 || json.Unmarshal(data, &res) != nil || res.State == "" {
		return shellResult{}, false
	}
	return res, true
}

func (r *attemptRunner) applyResult(rec *stepRecord, res shellResult) {
	rec.ShellID, rec.CommandID, rec.State, rec.ExitStatus = res.ShellID, res.CommandID, res.State, res.ExitStatus
}

func printReportSummary(out io.Writer, rep *artifactRunReport, dir string) {
	name := "report.json"
	if rep.Execution == "awaiting_human" {
		fmt.Fprintf(out, "Attempt %s: AWAITING A HUMAN\n", rep.AttemptID)
		for _, st := range rep.Steps {
			if st.Status == "pending" {
				fmt.Fprintf(out, "  checkpoint %s: %s\n", st.ID, st.Reason)
			}
		}
		fmt.Fprintf(out, "  The recording and shells are still live (session %s). When done: follow artifact resume %s\n", firstSession(rep), dir)
		return
	}
	if rep.Execution == "handoff" && rep.Handoff != nil {
		if len(rep.Handoff.Provides) == 0 {
			basis := "live"
			if rep.Capture.Integrity == "verified" {
				basis = "verified"
			}
			fmt.Fprintf(out, "Attempt %s: STATE REACHED (handoff), %s verdict %s\n", rep.AttemptID, basis, strings.ToUpper(rep.Verdict))
			for _, e := range rep.Expectations {
				fmt.Fprintf(out, "  %-18s %-7s %s\n", e.ID, e.Status, e.Reason)
			}
			for name := range rep.Handoff.Shells {
				fmt.Fprintf(out, "  shell %s\n", name)
			}
		} else {
			fmt.Fprintf(out, "Attempt %s: ENVIRONMENT READY (handoff)\n", rep.AttemptID)
		}
		for _, p := range rep.Handoff.Provides {
			fmt.Fprintf(out, "  %-16s shell %-10s %s\n", p.ID, p.Shell, p.Description)
		}
		fmt.Fprintf(out, "  Session %s is still recording; shells stay alive. Tear down with: follow artifact teardown %s\n", rep.Handoff.Session, dir)
		fmt.Fprintf(out, "Report: %s\n", filepath.Join(dir, name))
		return
	}
	fmt.Fprintf(out, "Attempt %s: %s\n", rep.AttemptID, strings.ToUpper(rep.Verdict))
	fmt.Fprintf(out, "  execution %s, procedure %s, cleanup %s\n", rep.Execution, rep.ProcedureStatus, rep.Cleanup.Status)
	for _, e := range rep.Expectations {
		fmt.Fprintf(out, "  %-18s %-7s %s\n", e.ID, e.Status, e.Reason)
	}
	for _, d := range rep.Deviations {
		fmt.Fprintf(out, "  deviation: %s\n", d)
	}
	if rep.Executor == "runner" {
		fmt.Fprintf(out, "Report: %s\n", filepath.Join(dir, name))
	}
}

func firstSession(rep *artifactRunReport) string {
	if len(rep.Sessions) > 0 {
		return rep.Sessions[0].ID
	}
	return ""
}

func artifactResumeCommand(args []string, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("artifact resume", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print the final report as JSON")
	keep := fs.Bool("keep-session", false, "leave the recorded shells alive after the run")
	watch := fs.Bool("watch", false, "show every shell of the run side by side in this terminal, read-only; Ctrl-b d stops watching")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: follow artifact resume [--json] [--watch] [--keep-session] ATTEMPT_DIR")
	}
	var viewer stepViewer
	if *watch {
		if err := watchPreflight(os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(stderr, err)
			return commandExit(exitBlocked)
		}
		viewer = newWatcher(os.Stdin, os.Stdout, stderr)
	}
	dir, err := filepath.Abs(fs.Arg(0))
	if err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	code, err := resumeAttemptWatched(ctx, self, dir, *keep, *asJSON, viewer, out, stderr)
	if err != nil {
		return err
	}
	if code == exitPassed {
		return nil
	}
	return commandExit(code)
}

func resumeAttempt(ctx context.Context, self, dir string, keep, asJSON bool, out, stderr io.Writer) (int, error) {
	return resumeAttemptWatched(ctx, self, dir, keep, asJSON, nil, out, stderr)
}

func resumeAttemptWatched(ctx context.Context, self, dir string, keep, asJSON bool, viewer stepViewer, out, stderr io.Writer) (int, error) {
	var state attemptState
	if err := readJSON(filepath.Join(dir, "run.json"), &state); err != nil {
		return 0, fmt.Errorf("not an attempt directory: %w", err)
	}
	if state.Awaiting == "" {
		fmt.Fprintln(stderr, "this attempt is not waiting at a checkpoint; start a new attempt instead")
		return exitBlocked, nil
	}
	var report artifactRunReport
	if err := readJSON(filepath.Join(dir, "report.json"), &report); err != nil {
		return 0, fmt.Errorf("attempt has no report: %w", err)
	}
	_, art, _, err := loadArtifact(filepath.Join(state.Snapshot, filepath.Base(state.Manifest)))
	if err != nil || art == nil {
		return 0, fmt.Errorf("snapshot manifest unusable: %v", err)
	}
	if res, err := runSelf(context.Background(), self, "shell", "list", "--json", state.SessionID); err != nil || res.ExitCode != 0 {
		fmt.Fprintln(stderr, "the attempt's recorded session is gone; the run cannot be resumed")
		return exitBlocked, nil
	}
	index := -1
	for i, s := range art.Procedure {
		if s.ID == state.Awaiting {
			index = i
		}
	}
	if index < 0 {
		return 0, errors.New("the awaited checkpoint is not in the snapshot manifest")
	}
	for i := range state.Steps {
		if state.Steps[i].ID == state.Awaiting && state.Steps[i].Status == "pending" {
			state.Steps[i].Status, state.Steps[i].Reason, state.Steps[i].Finished = "pass", "confirmed by the human via artifact resume", time.Now().UTC()
		}
	}
	state.Awaiting = ""
	report.Steps = state.Steps
	report.Execution = "running"
	envArt, err := loadEnvironmentForAttempt(&state)
	if err != nil {
		return 0, err
	}
	r := &attemptRunner{ctx: ctx, self: self, art: art, dir: dir, state: &state, report: &report, stderr: stderr, envArt: envArt, viewer: viewer}
	r.vars = placeholderValues(&state)
	r.envVars = environmentValues(&state, r.vars)
	r.startViewer()
	code := r.runFrom(index+1, keep)
	r.closeViewer()
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(r.report)
	} else {
		printReportSummary(out, r.report, dir)
	}
	return code, nil
}
