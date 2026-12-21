package follow

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestArtifactPlanPreviewsWithoutSideEffects(t *testing.T) {
	runnerSetup(t)
	path, _ := runnerManifest(t, nil)
	var out, errs bytes.Buffer
	if err := artifactPlanCommand([]string{"--input", "word=zulu", "--input", "loud=true", path}, &out, &errs); err != nil {
		t.Fatalf("plan: %v %s", err, errs.String())
	}
	text := out.String()
	for _, want := range []string{
		"word = zulu  (string, override)", "loud = true  (boolean, override)",
		"$ sh -c", "zulu extra", "expect exit 3", "start service", "wait for svc to finish",
		"decided by: all of: step fails exits 3 AND output of fails contains \"boom\"",
		"exit 0 (passed) or 1 (failed)",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("plan lacks %q:\n%s", want, text)
		}
	}
	if !strings.Contains(text, "JSON output of emit: word == zulu") && !strings.Contains(text, "JSON output of emit: word == {{input.word}}") {
		t.Fatalf("plan does not describe the JSON check:\n%s", text)
	}
	// A preview must not create runs or evidence.
	for _, dir := range []string{os.Getenv("FOLLOW_ARTIFACT_RUNS"), os.Getenv("FOLLOW_DATA_DIR")} {
		if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
			t.Fatalf("plan created state in %s", dir)
		}
	}
}

func TestArtifactPlanFlagsCheckpointsAndUncheckedExpectations(t *testing.T) {
	runnerSetup(t)
	path, _ := runnerManifest(t, func(m map[string]any) {
		steps := m["procedure"].([]any)
		m["procedure"] = append(steps, map[string]any{"id": "ask", "intent": "i", "kind": "checkpoint", "instructions": "approve the prompt", "timeout_seconds": 5})
		m["expectations"] = append(m["expectations"].([]any), map[string]any{"id": "judge", "asserts": "a", "expect": "e", "evidence": []any{"x"}, "on_failure": "f"})
	})
	var out, errs bytes.Buffer
	if err := artifactPlanCommand([]string{path}, &out, &errs); err != nil {
		t.Fatalf("plan: %v %s", err, errs.String())
	}
	text := out.String()
	for _, want := range []string{"PAUSE for a human: approve the prompt", "pauses at checkpoint \"ask\" and exits 4", "? judge", "report unknown for an agent: judge", "cannot be better than unknown"} {
		if !strings.Contains(text, want) {
			t.Fatalf("plan lacks %q:\n%s", want, text)
		}
	}
}

func TestArtifactPlanRejectsInvalidInputsAndV0(t *testing.T) {
	runnerSetup(t)
	path, _ := runnerManifest(t, nil)
	var out, errs bytes.Buffer
	err := artifactPlanCommand([]string{"--input", "nope=1", path}, &out, &errs)
	if code, ok := err.(commandExit); !ok || int(code) != exitBlocked {
		t.Fatalf("undeclared input should block, got %v", err)
	}
	bad := filepath.Join(t.TempDir(), "artifact.json")
	_ = os.WriteFile(bad, []byte(`{"format":"nope"}`), 0o600)
	if err := artifactPlanCommand([]string{bad}, &out, &errs); err == nil {
		t.Fatal("invalid manifest must not plan")
	}
}

func TestArtifactPlanStartDefersCleanup(t *testing.T) {
	runnerSetup(t)
	path, _ := runnerManifest(t, nil)
	var out, errs bytes.Buffer
	if err := artifactPlanCommand([]string{"--start", path}, &out, &errs); err != nil {
		t.Fatalf("plan: %v %s", err, errs.String())
	}
	for _, want := range []string{"as start", "`follow artifact start`", "Cleanup (deferred to teardown)", "handed over and the cleanup steps are deferred", "whatever its checks say"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("start plan lacks %q:\n%s", want, out.String())
		}
	}
}
