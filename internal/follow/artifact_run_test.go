package follow

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func runnerManifest(t *testing.T, mutate func(m map[string]any)) (string, *artifactV1) {
	t.Helper()
	dir := t.TempDir()
	m := map[string]any{
		"format": artifactFormatV1, "id": "t.runner", "title": "t", "purpose": "p",
		"provenance": map[string]any{"kind": "authored", "sources": []any{}},
		"files":      []any{}, "repositories": []any{},
		"inputs": []any{
			map[string]any{"id": "word", "type": "string", "default": "alpha", "description": "d"},
			map[string]any{"id": "loud", "type": "boolean", "default": false, "description": "d"},
		},
		"prerequisites": []any{"sh"},
		"shells":        []any{map[string]any{"name": "app"}, map[string]any{"name": "checks"}},
		"procedure": []any{
			map[string]any{"id": "svc", "intent": "i", "kind": "service", "shell": "app", "timeout_seconds": 5,
				"argv": []any{"sh", "-c", "sleep 1; exit 0"}},
			map[string]any{"id": "emit", "intent": "i", "kind": "command", "shell": "checks", "timeout_seconds": 20,
				"argv":    []any{"sh", "-c", `printf '{"word":"%s","n":2,"rows":[{"k":"a"}]}\n' "$0"`, "{{input.word}}"},
				"argv_if": []any{map[string]any{"input": "loud", "equals": true, "argv": []any{"extra"}}}},
			map[string]any{"id": "fails", "intent": "i", "kind": "command", "shell": "checks", "timeout_seconds": 20, "expect_exit": 3,
				"argv": []any{"sh", "-c", "echo boom; exit 3"}},
		},
		"expectations": []any{
			map[string]any{"id": "json", "asserts": "a", "expect": "e", "evidence": []any{"x"}, "on_failure": "f",
				"check": map[string]any{"type": "output", "step": "emit", "json": []any{
					map[string]any{"path": "word", "equals": "{{input.word}}"}, map[string]any{"path": "n", "equals": 2}, map[string]any{"path": "rows.0.k", "equals": "a"}}}},
			map[string]any{"id": "exit", "asserts": "a", "expect": "e", "evidence": []any{"x"}, "on_failure": "f",
				"check": map[string]any{"type": "all", "checks": []any{
					map[string]any{"type": "exit_status", "step": "fails", "equals": 3},
					map[string]any{"type": "output", "step": "fails", "contains": "boom"}}}},
		},
		"cleanup": map[string]any{"scope": "s", "timeout_seconds": 10, "steps": []any{
			map[string]any{"id": "svc-done", "intent": "i", "kind": "await", "step": "svc", "expect_exit": 0, "timeout_seconds": 10}}},
		"limits": []any{"l"},
	}
	if mutate != nil {
		mutate(m)
	}
	data, _ := json.Marshal(m)
	path := filepath.Join(dir, "artifact.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	_, art, _, err := loadArtifact(path)
	if err != nil || art == nil {
		t.Fatalf("manifest: %v", err)
	}
	if _, err := validateArtifactFile(path); err != nil {
		t.Fatalf("manifest invalid: %v", err)
	}
	return path, art
}

func runnerSetup(t *testing.T) {
	t.Helper()
	t.Setenv("FOLLOW_DATA_DIR", filepath.Join(t.TempDir(), "evidence"))
	t.Setenv("FOLLOW_ARTIFACT_RUNS", filepath.Join(t.TempDir(), "runs"))
}

func attempt(t *testing.T, ctx context.Context, path string, art *artifactV1, overrides ...string) (int, artifactRunReport) {
	t.Helper()
	inputs, err := bindInputs(art, overrides)
	if err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	code, err := executeAttempt(ctx, testBinary, path, art, inputs, "", false, true, false, &out, &stderr)
	if err != nil {
		t.Fatalf("attempt: %v\n%s", err, stderr.String())
	}
	var report artifactRunReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("report JSON: %v\n%s", err, out.String())
	}
	return code, report
}

