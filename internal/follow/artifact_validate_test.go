package follow

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func v1Base() map[string]any {
	return map[string]any{
		"format": artifactFormatV1, "id": "t.one", "title": "t", "purpose": "p",
		"provenance":    map[string]any{"kind": "authored", "sources": []any{}},
		"files":         []any{"a.py", "logs.json"},
		"repositories":  []any{},
		"inputs":        []any{map[string]any{"id": "name", "type": "string", "default": "x", "description": "d"}, map[string]any{"id": "flag", "type": "boolean", "default": false, "description": "d"}},
		"prerequisites": []any{"p"},
		"shells":        []any{map[string]any{"name": "app", "cwd": "{{snapshot}}"}},
		"network":       []any{map[string]any{"id": "web", "capture": "explicit"}},
		"procedure": []any{
			map[string]any{"id": "svc", "intent": "i", "kind": "service", "shell": "app", "timeout_seconds": 5, "argv": []any{"python3", "a.py", "{{input.name}}", "{{attempt.dir}}/w", "{{network.web.ready}}"},
				"argv_if": []any{map[string]any{"input": "flag", "equals": true, "argv": []any{"--f"}}}},
			map[string]any{"id": "run", "intent": "i", "kind": "command", "shell": "app", "timeout_seconds": 5, "argv": []any{"echo", "hi"}},
		},
		"expectations": []any{map[string]any{"id": "e1", "asserts": "a", "expect": "e", "evidence": []any{"x"}, "on_failure": "f",
			"check": map[string]any{"type": "output", "step": "run", "contains": "hi"}}},
		"cleanup": map[string]any{"scope": "s", "timeout_seconds": 5, "steps": []any{
			map[string]any{"id": "stop", "intent": "i", "kind": "await", "step": "svc", "expect_exit": 0, "timeout_seconds": 5}}},
		"limits": []any{"l"},
	}
}

