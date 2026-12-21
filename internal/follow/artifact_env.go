package follow

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

// An environment artifact starts services in their own recorded shells, proves
// readiness and hands them over in the still-recording session. A scenario that
// references one runs it first, in the same session, and is blocked (never
// failed) when it is not ready.

type envState struct {
	ArtifactID string         `json:"artifact_id"`
	Manifest   string         `json:"manifest"`
	Snapshot   string         `json:"snapshot"`
	Inputs     map[string]any `json:"inputs"`
}

type reportEnvironment struct {
	ArtifactID   string              `json:"artifact_id"`
	Verdict      string              `json:"verdict"`
	Expectations []reportExpectation `json:"expectations"`
}

type reportHandoff struct {
	Session         string            `json:"session"`
	Shells          map[string]string `json:"shells"`
	Provides        []artifactProvide `json:"provides"`
	NetworkSources  map[string]string `json:"network_sources,omitempty"`
	DeferredCleanup []string          `json:"deferred_cleanup"`
	Note            string            `json:"note"`
}

func environmentValues(state *attemptState, base map[string]any) map[string]any {
	if state.Env == nil {
		return nil
	}
	vars := map[string]any{}
	for k, v := range base {
		if len(k) < 6 || k[:6] != "input." {
			vars[k] = v
		}
	}
	for name, v := range state.Env.Inputs {
		vars["input."+name] = v
	}
	vars["snapshot"] = state.Env.Snapshot
	return vars
}

// bindEnvironmentInputs resolves the inputs an artifact passes to its
// environment: literal values or references to the artifact's own inputs.
func bindEnvironmentInputs(env, art *artifactV1, bound map[string]any) map[string]any {
	inputs := map[string]any{}
	for _, in := range env.Inputs {
		inputs[in.ID] = in.Default
	}
	for name, value := range art.Environment.Inputs {
		if ref, ok := value.(map[string]any); ok {
			from, _ := ref["from_input"].(string)
			inputs[name] = bound[from]
		} else {
			inputs[name] = value
		}
	}
	return inputs
}

// prepareEnvironment loads the referenced environment, binds its inputs and
// snapshots it under snapshot/environment so the exact bytes are pinned.
func prepareEnvironment(manifest string, art *artifactV1, bound map[string]any, snapshot string, hashes map[string]string) (*envState, *artifactV1, error) {
	env, envPath, err := loadEnvironmentV1(manifest, art)
	if err != nil {
		return nil, nil, err
	}
	inputs := bindEnvironmentInputs(env, art, bound)
	dest := filepath.Join(snapshot, "environment")
	envHashes, err := snapshotArtifact(envPath, env.Files, dest)
	if err != nil {
		return nil, nil, err
	}
	for k, v := range envHashes {
		hashes["environment/"+k] = v
	}
	return &envState{ArtifactID: env.ID, Manifest: filepath.Join(dest, filepath.Base(envPath)), Snapshot: dest, Inputs: inputs}, env, nil
}

func loadEnvironmentForAttempt(state *attemptState) (*artifactV1, error) {
	if state.Env == nil {
		return nil, nil
	}
	_, env, _, err := loadArtifact(state.Env.Manifest)
	if err != nil || env == nil {
		return nil, fmt.Errorf("snapshot environment unusable: %v", err)
	}
	return env, nil
}

// runEnvironmentProcedure runs the environment's own steps; it is ready only if
// every one of them passed.
func (r *attemptRunner) runEnvironmentProcedure() bool {
	r.scope = "environment"
	defer func() { r.scope = "" }()
	ready := true
	for i, step := range r.envArt.Procedure {
		if r.interrupted() || !ready {
			reason := "an earlier environment step failed"
			if r.interrupted() {
				reason = "run interrupted"
			}
			r.markSkipped(r.envArt.Procedure[i:], "procedure", reason)
			break
		}
		if rec := r.runStep("procedure", step); rec.Status != "pass" {
			ready = false
		}
	}
	return ready
}