func TestRunnerPassesAndEvalReproduces(t *testing.T) {
	runnerSetup(t)
	path, art := runnerManifest(t, nil)
	code, report := attempt(t, context.Background(), path, art)
	if code != exitPassed || report.Verdict != "passed" {
		t.Fatalf("code %d verdict %s: %v %+v", code, report.Verdict, report.Deviations, report.Expectations)
	}
	if report.Cleanup.Status != "completed" || report.ProcedureStatus != "followed" || report.Capture.Integrity != "verified" {
		t.Fatalf("unexpected lifecycle: %+v %+v", report.Cleanup, report.Capture)
	}
	for _, e := range report.Expectations {
		if e.Status != "pass" || len(e.Evidence) == 0 || e.Evidence[0].SHA256 == "" {
			t.Fatalf("expectation %s lacks pass or evidence: %+v", e.ID, e)
		}
	}
	// A report header exists before and the finished report after the run.
	dir := filepath.Dir(report.Artifact.Snapshot)
	var disk artifactRunReport
	if err := readJSON(filepath.Join(dir, "report.json"), &disk); err != nil || disk.Verdict != "passed" || disk.FinishedAt == nil {
		t.Fatalf("report on disk: %v %+v", err, disk.Verdict)
	}
	// Offline evaluation over the retained evidence must agree.
	var out, stderr bytes.Buffer
	if err := artifactEvalCommand([]string{"--json", dir}, &out, &stderr); err != nil {
		t.Fatalf("eval: %v %s", err, stderr.String())
	}
	var evaluated artifactRunReport
	if err := json.Unmarshal(out.Bytes(), &evaluated); err != nil || evaluated.Verdict != "passed" || evaluated.Executor != "runner-eval" {
		t.Fatalf("eval report: %v %+v", err, evaluated.Verdict)
	}
}

func TestRunnerFailureSkipsLaterStepsButCleansUp(t *testing.T) {
	runnerSetup(t)
	path, art := runnerManifest(t, func(m map[string]any) {
		proc := m["procedure"].([]any)
		proc[1].(map[string]any)["argv"] = []any{"sh", "-c", "exit 9"}
	})
	code, report := attempt(t, context.Background(), path, art)
	if code != exitFailed || report.Verdict != "failed" || report.ProcedureStatus != "deviated" {
		t.Fatalf("code %d verdict %s procedure %s", code, report.Verdict, report.ProcedureStatus)
	}
	status := map[string]string{}
	for _, s := range report.Steps {
		status[s.ID] = s.Status
	}
	if status["emit"] != "fail" || status["fails"] != "skip" || status["svc-done"] != "pass" {
		t.Fatalf("steps: %v", status)
	}
	for _, e := range report.Expectations {
		if e.ID == "json" && e.Status != "unknown" {
			t.Fatalf("a failed observation must be unknown, got %s: %s", e.Status, e.Reason)
		}
	}
}

func TestRunnerDecidedFailureAndNeedsAgent(t *testing.T) {
	runnerSetup(t)
	path, art := runnerManifest(t, func(m map[string]any) {
		m["expectations"] = append(m["expectations"].([]any), map[string]any{"id": "human", "asserts": "a", "expect": "e", "evidence": []any{"x"}, "on_failure": "f"})
	})
	code, report := attempt(t, context.Background(), path, art)
	if code != exitNeedsAgent || report.Verdict != "unknown" || len(report.Needs) != 1 || report.Needs[0] != "human" {
		t.Fatalf("code %d verdict %s needs %v", code, report.Verdict, report.Needs)
	}
	// An input that breaks a decided check is a decided failure, not unknown.
	path, art = runnerManifest(t, func(m map[string]any) {
		m["expectations"].([]any)[0].(map[string]any)["check"].(map[string]any)["json"].([]any)[1].(map[string]any)["equals"] = 99
	})
	code, report = attempt(t, context.Background(), path, art)
	if code != exitFailed || report.Expectations[0].Status != "fail" || !strings.Contains(report.Expectations[0].Reason, "n is 2, expected 99") {
		t.Fatalf("code %d %+v", code, report.Expectations[0])
	}
}

func TestRunnerBindsInputsAndRejectsUndeclared(t *testing.T) {
	runnerSetup(t)
	path, art := runnerManifest(t, nil)
	code, report := attempt(t, context.Background(), path, art, "word=omega")
	if code != exitPassed || report.Inputs["word"] != "omega" {
		t.Fatalf("code %d inputs %v", code, report.Inputs)
	}
	if _, err := bindInputs(art, []string{"ghost=1"}); err == nil {
		t.Fatal("undeclared input accepted")
	}
	if _, err := bindInputs(art, []string{"loud=maybe"}); err == nil {
		t.Fatal("bad boolean accepted")
	}
}

