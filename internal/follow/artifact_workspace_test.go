package follow

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func workspaceHome(t *testing.T) {
	t.Helper()
	t.Setenv("FOLLOW_HOME", filepath.Join(t.TempDir(), "follow-home"))
	t.Setenv("FOLLOW_WORKSPACE", "")
}

func mustInit(t *testing.T, dir, name string) workspace {
	t.Helper()
	w, created, err := initWorkspace(dir, name)
	if err != nil || !created {
		t.Fatalf("init %s: created=%v %v", dir, created, err)
	}
	return w
}

// placeManifest writes m as dir/<sub>/<file> and returns the path.
func placeManifest(t *testing.T, dir, sub, file string, m map[string]any) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(m)
	p := filepath.Join(dir, sub, file)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestWorkspacePointerCoversNestedRepositories(t *testing.T) {
	workspaceHome(t)
	parent := t.TempDir()
	repo := filepath.Join(parent, "kb", "pkg")
	os.MkdirAll(filepath.Join(parent, "kb", ".git"), 0o700)
	os.MkdirAll(repo, 0o700)
	if _, err := currentWorkspace(repo, ""); err != errNoWorkspace {
		t.Fatalf("want errNoWorkspace before init, got %v", err)
	}
	w := mustInit(t, parent, "S Team")
	if w.Name != "s-team" || !strings.HasPrefix(w.Key, "s-team-") || len(w.Key) != len("s-team-")+8 {
		t.Fatalf("name/key: %+v", w)
	}
	for _, k := range workspaceKindDirs {
		if _, err := os.Stat(filepath.Join(w.Store, k)); err != nil {
			t.Fatalf("kind folder %s missing", k)
		}
	}
	// The pointer is found from inside a nested repository: lookup does not
	// stop at .git the way .follow.json does.
	got, err := currentWorkspace(repo, "")
	if err != nil || got.Key != w.Key || got.Origin != "pointer" {
		t.Fatalf("nested resolution: %+v %v", got, err)
	}
	// Init again is a no-op that reports the existing workspace.
	again, created, err := initWorkspace(parent, "other")
	if err != nil || created || again.Key != w.Key {
		t.Fatalf("re-init: %+v %v %v", again, created, err)
	}
	// FOLLOW_WORKSPACE and --workspace override the pointer, flag first.
	other := mustInit(t, t.TempDir(), "other")
	t.Setenv("FOLLOW_WORKSPACE", "other")
	if got, _ := currentWorkspace(repo, ""); got.Key != other.Key || got.Origin != "env" {
		t.Fatalf("env override: %+v", got)
	}
	if got, _ := currentWorkspace(repo, w.Key); got.Key != w.Key || got.Origin != "flag" {
		t.Fatalf("flag override: %+v", got)
	}
	all, _ := listWorkspaces()
	if len(all) != 2 {
		t.Fatalf("listWorkspaces: %+v", all)
	}
}

func TestWorkspaceIndexDraftsDuplicatesAndLookup(t *testing.T) {
	workspaceHome(t)
	w := mustInit(t, t.TempDir(), "s")
	m := v1Base()
	m["id"] = "a.one"
	placeManifest(t, w.Store, "scenarios/one", manifestName, m)
	m["id"] = "a.two"
	placeManifest(t, w.Store, "scenarios/two", draftManifestName, m)
	m["id"] = "a.dup"
	placeManifest(t, w.Store, "scenarios/dup1", manifestName, m)
	placeManifest(t, w.Store, "envs/dup2", draftManifestName, m)
	entries, err := indexWorkspace(w)
	if err != nil {
		t.Fatal(err)
	}
	state := map[string][]string{}
	for _, e := range entries {
		state[e.ID] = append(state[e.ID], e.State)
	}
	if strings.Join(state["a.one"], ",") != "ready" || strings.Join(state["a.two"], ",") != "draft" || strings.Join(state["a.dup"], ",") != "invalid,invalid" {
		t.Fatalf("states: %v", state)
	}
	if _, err := findArtifact(w, "a.dup"); err == nil || !strings.Contains(err.Error(), "duplicate id") {
		t.Fatalf("duplicate lookup: %v", err)
	}
	// IDs resolve from the bound folder, and as WORKSPACE:ID from anywhere.
	t.Chdir(w.SourcePath)
	if p, err := resolveArtifactArg("a.two", ""); err != nil || filepath.Base(p) != draftManifestName {
		t.Fatalf("id lookup: %s %v", p, err)
	}
	t.Chdir(t.TempDir())
	if p, err := resolveArtifactArg("s:a.one", ""); err != nil || !strings.HasSuffix(p, "scenarios/one/artifact.json") {
		t.Fatalf("workspace:id lookup: %s %v", p, err)
	}
	if _, err := resolveArtifactArg("a.one", ""); err == nil {
		t.Fatal("an id outside any workspace must not resolve")
	}
	// A path still works as before.
	if p, err := resolveArtifactArg(filepath.Join(w.Store, "scenarios/one/artifact.json"), ""); err != nil || p == "" {
		t.Fatalf("path argument: %v", err)
	}
}