// runEnvironmentCleanup tears down only what the environment started.
func (r *attemptRunner) runEnvironmentCleanup() bool {
	r.scope = "environment"
	defer func() { r.scope = "" }()
	ok := true
	for _, step := range r.envArt.Cleanup.Steps {
		if rec := r.runStepCtx(context.Background(), "cleanup", step); rec.Status != "pass" {
			ok = false
		}
	}
	return ok
}

// blockedByEnvironment ends a scenario whose environment is not ready: the
// scenario never ran, so nothing is judged about the product.
func (r *attemptRunner) blockedByEnvironment(keep bool) int {
	r.markSkipped(r.art.Procedure, "procedure", "environment not ready")
	ok := r.runEnvironmentCleanup()
	r.report.Execution = "blocked"
	r.report.ProcedureStatus = "deviated"
	r.report.Deviations = append(r.report.Deviations, "the referenced environment did not become ready; the scenario was not run")
	r.report.Cleanup.Status = "completed"
	if !ok {
		r.report.Cleanup.Status = "failed"
	}
	r.stopRecording()
	r.finalize()
	r.teardown(keep)
	return exitBlocked
}

func (r *attemptRunner) stopRecording() {
	if r.state.SessionID == "" {
		return
	}
	if res, err := runSelf(context.Background(), r.self, "stop", r.state.SessionID); err != nil || res.ExitCode != 0 {
		r.report.Deviations = append(r.report.Deviations, "follow stop failed: "+firstNonEmpty(res.Stderr, errText(err)))
	} else {
		r.state.Stopped = true
	}
}

// handoff leaves a ready standalone environment running in the still-recording
// session. Cleanup is deferred to `follow artifact teardown`.
func (r *attemptRunner) handoff() int {
	r.report.Execution = "handoff"
	r.report.ProcedureStatus = "followed"
	evaluateAttemptMode(r.ctx, r.self, r.art, r.state, r.report, true)
	if r.envArt != nil {
		evaluateEnvironment(r.ctx, r.self, r.envArt, r.state, r.report, true)
		if r.report.Verdict == "passed" && r.report.Environment != nil && r.report.Environment.Verdict != "passed" {
			r.report.Verdict = "unknown"
		}
	}
	// An environment must be ready to be handed over. A scenario started as a
	// foundation is handed over whatever its checks say: a reproduced failure is
	// a valid place to start an investigation. The verdict is still reported.
	if r.art.Kind == "environment" && r.report.Verdict != "passed" {
		return exitNeedsAgent
	}
	var deferred []string
	for _, s := range r.art.Cleanup.Steps {
		deferred = append(deferred, s.ID)
	}
	if r.envArt != nil {
		for _, s := range r.envArt.Cleanup.Steps {
			deferred = append(deferred, "environment/"+s.ID)
		}
	}
	sources := map[string]string{}
	for id, src := range r.state.Sources {
		sources[id] = src.Ready
	}
	r.report.Cleanup = reportCleanup{Status: "deferred", Reason: "teardown is deferred to whoever finishes the session: follow artifact teardown " + r.dir}
	r.report.Handoff = &reportHandoff{Session: r.state.SessionID, Shells: r.state.Shells, Provides: r.art.Provides, NetworkSources: sources, DeferredCleanup: deferred,
		Note: "The session is still recording; evidence files keep growing and integrity is unverified until teardown stops the recording."}
	r.state.HandedOff = true
	now := time.Now().UTC()
	r.report.FinishedAt = &now
	r.report.Steps = r.state.Steps
	_ = r.save()
	return exitPassed
}