func TestRunnerBlockedSetupIsNotAFailure(t *testing.T) {
	runnerSetup(t)
	path, art := runnerManifest(t, func(m map[string]any) {
		m["shells"].([]any)[0].(map[string]any)["cwd"] = "/nonexistent/dir/for/follow"
	})
	code, report := attempt(t, context.Background(), path, art)
	if code != exitBlocked || report.Execution != "blocked" || report.Verdict != "unknown" {
		t.Fatalf("code %d execution %s verdict %s deviations %v", code, report.Execution, report.Verdict, report.Deviations)
	}
	for _, e := range report.Expectations {
		if e.Status != "unknown" {
			t.Fatalf("blocked run decided %s as %s", e.ID, e.Status)
		}
	}
}

func TestRunnerInterruptionStillCleansUp(t *testing.T) {
	runnerSetup(t)
	path, art := runnerManifest(t, func(m map[string]any) {
		m["procedure"].([]any)[1].(map[string]any)["argv"] = []any{"sh", "-c", "sleep 8; echo '{}'"}
	})
	ctx, cancel := context.WithCancel(context.Background())
	runs := os.Getenv("FOLLOW_ARTIFACT_RUNS")
	go func() {
		// Interrupt once the long step has started, not during setup.
		for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			matches, _ := filepath.Glob(filepath.Join(runs, "*", "run.json"))
			for _, m := range matches {
				if data, err := os.ReadFile(m); err == nil && bytes.Contains(data, []byte(`"id": "svc"`)) {
					time.Sleep(500 * time.Millisecond)
					cancel()
					return
				}
			}
		}
		cancel()
	}()
	code, report := attempt(t, ctx, path, art)
	if code != exitInterrupted || report.Verdict != "interrupted" || report.Execution != "interrupted" {
		t.Fatalf("code %d verdict %s execution %s", code, report.Verdict, report.Execution)
	}
	if report.Cleanup.Status != "completed" {
		t.Fatalf("cleanup did not run after interruption: %+v", report.Cleanup)
	}
}

// Evaluator edge cases over fabricated evidence.

func fabricatedEvaluator(t *testing.T, requestID string, events []string, output string) (*evaluator, *stepRecord) {
	t.Helper()
	session := t.TempDir()
	shell := filepath.Join(session, "shells", "sh1")
	if err := os.MkdirAll(shell, 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(shell, "events.jsonl"), []byte(strings.Join(events, "\n")+"\n"), 0o600)
	os.WriteFile(filepath.Join(shell, "output.bin"), []byte(output), 0o600)
	zero := 0
	state := &attemptState{SessionDir: session, Stopped: true, Inputs: map[string]any{},
		Steps: []stepRecord{{ID: "obs", Phase: "procedure", Kind: "command", Shell: "checks", ShellID: "sh1", RequestID: requestID, State: "returned", ExitStatus: &zero, ExpectExit: &zero, Status: "pass"}}}
	ev := &evaluator{ctx: context.Background(), state: state, vars: placeholderValues(state), hashes: map[string]string{}, shell: map[string]string{"sh1": ""}}
	return ev, &state.Steps[0]
}