// envAndScenarioByID places the runner's environment and scenario fixtures in
// a workspace, the scenario naming its environment by id.
func envAndScenarioByID(t *testing.T, w workspace) string {
	t.Helper()
	legacy, _ := scenarioWithEnv(t, nil)
	envDir := filepath.Join(w.Store, "envs", "env")
	os.MkdirAll(envDir, 0o700)
	data, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(legacy)), "envs", "env.json"))
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(envDir, manifestName), data, 0o600)
	var m map[string]any
	data, _ = os.ReadFile(legacy)
	json.Unmarshal(data, &m)
	env := m["environment"].(map[string]any)
	delete(env, "path")
	env["id"] = "t.env"
	return placeManifest(t, w.Store, "scenarios/scn", manifestName, m)
}

func TestScenarioRunsWithEnvironmentByID(t *testing.T) {
	runnerSetup(t)
	workspaceHome(t)
	w := mustInit(t, t.TempDir(), "s")
	path := envAndScenarioByID(t, w)
	if _, err := validateArtifactFile(path); err != nil {
		t.Fatalf("scenario with environment id invalid: %v", err)
	}
	_, art, _, err := loadArtifact(path)
	if err != nil {
		t.Fatal(err)
	}
	code, report := attempt(t, context.Background(), path, art)
	if code != exitPassed || report.Environment == nil || report.Environment.ArtifactID != "t.env" {
		t.Fatalf("code %d env %+v", code, report.Environment)
	}
	if report.Artifact.Workspace != w.Key {
		t.Fatalf("report workspace %q, want %s", report.Artifact.Workspace, w.Key)
	}
	// Eval uses the pinned environment snapshot, not the workspace.
	os.RemoveAll(filepath.Join(w.Store, "envs"))
	var out, stderr bytes.Buffer
	if err := artifactEvalCommand([]string{"--json", filepath.Dir(report.Artifact.Snapshot)}, &out, &stderr); err != nil {
		t.Fatalf("eval after the environment left the workspace: %v %s", err, stderr.String())
	}
	// The latest run is attached to the artifact in list.
	entries, _ := indexWorkspace(w)
	runs := latestRuns()
	for _, e := range entries {
		if e.ID == "t.scn" {
			if r := lastRunFor(runs, e); r == nil || r.Verdict != "passed" {
				t.Fatalf("last run: %+v", r)
			}
		}
	}
	// Outside a workspace an environment id cannot resolve.
	outside := filepath.Join(t.TempDir(), "artifact.json")
	data, _ := os.ReadFile(path)
	os.WriteFile(outside, data, 0o600)
	if _, err := validateArtifactFile(outside); err == nil || !strings.Contains(err.Error(), "outside any") {
		t.Fatalf("id outside a workspace: %v", err)
	}
}

func TestEnvironmentRefNeedsExactlyOneOfIDAndPath(t *testing.T) {
	if _, err := resolveEnvironmentRef("/x/artifact.json", "../e.json", "t.env"); err == nil {
		t.Fatal("both id and path accepted")
	}
	if _, err := resolveEnvironmentRef("/x/artifact.json", "", ""); err == nil {
		t.Fatal("neither id nor path accepted")
	}
}