func writeArtifact(t *testing.T, dir string, m map[string]any) string {
	t.Helper()
	for _, f := range []string{"a.py", "logs.json"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "artifact.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func wantInvalid(t *testing.T, mutate func(m map[string]any), contains string) {
	t.Helper()
	m := v1Base()
	mutate(m)
	_, err := validateArtifactFile(writeArtifact(t, t.TempDir(), m))
	if err == nil {
		t.Fatalf("expected invalid manifest containing %q", contains)
	}
	if !strings.Contains(err.Error(), contains) {
		t.Fatalf("error %q does not contain %q", err, contains)
	}
}

func TestArtifactV1ValidAndSummary(t *testing.T) {
	m := v1Base()
	m["expectations"] = append(m["expectations"].([]any), map[string]any{"id": "e2", "asserts": "a", "expect": "e", "evidence": []any{"x"}, "on_failure": "f"})
	r, err := validateArtifactFile(writeArtifact(t, t.TempDir(), m))
	if err != nil {
		t.Fatal(err)
	}
	if !r.Runnable || len(r.Checked) != 1 || len(r.NeedsAgent) != 1 || r.NeedsAgent[0] != "e2" || r.Steps != 3 {
		t.Fatalf("unexpected summary %+v", r)
	}
}

func TestArtifactV1Rejections(t *testing.T) {
	cases := map[string]struct {
		mutate   func(m map[string]any)
		contains string
	}{
		"unknown placeholder": {func(m map[string]any) {
			m["procedure"].([]any)[1].(map[string]any)["argv"] = []any{"echo", "{{input.nope}}"}
		}, "unknown placeholder"},
		"malformed placeholder": {func(m map[string]any) {
			m["procedure"].([]any)[1].(map[string]any)["argv"] = []any{"echo", "{{attempt.dir"}
		}, "malformed placeholder"},
		"undeclared shell": {func(m map[string]any) {
			m["procedure"].([]any)[1].(map[string]any)["shell"] = "ghost"
		}, "not declared"},
		"duplicate step": {func(m map[string]any) {
			m["procedure"].([]any)[1].(map[string]any)["id"] = "svc"
		}, "duplicate IDs in steps"},
		"await must target earlier service": {func(m map[string]any) {
			m["cleanup"].(map[string]any)["steps"].([]any)[0].(map[string]any)["step"] = "run"
		}, "earlier service step"},
		"service in cleanup": {func(m map[string]any) {
			m["cleanup"].(map[string]any)["steps"] = []any{map[string]any{"id": "s2", "intent": "i", "kind": "service", "shell": "app", "timeout_seconds": 5, "argv": []any{"x"}}}
		}, "service steps belong in procedure"},
		"check references unknown step": {func(m map[string]any) {
			m["expectations"].([]any)[0].(map[string]any)["check"] = map[string]any{"type": "exit_status", "step": "ghost", "equals": 0}
		}, "not declared"},
		"output needs one mode": {func(m map[string]any) {
			m["expectations"].([]any)[0].(map[string]any)["check"] = map[string]any{"type": "output", "step": "run", "contains": "a", "regex": "b"}
		}, "exactly one of"},
		"bad regex": {func(m map[string]any) {
			m["expectations"].([]any)[0].(map[string]any)["check"] = map[string]any{"type": "output", "step": "run", "regex": "("}
		}, "regex"},
		"network source undeclared": {func(m map[string]any) {
			m["expectations"].([]any)[0].(map[string]any)["check"] = map[string]any{"type": "network", "source": "x", "method": "GET", "path": "/", "status": 200}
		}, "not a declared network source"},
		"logs_same undeclared file": {func(m map[string]any) {
			m["expectations"].([]any)[0].(map[string]any)["check"] = map[string]any{"type": "logs_same", "artifact": "other.json"}
		}, "declared file"},
		"unknown check type": {func(m map[string]any) {
			m["expectations"].([]any)[0].(map[string]any)["check"] = map[string]any{"type": "magic"}
		}, "is not one of"},
		"input default type": {func(m map[string]any) {
			m["inputs"].([]any)[1].(map[string]any)["default"] = "no"
		}, "input default does not match"},
		"argv_if type": {func(m map[string]any) {
			m["procedure"].([]any)[0].(map[string]any)["argv_if"] = []any{map[string]any{"input": "flag", "equals": "yes", "argv": []any{"--f"}}}
		}, "argv_if"},
		"duplicate shell": {func(m map[string]any) {
			m["shells"] = append(m["shells"].([]any), map[string]any{"name": "app"})
		}, "duplicate IDs in shells"},
		"reserved shell name": {func(m map[string]any) {
			m["shells"] = append(m["shells"].([]any), map[string]any{"name": "main"})
		}, "session's own shell"},
		"checkpoint needs instructions": {func(m map[string]any) {
			m["procedure"] = append(m["procedure"].([]any), map[string]any{"id": "gate", "intent": "i", "kind": "checkpoint"})
		}, "needs instructions"},
		"checkpoint in cleanup": {func(m map[string]any) {
			m["cleanup"].(map[string]any)["steps"] = []any{map[string]any{"id": "gate", "intent": "i", "kind": "checkpoint", "instructions": "x"}}
		}, "belong in procedure"},
		"environment needs provides": {func(m map[string]any) { m["kind"] = "environment" }, "needs provides"},
		"provides on scenario": {func(m map[string]any) {
			m["provides"] = []any{map[string]any{"id": "x", "shell": "app", "description": "d", "ready": "e1"}}
		}, "only allowed on environments"},
		"unknown field":         {func(m map[string]any) { m["surprise"] = 1 }, "unknown field"},
		"missing declared file": {func(m map[string]any) { m["files"] = []any{"a.py", "logs.json", "gone.py"} }, "gone.py"},
		"escaping path":         {func(m map[string]any) { m["files"] = []any{"../a.py"} }, "normalized relative POSIX"},
		"non-normalized path":   {func(m map[string]any) { m["files"] = []any{"./a.py"} }, "normalized relative POSIX"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			wantInvalid(t, c.mutate, c.contains)
		})
	}
}

func TestArtifactStrictJSON(t *testing.T) {
	dir := t.TempDir()
	path := writeArtifact(t, dir, v1Base())
	data, _ := os.ReadFile(path)
	dup := strings.Replace(string(data), `"id":"t.one"`, `"id":"t.one","id":"t.two"`, 1)
	os.WriteFile(path, []byte(dup), 0o600)
	if _, err := validateArtifactFile(path); err == nil || !strings.Contains(err.Error(), "duplicate JSON object key") {
		t.Fatalf("duplicate key accepted: %v", err)
	}
	os.WriteFile(path, append(data, []byte(" {}")...), 0o600)
	if _, err := validateArtifactFile(path); err == nil {
		t.Fatal("trailing data accepted")
	}
	os.WriteFile(path, []byte(strings.Repeat(" ", maxManifestBytes+1)), 0o600)
	if _, err := validateArtifactFile(path); err == nil {
		t.Fatal("oversized manifest accepted")
	}
}

