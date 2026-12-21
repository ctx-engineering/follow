package follow

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
)

type fakeViewer struct {
	startErr error
	started  string
	shells   []string
	labels   []string
	closes   []string
	outcomes []string
	title    string
	mu       sync.Mutex
	snaps    []evidenceSnapshot
}

func (f *fakeViewer) evidence(snap evidenceSnapshot) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snaps = append(f.snaps, snap)
}

func (f *fakeViewer) start(dir, title string) error {
	f.started, f.title = dir, title
	return f.startErr
}
func (f *fakeViewer) done(shell, outcome string) { f.outcomes = append(f.outcomes, shell+" "+outcome) }
func (f *fakeViewer) focus(shell, kind, label string) {
	f.shells = append(f.shells, shell)
	f.labels = append(f.labels, label)
}
func (f *fakeViewer) close(final string) { f.closes = append(f.closes, final) }

func watchedAttempt(t *testing.T, path string, art *artifactV1, v stepViewer) (int, artifactRunReport) {
	t.Helper()
	inputs, err := bindInputs(art, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	code, err := executeAttemptWatched(context.Background(), testBinary, path, art, inputs, "", false, true, false, v, &out, &stderr)
	if err != nil {
		t.Fatalf("attempt: %v\n%s", err, stderr.String())
	}
	var report artifactRunReport
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("report JSON: %v\n%s", err, out.String())
	}
	return code, report
}

func TestWatchFollowsEachStepShell(t *testing.T) {
	runnerSetup(t)
	path, art := runnerManifest(t, nil)
	v := &fakeViewer{}
	code, report := watchedAttempt(t, path, art, v)
	if code != exitPassed || report.Verdict != "passed" {
		t.Fatalf("code %d verdict %s", code, report.Verdict)
	}
	if v.started == "" || v.started != report.Sessions[0].Directory {
		t.Fatalf("viewer started on %q, session %+v", v.started, report.Sessions)
	}
	// svc and emit/fails in their shells; the cleanup await watches the service
	// shell; the evaluation acts in no shell.
	if want := []string{"app", "checks", "checks", "app", ""}; !reflect.DeepEqual(v.shells, want) {
		t.Fatalf("focus sequence %v, want %v", v.shells, want)
	}
	if !strings.HasPrefix(v.labels[0], "[scenario] procedure 1/3 service svc:") || !strings.HasPrefix(v.labels[3], "[scenario] cleanup 1/1 await svc-done:") {
		t.Fatalf("labels %q", v.labels)
	}
	if v.title != art.ID || !strings.HasPrefix(v.labels[4], "[scenario] evaluate:") {
		t.Fatalf("title %q, last label %q", v.title, v.labels[4])
	}
	if len(v.outcomes) != 4 || !strings.HasPrefix(v.outcomes[0], "app ✓ service svc:") || !strings.HasPrefix(v.outcomes[3], "app ✓ await svc-done:") {
		t.Fatalf("outcomes %q", v.outcomes)
	}
	// Detached before teardown, with the verdict.
	if len(v.closes) == 0 || v.closes[0] != "finished: PASSED" {
		t.Fatalf("closes %q", v.closes)
	}
}

func TestWatchCoversEnvironmentThenScenario(t *testing.T) {
	runnerSetup(t)
	path, art := scenarioWithEnv(t, nil)
	v := &fakeViewer{}
	if code, report := watchedAttempt(t, path, art, v); code != exitPassed {
		t.Fatalf("code %d %v", code, report.Deviations)
	}
	var order []string
	for _, l := range v.labels {
		order = append(order, strings.SplitN(l, ":", 2)[0])
	}
	joined := strings.Join(order, " | ")
	env, scn, envDown := strings.Index(joined, "[environment] procedure"), strings.Index(joined, "[scenario] procedure"), strings.Index(joined, "[environment] cleanup")
	if env < 0 || scn < env || envDown < scn {
		t.Fatalf("walkthrough order: %s", joined)
	}
}

func TestWatchFailureNeverChangesTheRun(t *testing.T) {
	runnerSetup(t)
	path, art := runnerManifest(t, nil)
	v := &fakeViewer{startErr: errors.New("no terminal")}
	code, report := watchedAttempt(t, path, art, v)
	if code != exitPassed || report.Verdict != "passed" || len(report.Deviations) != 0 {
		t.Fatalf("code %d verdict %s deviations %v", code, report.Verdict, report.Deviations)
	}
	if len(v.shells) != 0 || len(v.closes) != 0 {
		t.Fatalf("a viewer that failed to start was still used: %v %v", v.shells, v.closes)
	}
}