func commandEvents(request string, outputs ...[2]int) []string {
	lines := []string{`{"schema":1,"seq":1,"kind":"command-start","command":{"request_id":"` + request + `"}}`}
	for i, o := range outputs {
		lines = append(lines, `{"schema":1,"seq":`+string(rune('2'+i))+`,"kind":"output","offset":`+itoa(o[0])+`,"length":`+itoa(o[1])+`}`)
	}
	return append(lines, `{"schema":1,"seq":9,"kind":"command-return","command":{"request_id":"`+request+`"}}`)
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

func TestEvaluatorOutputAttributionAndBounds(t *testing.T) {
	// Another command's output must not leak into this command's window.
	other := `{"schema":1,"seq":0,"kind":"command-start","command":{"request_id":"other"}}`
	otherOut := `{"schema":1,"seq":0,"kind":"output","offset":0,"length":6}`
	otherRet := `{"schema":1,"seq":0,"kind":"command-return","command":{"request_id":"other"}}`
	events := append([]string{other, otherOut, otherRet}, commandEvents("mine", [2]int{6, 9})...)
	ev, _ := fabricatedEvaluator(t, "mine", events, "SECRET"+`{"a":1}`+"\r\n")
	c := &artifactCheck{Type: "output", Step: "obs", JSON: []artifactAssert{{Path: "a", Equals: json.Number("1")}}}
	if r := ev.run(c); r.Status != "pass" {
		t.Fatalf("attribution: %+v", r)
	}
	c = &artifactCheck{Type: "output", Step: "obs", Contains: "SECRET"}
	if r := ev.run(c); r.Status != "fail" {
		t.Fatalf("other command's output leaked into this window: %+v", r)
	}
}

func TestEvaluatorUnknownCases(t *testing.T) {
	ev, rec := fabricatedEvaluator(t, "r", commandEvents("r", [2]int{0, 5}), "hello")
	contains := &artifactCheck{Type: "output", Step: "obs", Contains: "hello"}
	if r := ev.run(contains); r.Status != "pass" {
		t.Fatalf("baseline: %+v", r)
	}
	// Failed observation command.
	bad := 1
	rec.ExitStatus = &bad
	if r := ev.run(contains); r.Status != "unknown" || !strings.Contains(r.Reason, "failed") {
		t.Fatalf("failed observation: %+v", r)
	}
	rec.ExitStatus = new(int)
	// Unverified shell evidence.
	ev.shell["sh1"] = "integrity failed"
	if r := ev.run(contains); r.Status != "unknown" {
		t.Fatalf("unverified evidence: %+v", r)
	}
	ev.shell["sh1"] = ""
	// Step skipped.
	rec.Status = "skip"
	if r := ev.run(contains); r.Status != "unknown" {
		t.Fatalf("skipped step: %+v", r)
	}
	rec.Status = "pass"
	// No JSON line, then a missing path (decided fail, not unknown).
	js := &artifactCheck{Type: "output", Step: "obs", JSON: []artifactAssert{{Path: "x", Exists: boolPtr(true)}}}
	if r := ev.run(js); r.Status != "unknown" {
		t.Fatalf("no JSON: %+v", r)
	}
	ev2, _ := fabricatedEvaluator(t, "r", commandEvents("r", [2]int{0, 7}), `{"y":1}`)
	if r := ev2.run(js); r.Status != "fail" {
		t.Fatalf("missing path: %+v", r)
	}
	// Output bound.
	big := strings.Repeat("x", maxCheckOutput+10)
	ev3, _ := fabricatedEvaluator(t, "r", commandEvents("r", [2]int{0, len(big)}), big)
	if r := ev3.run(contains); r.Status != "unknown" || !strings.Contains(r.Reason, "bound") {
		t.Fatalf("truncation: %+v", r)
	}
	// Unstopped recording cannot support log comparison.
	ev.state.Stopped = false
	if r := ev.run(&artifactCheck{Type: "logs_same", Artifact: "logs.json"}); r.Status != "unknown" {
		t.Fatalf("logs on live recording: %+v", r)
	}
}

func boolPtr(b bool) *bool { return &b }

func TestEvaluatorNetworkEvidence(t *testing.T) {
	dir := t.TempDir()
	write := func(lines ...string) {
		os.WriteFile(filepath.Join(dir, "events.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	}
	b64 := func(s string) string { return strings.TrimRight(encodeBase64(s), "\n") }
	req := `{"seq":2,"kind":"request","id":"x1","method":"POST","url":"http://127.0.0.1:9/events"}`
	reqBody := `{"seq":3,"kind":"request-body","id":"x1","message":{"body_base64":"` + b64(`{"id":"e1"}`) + `"}}`
	resp := `{"seq":4,"kind":"response","id":"x1","status":202,"message":{"body_base64":"` + b64(`{"accepted":"e1"}`) + `"}}`
	end := `{"seq":5,"kind":"capture-ended"}`
	state := &attemptState{SessionDir: dir, Stopped: true, Inputs: map[string]any{"id": "e1"},
		Sources: map[string]networkSourceState{"web": {ID: "s1", Name: "web", Directory: dir}}}
	ev := &evaluator{ctx: context.Background(), state: state, vars: placeholderValues(state), hashes: map[string]string{}, shell: map[string]string{}}
	one := 1
	status := 202
	check := &artifactCheck{Type: "network", Source: "web", Method: "POST", Path: "/events", Status: &status, Count: &one,
		Request:  []artifactAssert{{Path: "id", Equals: "{{input.id}}"}},
		Response: []artifactAssert{{Path: "accepted", Equals: "{{input.id}}"}}}
	write(`{"seq":1,"kind":"capture-started"}`, req, reqBody, resp, end)
	if r := ev.run(check); r.Status != "pass" || len(r.Evidence) != 1 {
		t.Fatalf("matching exchange: %+v", r)
	}
	zero := 0
	wrongCount := *check
	wrongCount.Count = &zero
	if r := ev.run(&wrongCount); r.Status != "fail" {
		t.Fatalf("count mismatch: %+v", r)
	}
	wrongStatus := *check
	s500 := 500
	wrongStatus.Status = &s500
	if r := ev.run(&wrongStatus); r.Status != "fail" {
		t.Fatalf("status mismatch: %+v", r)
	}
	write(`{"seq":1,"kind":"capture-started"}`, req, reqBody, resp)
	if r := ev.run(check); r.Status != "unknown" {
		t.Fatalf("unfinalized capture must be unknown: %+v", r)
	}
	write(`{"seq":1,"kind":"capture-started"}`, `{"seq":2,"kind":"gap","error":"limit"}`, end)
	if r := ev.run(check); r.Status != "unknown" {
		t.Fatalf("a gap means absence cannot be proven: %+v", r)
	}
	write(`{"seq":1,"kind":"capture-started"}`, req, reqBody, end)
	if r := ev.run(check); r.Status != "unknown" {
		t.Fatalf("missing response must be unknown: %+v", r)
	}
}

func encodeBase64(s string) string {
	return base64.StdEncoding.EncodeToString([]byte(s))
}

func TestEvaluatorStripsTerminalColor(t *testing.T) {
	colored := "\x1b[1;39m{\x1b[0m\x1b[34;1m\"a\"\x1b[0m\x1b[1;39m:\x1b[0m\x1b[0;39m1\x1b[0m\x1b[1;39m}\x1b[0m\r\n"
	ev, _ := fabricatedEvaluator(t, "r", commandEvents("r", [2]int{0, len(colored)}), colored)
	c := &artifactCheck{Type: "output", Step: "obs", JSON: []artifactAssert{{Path: "a", Equals: json.Number("1")}}}
	if r := ev.run(c); r.Status != "pass" {
		t.Fatalf("colored JSON not normalized: %+v", r)
	}
}

func TestRunnerCheckpointPausesAndResumes(t *testing.T) {
	runnerSetup(t)
	path, art := runnerManifest(t, func(m map[string]any) {
		proc := m["procedure"].([]any)
		gate := map[string]any{"id": "human-gate", "intent": "i", "kind": "checkpoint", "instructions": "Open the admin page and approve the order."}
		m["procedure"] = []any{proc[0], gate, proc[1], proc[2]}
	})
	code, report := attempt(t, context.Background(), path, art)
	if code != exitInterrupted || report.Execution != "awaiting_human" || report.Verdict != "" {
		t.Fatalf("code %d execution %s verdict %q", code, report.Execution, report.Verdict)
	}
	for _, s := range report.Steps {
		if s.ID == "emit" {
			t.Fatal("a step after the checkpoint ran before the human confirmed")
		}
	}
	dir := filepath.Dir(report.Artifact.Snapshot)
	var out, stderr bytes.Buffer
	t.Cleanup(func() { _, _ = cli(os.Getenv("FOLLOW_DATA_DIR"), "terminate", report.Sessions[0].ID) })
	code, err := resumeAttempt(context.Background(), testBinary, dir, false, true, &out, &stderr)
	if err != nil || code != exitPassed {
		t.Fatalf("resume: code %d err %v %s", code, err, stderr.String())
	}
	var final artifactRunReport
	if err := json.Unmarshal(out.Bytes(), &final); err != nil || final.Verdict != "passed" {
		t.Fatalf("final report: %v %+v", err, final.Verdict)
	}
	gateStatus := ""
	for _, s := range final.Steps {
		if s.ID == "human-gate" {
			gateStatus = s.Status
		}
	}
	if gateStatus != "pass" {
		t.Fatalf("checkpoint status %q", gateStatus)
	}
	// A completed attempt cannot be resumed again.
	if code, _ := resumeAttempt(context.Background(), testBinary, dir, false, true, &out, &stderr); code != exitBlocked {
		t.Fatalf("second resume code %d", code)
	}
}

// Environments.

func envManifest(t *testing.T, dir string, mutate func(m map[string]any)) string {
	t.Helper()
	m := map[string]any{
		"format": artifactFormatV1, "id": "t.env", "title": "t", "purpose": "p", "kind": "environment",
		"provenance": map[string]any{"kind": "authored", "sources": []any{}},
		"files":      []any{}, "repositories": []any{},
		"inputs":        []any{map[string]any{"id": "token", "type": "string", "default": "envtoken", "description": "d"}},
		"prerequisites": []any{"sh"},
		"shells":        []any{map[string]any{"name": "svc"}},
		"procedure": []any{
			map[string]any{"id": "start", "intent": "i", "kind": "service", "shell": "svc", "timeout_seconds": 5,
				"argv": []any{"sh", "-c", "echo up-{{input.token}}; sleep 30"}},
			map[string]any{"id": "ready", "intent": "i", "kind": "command", "shell": "svc2", "timeout_seconds": 10,
				"argv": []any{"sh", "-c", "exit 0"}},
		},
		"provides": []any{map[string]any{"id": "svc", "shell": "svc", "description": "d", "ready": "svc-ready"}},
		"expectations": []any{map[string]any{"id": "svc-ready", "asserts": "a", "expect": "e", "evidence": []any{"x"}, "on_failure": "f",
			"check": map[string]any{"type": "exit_status", "step": "ready", "equals": 0}}},
		"cleanup": map[string]any{"scope": "s", "timeout_seconds": 10, "steps": []any{
			map[string]any{"id": "envdown", "intent": "i", "kind": "command", "shell": "svc2", "timeout_seconds": 10, "argv": []any{"sh", "-c", "echo down"}}}},
		"limits": []any{"l"},
	}
	m["shells"] = append(m["shells"].([]any), map[string]any{"name": "svc2"})
	if mutate != nil {
		mutate(m)
	}
	data, _ := json.Marshal(m)
	path := filepath.Join(dir, "env.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func scenarioWithEnv(t *testing.T, envMutate func(m map[string]any)) (string, *artifactV1) {
	t.Helper()
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "envs"), 0o700)
	os.MkdirAll(filepath.Join(root, "scn"), 0o700)
	envManifest(t, filepath.Join(root, "envs"), envMutate)
	m := map[string]any{
		"format": artifactFormatV1, "id": "t.scn", "title": "t", "purpose": "p",
		"provenance": map[string]any{"kind": "authored", "sources": []any{}},
		"files":      []any{}, "repositories": []any{},
		"inputs":        []any{map[string]any{"id": "who", "type": "string", "default": "scenario-who", "description": "d"}},
		"prerequisites": []any{"sh"},
		"environment":   map[string]any{"path": "../envs/env.json", "inputs": map[string]any{"token": map[string]any{"from_input": "who"}}},
		"shells":        []any{map[string]any{"name": "probe"}},
		"procedure": []any{
			map[string]any{"id": "use", "intent": "i", "kind": "command", "shell": "probe", "timeout_seconds": 10,
				"argv": []any{"sh", "-c", "echo using-{{input.who}}"}}},
		"expectations": []any{map[string]any{"id": "used", "asserts": "a", "expect": "e", "evidence": []any{"x"}, "on_failure": "f",
			"check": map[string]any{"type": "output", "step": "use", "contains": "using-scenario-who"}}},
		"cleanup": map[string]any{"scope": "s", "timeout_seconds": 10, "steps": []any{
			map[string]any{"id": "scndown", "intent": "i", "kind": "command", "shell": "probe", "timeout_seconds": 10, "argv": []any{"sh", "-c", "echo scn-down"}}}},
		"limits": []any{"l"},
	}
	data, _ := json.Marshal(m)
	path := filepath.Join(root, "scn", "artifact.json")
	os.WriteFile(path, data, 0o600)
	if _, err := validateArtifactFile(path); err != nil {
		t.Fatalf("scenario with environment invalid: %v", err)
	}
	_, art, _, err := loadArtifact(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, art
}

func TestRunnerScenarioWithEnvironmentPasses(t *testing.T) {
	runnerSetup(t)
	path, art := scenarioWithEnv(t, nil)
	code, report := attempt(t, context.Background(), path, art)
	if code != exitPassed || report.Verdict != "passed" {
		t.Fatalf("code %d verdict %s %v %+v", code, report.Verdict, report.Deviations, report.Expectations)
	}
	if report.Environment == nil || report.Environment.Verdict != "passed" || report.Environment.ArtifactID != "t.env" {
		t.Fatalf("environment verdict: %+v", report.Environment)
	}
	scopes := map[string]string{}
	for _, s := range report.Steps {
		scopes[s.ID] = s.Scope + "/" + s.Phase
	}
	if scopes["start"] != "environment/procedure" || scopes["envdown"] != "environment/cleanup" || scopes["use"] != "/procedure" || scopes["scndown"] != "/cleanup" {
		t.Fatalf("step scopes: %v", scopes)
	}
	if report.Artifact.Hashes["environment/env.json"] == "" {
		t.Fatalf("environment snapshot not hashed: %v", report.Artifact.Hashes)
	}
	// The scenario's input bound the environment's input.
	var found bool
	for _, s := range report.Steps {
		if s.ID == "start" && len(s.Argv) == 3 && strings.Contains(s.Argv[2], "up-scenario-who") {
			found = true
		}
	}
	if !found {
		t.Fatal("environment input binding from_input not applied")
	}
}

func TestRunnerBlockedWhenEnvironmentNotReady(t *testing.T) {
	runnerSetup(t)
	path, art := scenarioWithEnv(t, func(m map[string]any) {
		m["procedure"].([]any)[1].(map[string]any)["argv"] = []any{"sh", "-c", "exit 1"}
	})
	code, report := attempt(t, context.Background(), path, art)
	if code != exitBlocked || report.Execution != "blocked" || report.Verdict != "unknown" {
		t.Fatalf("code %d execution %s verdict %s", code, report.Execution, report.Verdict)
	}
	for _, s := range report.Steps {
		if s.ID == "use" && s.Status != "skip" {
			t.Fatalf("scenario step ran with a broken environment: %+v", s)
		}
		if s.ID == "scndown" {
			t.Fatal("scenario cleanup ran although the scenario never started")
		}
		if s.ID == "envdown" && s.Status != "pass" {
			t.Fatalf("environment cleanup must still run: %+v", s)
		}
	}
	if report.Expectations[0].Status != "unknown" {
		t.Fatalf("expectation %+v", report.Expectations[0])
	}
	// The saved report, which agents and eval read, must agree with stdout.
	var disk artifactRunReport
	if err := readJSON(filepath.Join(filepath.Dir(report.Artifact.Snapshot), "report.json"), &disk); err != nil || disk.Verdict != "unknown" || disk.Execution != "blocked" {
		t.Fatalf("report.json says verdict %q execution %q: %v", disk.Verdict, disk.Execution, err)
	}
	var out, stderr bytes.Buffer
	if err := artifactEvalCommand([]string{"--json", filepath.Dir(report.Artifact.Snapshot)}, &out, &stderr); err == nil || !strings.Contains(out.String(), `"verdict": "unknown"`) || !strings.Contains(out.String(), `"execution": "blocked"`) {
		t.Fatalf("eval of a blocked attempt must stay blocked/unknown: %v %s", err, out.String())
	}
}

func TestRunnerStandaloneEnvironmentHandoffAndTeardown(t *testing.T) {
	runnerSetup(t)
	dir := t.TempDir()
	path := envManifest(t, dir, nil)
	_, art, _, err := loadArtifact(path)
	if err != nil {
		t.Fatal(err)
	}
	code, report := attempt(t, context.Background(), path, art)
	if code != exitPassed || report.Execution != "handoff" || report.Verdict != "passed" || report.Cleanup.Status != "deferred" || report.Handoff == nil {
		t.Fatalf("code %d execution %s verdict %s cleanup %s handoff %v", code, report.Execution, report.Verdict, report.Cleanup.Status, report.Handoff)
	}
	if len(report.Handoff.DeferredCleanup) != 1 || report.Handoff.Session == "" || report.Capture.Integrity == "verified" {
		t.Fatalf("handoff content: %+v capture %+v", report.Handoff, report.Capture)
	}
	attemptDir := filepath.Dir(report.Artifact.Snapshot)
	// The session must still be live: the shell list works and nothing was stopped.
	if out, err := cli(os.Getenv("FOLLOW_DATA_DIR"), "shell", "list", "--json", report.Handoff.Session); err != nil {
		t.Fatalf("session not alive after handoff: %s", out)
	}
	var out, stderr bytes.Buffer
	code, err = teardownAttempt(context.Background(), testBinary, attemptDir, false, true, &out, &stderr)
	if err != nil || code != exitPassed {
		t.Fatalf("teardown: code %d err %v %s", code, err, stderr.String())
	}
	var td teardownReport
	if err := json.Unmarshal(out.Bytes(), &td); err != nil || td.Status != "completed" || len(td.Steps) != 1 {
		t.Fatalf("teardown report: %v %+v", err, td)
	}
	// The environment report itself stays unchanged and immutable.
	var disk artifactRunReport
	if err := readJSON(filepath.Join(attemptDir, "report.json"), &disk); err != nil || disk.Cleanup.Status != "deferred" {
		t.Fatalf("environment report was modified: %v %+v", err, disk.Cleanup)
	}
	if code, _ := teardownAttempt(context.Background(), testBinary, attemptDir, false, true, &out, &stderr); code != exitBlocked {
		t.Fatalf("second teardown code %d", code)
	}
}

func TestRunnerBrokenStandaloneEnvironmentIsNotHandedOff(t *testing.T) {
	runnerSetup(t)
	path := envManifest(t, t.TempDir(), func(m map[string]any) {
		m["procedure"].([]any)[1].(map[string]any)["argv"] = []any{"sh", "-c", "exit 1"}
	})
	_, art, _, _ := loadArtifact(path)
	code, report := attempt(t, context.Background(), path, art)
	if code == exitPassed || report.Handoff != nil || report.Execution == "handoff" || report.Cleanup.Status != "completed" {
		t.Fatalf("a broken environment was handed off: code %d %+v cleanup %s", code, report.Handoff, report.Cleanup.Status)
	}
}

func startAttempt(t *testing.T, path string, art *artifactV1) (int, artifactRunReport) {
	t.Helper()
	inputs, err := bindInputs(art, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	code, err := executeAttempt(context.Background(), testBinary, path, art, inputs, "", false, true, true, &out, &stderr)
	if err != nil {
		t.Fatalf("start: %v\n%s", err, stderr.String())
	}
	var report artifactRunReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("report JSON: %v\n%s", err, out.String())
	}
	return code, report
}

func TestStartHandsOverAScenarioEvenWithAFailingCheck(t *testing.T) {
	runnerSetup(t)
	// The "exit" expectation fails: the scenario reproduced something wrong.
	path, art := runnerManifest(t, func(m map[string]any) {
		m["expectations"].([]any)[1].(map[string]any)["check"] = map[string]any{"type": "exit_status", "step": "fails", "equals": 0}
	})
	code, report := startAttempt(t, path, art)
	if code != exitPassed || report.Execution != "handoff" || report.Verdict != "failed" || report.Cleanup.Status != "deferred" || report.Handoff == nil {
		t.Fatalf("code %d execution %s verdict %s cleanup %s handoff %v", code, report.Execution, report.Verdict, report.Cleanup.Status, report.Handoff)
	}
	attemptDir := filepath.Dir(report.Artifact.Snapshot)
	if out, err := cli(os.Getenv("FOLLOW_DATA_DIR"), "shell", "list", "--json", report.Handoff.Session); err != nil {
		t.Fatalf("session not alive after start: %s", out)
	}
	var state attemptState
	if err := readJSON(filepath.Join(attemptDir, "run.json"), &state); err != nil || !state.HandedOff || !state.Hold {
		t.Fatalf("run state: %v %+v", err, state)
	}
	var out, stderr bytes.Buffer
	code, err := teardownAttempt(context.Background(), testBinary, attemptDir, false, true, &out, &stderr)
	if err != nil || code != exitPassed {
		t.Fatalf("teardown: code %d err %v %s", code, err, stderr.String())
	}
	var td teardownReport
	if err := json.Unmarshal(out.Bytes(), &td); err != nil || td.Status != "completed" || len(td.Steps) != 1 {
		t.Fatalf("teardown report: %v %+v", err, td)
	}
}

func TestStartDoesNotHandOverAFailedProcedure(t *testing.T) {
	runnerSetup(t)
	path, art := runnerManifest(t, func(m map[string]any) {
		m["procedure"].([]any)[2].(map[string]any)["expect_exit"] = 0 // "fails" exits 3
	})
	code, report := startAttempt(t, path, art)
	if code == exitPassed || report.Execution == "handoff" || report.Handoff != nil || report.Cleanup.Status != "completed" {
		t.Fatalf("a failed procedure must clean up and stop: code %d execution %s cleanup %s", code, report.Execution, report.Cleanup.Status)
	}
}

func TestStartScenarioWithEnvironmentTearsDownBoth(t *testing.T) {
	runnerSetup(t)
	path, art := scenarioWithEnv(t, nil)
	code, report := startAttempt(t, path, art)
	if code != exitPassed || report.Execution != "handoff" || report.Handoff == nil {
		t.Fatalf("code %d execution %s handoff %v deviations %v", code, report.Execution, report.Handoff, report.Deviations)
	}
	if got := strings.Join(report.Handoff.DeferredCleanup, ","); got != "scndown,environment/envdown" {
		t.Fatalf("deferred cleanup %q", got)
	}
	attemptDir := filepath.Dir(report.Artifact.Snapshot)
	var out, stderr bytes.Buffer
	code, err := teardownAttempt(context.Background(), testBinary, attemptDir, false, true, &out, &stderr)
	if err != nil || code != exitPassed {
		t.Fatalf("teardown: code %d err %v %s", code, err, stderr.String())
	}
	var td teardownReport
	if err := json.Unmarshal(out.Bytes(), &td); err != nil || td.Status != "completed" || len(td.Steps) != 2 {
		t.Fatalf("teardown must run the scenario and the environment cleanup: %v %+v", err, td)
	}
}