// evaluateEnvironment judges the environment's own readiness expectations.
func evaluateEnvironment(ctx context.Context, self string, envArt *artifactV1, state *attemptState, report *artifactRunReport, live bool) {
	ev := &evaluator{ctx: ctx, self: self, art: envArt, state: state, scope: "environment", live: live,
		vars: environmentValues(state, placeholderValues(state)), hashes: map[string]string{}, shell: map[string]string{}}
	env := &reportEnvironment{ArtifactID: envArt.ID, Verdict: "passed"}
	rank := map[string]int{"pass": 0, "unknown": 1, "fail": 2}
	worst := "pass"
	for _, e := range envArt.Expectations {
		res := reportExpectation{ID: e.ID, DecidedBy: "check"}
		if e.Check == nil {
			res.Status, res.DecidedBy, res.Reason = "unknown", "agent", "no machine check declared"
		} else {
			c := ev.run(e.Check)
			res.Status, res.Reason, res.Evidence = c.Status, c.Reason, c.Evidence
		}
		if rank[res.Status] > rank[worst] {
			worst = res.Status
		}
		env.Expectations = append(env.Expectations, res)
	}
	for _, s := range state.Steps {
		if s.Scope == "environment" && s.Phase == "procedure" && s.Status != "pass" && worst == "pass" {
			worst = "unknown"
		}
	}
	switch worst {
	case "fail":
		env.Verdict = "failed"
	case "unknown":
		env.Verdict = "unknown"
	}
	report.Environment = env
}

type teardownReport struct {
	AttemptID string       `json:"attempt_id"`
	Status    string       `json:"status"`
	Steps     []stepRecord `json:"steps"`
	Finished  time.Time    `json:"finished"`
}

func artifactTeardownCommand(args []string, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("artifact teardown", flag.ContinueOnError)
	fs.SetOutput(stderr)
	keep := fs.Bool("keep-session", false, "leave the recorded shells alive")
	asJSON := fs.Bool("json", false, "print the teardown report as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: follow artifact teardown [--json] [--keep-session] ATTEMPT_DIR")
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
	code, err := teardownAttempt(ctx, self, dir, *keep, *asJSON, out, stderr)
	if err != nil {
		return err
	}
	if code == exitPassed {
		return nil
	}
	return commandExit(code)
}

// teardownAttempt runs a handed-off environment's deferred cleanup under the
// still-live recording, then stops it. The environment report stays immutable;
// the outcome goes to teardown.json.
func teardownAttempt(ctx context.Context, self, dir string, keep, asJSON bool, out, stderr io.Writer) (int, error) {
	var state attemptState
	if err := readJSON(filepath.Join(dir, "run.json"), &state); err != nil {
		return 0, fmt.Errorf("not an attempt directory: %w", err)
	}
	if !state.HandedOff {
		fmt.Fprintln(stderr, "this attempt has no handed-off environment to tear down")
		return exitBlocked, nil
	}
	var report artifactRunReport
	if err := readJSON(filepath.Join(dir, "report.json"), &report); err != nil {
		return 0, err
	}
	_, art, _, err := loadArtifact(filepath.Join(state.Snapshot, filepath.Base(state.Manifest)))
	if err != nil || art == nil {
		return 0, fmt.Errorf("snapshot manifest unusable: %v", err)
	}
	envArt, err := loadEnvironmentForAttempt(&state)
	if err != nil {
		return 0, err
	}
	r := &attemptRunner{ctx: ctx, self: self, art: art, dir: dir, state: &state, report: &report, stderr: stderr, envArt: envArt}
	r.vars = placeholderValues(&state)
	r.envVars = environmentValues(&state, r.vars)
	status := "completed"
	var steps []stepRecord
	for _, step := range art.Cleanup.Steps {
		rec := r.runStepCtx(context.Background(), "cleanup", step)
		steps = append(steps, rec)
		if rec.Status != "pass" {
			status = "failed"
		}
	}
	if envArt != nil {
		before := len(state.Steps)
		if !r.runEnvironmentCleanup() {
			status = "failed"
		}
		steps = append(steps, state.Steps[before:]...)
	}
	r.stopRecording()
	state.HandedOff = false
	_ = atomicJSON(filepath.Join(dir, "run.json"), &state)
	result := teardownReport{AttemptID: state.AttemptID, Status: status, Steps: steps, Finished: time.Now().UTC()}
	if err := atomicJSON(filepath.Join(dir, "teardown.json"), &result); err != nil {
		return 0, err
	}
	r.teardown(keep)
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(&result)
	} else {
		fmt.Fprintf(out, "Teardown of %s: %s (%d cleanup steps)\n", state.AttemptID, status, len(steps))
	}
	if status != "completed" {
		return exitFailed, nil
	}
	return exitPassed, nil
}