func TestArtifactFilesRejectSymlinksAndSelf(t *testing.T) {
	dir := t.TempDir()
	path := writeArtifact(t, dir, v1Base())
	os.Remove(filepath.Join(dir, "a.py"))
	os.Symlink(filepath.Join(dir, "logs.json"), filepath.Join(dir, "a.py"))
	if _, err := validateArtifactFile(path); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink accepted: %v", err)
	}
	m := v1Base()
	m["files"] = []any{"artifact.json"}
	if _, err := validateArtifactFile(writeArtifact(t, t.TempDir(), m)); err == nil {
		t.Fatal("manifest listed as its own dependency")
	}
}

func v0Base(kind string) map[string]any {
	m := map[string]any{
		"format": artifactFormatV0, "id": "t.v0", "title": "t", "purpose": "p",
		"provenance": map[string]any{"kind": "authored", "sources": []any{}},
		"files":      []any{"a.py"}, "repositories": []any{},
		"inputs":        []any{map[string]any{"id": "n", "type": "string", "default": "x", "description": "d"}},
		"prerequisites": []any{"p"},
		"procedure":     []any{map[string]any{"id": "s", "intent": "i", "instructions": "x", "timeout_seconds": 5}},
		"expectations":  []any{map[string]any{"id": "e", "asserts": "a", "expect": "e", "evidence": []any{"x"}, "on_failure": "f"}},
		"cleanup":       map[string]any{"scope": "s", "instructions": "i", "timeout_seconds": 5},
		"limits":        []any{"l"},
	}
	if kind == "environment" {
		m["kind"] = "environment"
		m["provides"] = []any{map[string]any{"id": "svc", "shell": "svc", "description": "d", "ready": "e"}}
	}
	return m
}

func TestArtifactV0Environment(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.py"), []byte("x"), 0o600)
	write := func(name string, m map[string]any) string {
		data, _ := json.Marshal(m)
		p := filepath.Join(dir, name)
		os.WriteFile(p, data, 0o600)
		return p
	}
	write("env.json", v0Base("environment"))
	scenario := v0Base("scenario")
	scenario["environment"] = map[string]any{"path": "env.json", "inputs": map[string]any{"n": map[string]any{"from_input": "n"}}}
	if _, err := validateArtifactFile(write("s.json", scenario)); err != nil {
		t.Fatalf("valid environment reference rejected: %v", err)
	}
	scenario["environment"] = map[string]any{"path": "env.json", "inputs": map[string]any{"ghost": "x"}}
	if _, err := validateArtifactFile(write("s.json", scenario)); err == nil || !strings.Contains(err.Error(), "not an environment input") {
		t.Fatalf("unknown binding accepted: %v", err)
	}
	scenario["environment"] = map[string]any{"path": "env.json", "inputs": map[string]any{"n": 5}}
	if _, err := validateArtifactFile(write("s.json", scenario)); err == nil {
		t.Fatal("wrong binding type accepted")
	}
	scenario["environment"] = map[string]any{"path": "/abs/env.json", "inputs": map[string]any{}}
	if _, err := validateArtifactFile(write("s.json", scenario)); err == nil {
		t.Fatal("absolute environment path accepted")
	}
	bad := v0Base("environment")
	bad["provides"].([]any)[0].(map[string]any)["ready"] = "ghost"
	if _, err := validateArtifactFile(write("bad.json", bad)); err == nil || !strings.Contains(err.Error(), "ready must name") {
		t.Fatalf("bad ready accepted: %v", err)
	}
	notEnv := v0Base("scenario")
	write("plain.json", notEnv)
	scenario["environment"] = map[string]any{"path": "plain.json", "inputs": map[string]any{}}
	if _, err := validateArtifactFile(write("s.json", scenario)); err == nil {
		t.Fatal("non-environment reference accepted")
	}
}