func TestTileModeShowsEvidenceOnlyWhenItMatters(t *testing.T) {
	failing := &shellEvidence{Checks: []evidenceCheck{{ID: "a", Status: "pass"}, {ID: "b", Status: "fail"}}}
	passing := &shellEvidence{Checks: []evidenceCheck{{ID: "a", Status: "pass"}}}
	cases := []struct {
		state tileState
		want  string
	}{
		{tileState{active: true, ev: failing}, modeLive},
		{tileState{failed: true}, modeLive},
		{tileState{ev: failing}, modeEvidence},
		{tileState{ev: passing}, modeLine},
		{tileState{}, modeLine},
		{tileState{override: modeLive, ev: passing}, modeLive},
	}
	for i, c := range cases {
		if got := tileMode(c.state); got != c.want {
			t.Errorf("case %d: mode %s, want %s", i, got, c.want)
		}
	}
}

func TestPlanColumnsKeepsLiveTilesAtTheirSize(t *testing.T) {
	big := []tileItem{{Name: "app", Mode: modeLive, H: 29, Prio: 4}, {Name: "checks", Mode: modeEvidence, H: 8, Prio: 1}, {Name: "db", Mode: modeLive, H: 29, Prio: 2}}
	// Two columns of 120, spread evenly: app | checks, db, summary.
	cols, hidden := planColumns(245, 64, 120, big, 2)
	if len(hidden) != 0 || len(cols) != 2 || len(cols[0]) != 1 || cols[0][0].Name != "app" || cols[1][0].Name != "checks" || cols[1][1].Name != "db" || cols[1][2].Name != watchSummaryTile {
		t.Fatalf("cols %+v hidden %v", cols, hidden)
	}
	if cols[0][0].H != 29 || cols[1][1].H != 29 {
		t.Fatalf("live tiles resized: %+v", cols)
	}
	// One column of 64 rows: the lowest priority tile is dropped and named.
	cols, hidden = planColumns(135, 64, 120, big, 1)
	if !reflect.DeepEqual(hidden, []string{"checks"}) || len(cols) != 1 || cols[0][len(cols[0])-1].Name != watchSummaryTile || cols[0][len(cols[0])-1].H != 2 {
		t.Fatalf("cols %+v hidden %v", cols, hidden)
	}
}

func TestEvidenceLinesShowMatchesWithContext(t *testing.T) {
	text := "boot\nnoise 1\nnoise 2\nbefore\n{\"ok\":true}\nafter\nnoise 3\n"
	a, b, ok := lastJSONLine(text)
	if !ok {
		t.Fatal("no JSON line")
	}
	got := matchLines(text, [][2]int{{a, b}})
	want := []evidenceLine{{"context", "before"}, {"match", `{"ok":true}`}, {"context", "after"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("lines %+v", got)
	}
	view := renderEvidence(&shellEvidence{Checks: []evidenceCheck{{ID: "ok", Status: "pass", Lines: got}}, Lines: 7}, false, 60, 20)
	if !strings.Contains(view[0], "✓ ok  (preview)") || !strings.Contains(view[len(view)-1], "4 other lines hidden") {
		t.Fatalf("view %q", view)
	}
}

func TestWatchPreviewsChecksAndEndsWithReportStatuses(t *testing.T) {
	runnerSetup(t)
	path, art := runnerManifest(t, nil)
	v := &fakeViewer{}
	code, report := watchedAttempt(t, path, art, v)
	if code != exitPassed || report.Verdict != "passed" {
		t.Fatalf("code %d verdict %s", code, report.Verdict)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	// A late preview may arrive after the final snapshot; the real viewer
	// ignores it.
	var final evidenceSnapshot
	for _, snap := range v.snaps {
		if snap.Final {
			final = snap
		}
	}
	if !final.Final {
		t.Fatalf("no final evidence in %d snapshots", len(v.snaps))
	}
	checks := final.Shells["checks"]
	if final.Pass != 2 || checks == nil || len(checks.Checks) != 2 {
		t.Fatalf("final %+v", final)
	}
	joined := ""
	for _, c := range checks.Checks {
		for _, l := range c.Lines {
			joined += l.Kind + ":" + l.Text + "\n"
		}
	}
	if !strings.Contains(joined, `match:{"word":"alpha"`) || !strings.Contains(joined, "match:boom") || !strings.Contains(joined, "exit 3 (expected 3)") {
		t.Fatalf("evidence lines:\n%s", joined)
	}
	// Previews never reach the report.
	for _, e := range report.Expectations {
		if strings.Contains(e.Reason, "preview") {
			t.Fatalf("preview leaked into report: %+v", e)
		}
	}
}