func TestImportFoldsDraftsAndReferencesEnvironmentsByID(t *testing.T) {
	runnerSetup(t)
	workspaceHome(t)
	w := mustInit(t, t.TempDir(), "s")
	src := t.TempDir()
	legacy, _ := scenarioWithEnv(t, nil)
	root := filepath.Dir(filepath.Dir(legacy))
	envData, _ := os.ReadFile(filepath.Join(root, "envs", "env.json"))
	scnData, _ := os.ReadFile(legacy)
	os.MkdirAll(filepath.Join(src, "envs", "svc"), 0o700)
	os.WriteFile(filepath.Join(src, "envs", "svc", manifestName), envData, 0o600)
	os.MkdirAll(filepath.Join(src, "drafts", "svc"), 0o700)
	os.WriteFile(filepath.Join(src, "drafts", "svc", draftManifestName), envData, 0o600) // same id as the reviewed env
	scn := strings.Replace(string(scnData), `"../envs/env.json"`, `"../../envs/svc/artifact.json"`, 1)
	os.MkdirAll(filepath.Join(src, "scenarios", "use"), 0o700)
	os.WriteFile(filepath.Join(src, "scenarios", "use", manifestName), []byte(scn), 0o600)
	os.WriteFile(filepath.Join(src, "scenarios", "use", "helper.sh"), []byte("echo"), 0o700)
	os.MkdirAll(filepath.Join(src, "skills", "x"), 0o700)
	os.WriteFile(filepath.Join(src, "skills", "x", manifestName), envData, 0o600)

	dry, err := importWorkspace(w, src, true)
	if err != nil {
		t.Fatal(err)
	}
	if entries, _ := indexWorkspace(w); len(entries) != 0 {
		t.Fatal("dry run wrote to the store")
	}
	items, err := importWorkspace(w, src, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != len(dry) || len(items) != 3 {
		t.Fatalf("items (skills/ must be ignored): %+v", items)
	}
	actions := map[string]string{}
	for _, it := range items {
		actions[it.From] = it.Action + ":" + it.To
	}
	if actions["drafts/svc/artifact.draft.json"] != "skipped:" ||
		actions["envs/svc/artifact.json"] != "imported:envs/svc/artifact.json" ||
		actions["scenarios/use/artifact.json"] != "imported:scenarios/use/artifact.json" {
		t.Fatalf("actions: %v", actions)
	}
	imported := filepath.Join(w.Store, "scenarios", "use", manifestName)
	h, err := readManifestHead(imported)
	if err != nil || h.Environment == nil || h.Environment.ID != "t.env" || h.Environment.Path != "" {
		t.Fatalf("environment not rewritten to id: %+v %v", h.Environment, err)
	}
	if _, err := validateArtifactFile(imported); err != nil {
		t.Fatalf("imported scenario invalid: %v", err)
	}
	if _, err := os.Stat(filepath.Join(w.Store, "scenarios", "use", "helper.sh")); err != nil {
		t.Fatal("helper file not copied")
	}
	if data, _ := os.ReadFile(filepath.Join(src, "scenarios", "use", manifestName)); string(data) != scn {
		t.Fatal("import modified the source")
	}
	// A second import skips what is already there.
	again, _ := importWorkspace(w, src, false)
	for _, it := range again {
		if it.Action == "imported" {
			t.Fatalf("re-import duplicated %s", it.ID)
		}
	}

	// Copy to another workspace brings the environment along.
	other := mustInit(t, t.TempDir(), "other")
	copied, err := copyArtifact(w, other, "t.scn")
	if err != nil || len(copied) != 2 || copied[0].ID != "t.env" || copied[1].ID != "t.scn" {
		t.Fatalf("copy: %+v %v", copied, err)
	}
	if _, err := validateArtifactFile(filepath.Join(other.Store, copied[1].To)); err != nil {
		t.Fatalf("copied scenario invalid: %v", err)
	}
	if _, err := copyArtifact(w, other, "t.scn"); err == nil {
		t.Fatal("copy overwrote an existing id")
	}
}

func TestArtifactListCommand(t *testing.T) {
	runnerSetup(t)
	workspaceHome(t)
	w := mustInit(t, t.TempDir(), "s")
	envAndScenarioByID(t, w)
	t.Chdir(w.SourcePath)
	var out, stderr bytes.Buffer
	if err := artifactCommand([]string{"list", "--json", "--kind", "scenario"}, &out, &stderr); err != nil {
		t.Fatalf("list: %v %s", err, stderr.String())
	}
	var entries []artifactEntry
	if err := json.Unmarshal(out.Bytes(), &entries); err != nil || len(entries) != 1 || entries[0].ID != "t.scn" || entries[0].Environment != "t.env" || entries[0].Workspace != w.Key {
		t.Fatalf("list JSON: %v %s", err, out.String())
	}
	out.Reset()
	if err := artifactCommand([]string{"list", "--validate"}, &out, &stderr); err != nil || !strings.Contains(out.String(), "t.env") || strings.Contains(out.String(), "invalid") {
		t.Fatalf("list table: %v\n%s", err, out.String())
	}
	out.Reset()
	if err := artifactCommand([]string{"workspace", "--json"}, &out, &stderr); err != nil || !strings.Contains(out.String(), w.Key) {
		t.Fatalf("workspace show: %v %s", err, out.String())
	}
}

func TestSetupOffersWorkspace(t *testing.T) {
	workspaceHome(t)
	dir := t.TempDir()
	var out bytes.Buffer
	offerWorkspace(dir, strings.NewReader("n\n"), &out)
	if _, err := currentWorkspace(dir, ""); err != errNoWorkspace || !strings.Contains(out.String(), "Skipped") {
		t.Fatalf("declined offer created a workspace: %v %s", err, out.String())
	}
	in := strings.NewReader("yes\nnext answer\n")
	offerWorkspace(dir, in, &out)
	if w, err := currentWorkspace(dir, ""); err != nil || w.SourcePath == "" {
		t.Fatalf("accepted offer: %v %s", err, out.String())
	}
	if rest, _ := io.ReadAll(in); string(rest) != "next answer\n" {
		t.Fatalf("offer consumed later input: %q", rest)
	}
	out.Reset()
	offerWorkspace(dir, strings.NewReader(""), &out)
	if out.Len() != 0 {
		t.Fatalf("offered again although a workspace exists: %s", out.String())
	}
}

// withWorkspace gives a subprocess a workspace through FOLLOW_WORKSPACE, so
// interactive setup does not stop to offer one.
func withWorkspace(t *testing.T) {
	t.Helper()
	workspaceHome(t)
	w := mustInit(t, t.TempDir(), "test")
	t.Setenv("FOLLOW_WORKSPACE", w.Key)
}

func TestStartAndTeardownWithEnvironmentByID(t *testing.T) {
	runnerSetup(t)
	workspaceHome(t)
	w := mustInit(t, t.TempDir(), "s")
	path := envAndScenarioByID(t, w)
	_, art, _, err := loadArtifact(path)
	if err != nil {
		t.Fatal(err)
	}
	code, report := startAttempt(t, path, art)
	if code != exitPassed || report.Execution != "handoff" || report.Handoff == nil {
		t.Fatalf("start: code %d execution %s deviations %v", code, report.Execution, report.Deviations)
	}
	// Teardown works from the pinned snapshot even after the workspace lost
	// the environment.
	os.RemoveAll(filepath.Join(w.Store, "envs"))
	var out, stderr bytes.Buffer
	code, err = teardownAttempt(context.Background(), testBinary, filepath.Dir(report.Artifact.Snapshot), false, true, &out, &stderr)
	if err != nil || code != exitPassed {
		t.Fatalf("teardown: code %d err %v %s", code, err, stderr.String())
	}
	var td teardownReport
	if err := json.Unmarshal(out.Bytes(), &td); err != nil || td.Status != "completed" || len(td.Steps) != 2 {
		t.Fatalf("teardown must run scenario and environment cleanup: %v %+v", err, td)
	}
}

func TestVersionFlag(t *testing.T) {
	for _, arg := range []string{"--version", "-v", "version"} {
		var out, stderr bytes.Buffer
		if code := Run([]string{arg}, nil, &out, &stderr); code != 0 || strings.TrimSpace(out.String()) != Version {
			t.Fatalf("%s: code %d out %q", arg, code, out.String())
		}
	}
}

// The gate reader can open the FIFO after Follow tries to release it.
func TestReleaseGateWaitsForTheReader(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "gate")
	if err := syscall.Mkfifo(gate, 0o600); err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 1)
	go func() {
		time.Sleep(200 * time.Millisecond)
		data, _ := os.ReadFile(gate)
		got <- string(data)
	}()
	if err := releaseGate(gate); err != nil {
		t.Fatalf("release before the reader opened: %v", err)
	}
	if line := <-got; line != "ready\n" {
		t.Fatalf("reader got %q", line)
	}
}
