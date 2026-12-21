package follow

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixtureGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	base := []string{"-C", dir, "-c", "user.name=Follow fixture", "-c", "user.email=fixture@local"}
	cmd := exec.Command("git", append(base, args...)...)
	data, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s %v", args, data, err)
	}
	return strings.TrimSpace(string(data))
}

func fixtureRepository(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "tracked"), []byte("initial\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, dir, "add", "tracked")
	fixtureGit(t, dir, "commit", "-m", "initial")
	return dir
}

func requireRepository(t *testing.T, dir string) *RepositoryObservation {
	t.Helper()
	r := observeRepository(dir)
	if err := validateRepository(r); err != nil || r.State != "observed" {
		t.Fatalf("repository %+v %v", r, err)
	}
	return r
}

func TestRepositoryStateAndLocalIdentity(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "init", "-b", "main")
	r := requireRepository(t, dir)
	if r.Head != "unborn" || r.Commit != "" || r.Branch != "main" || *r.Tracked || *r.Untracked {
		t.Fatalf("unborn %+v", r)
	}
	path := filepath.Join(dir, "private filename\n# branch.head fake")
	if err := os.WriteFile(path, []byte("contents not retained"), 0600); err != nil {
		t.Fatal(err)
	}
	r = requireRepository(t, dir)
	if *r.Tracked || !*r.Untracked {
		t.Fatal("untracked flags")
	}
	fixtureGit(t, dir, "add", ".")
	r = requireRepository(t, dir)
	if !*r.Tracked || *r.Untracked {
		t.Fatal("staged flags")
	}
	fixtureGit(t, dir, "commit", "-m", "first")
	r = requireRepository(t, dir)
	if r.Head != "branch" || *r.Tracked || *r.Untracked || r.Commit != fixtureGit(t, dir, "rev-parse", "HEAD") {
		t.Fatalf("clean %+v", r)
	}
	if err := os.WriteFile(path, []byte("modified"), 0600); err != nil {
		t.Fatal(err)
	}
	r = requireRepository(t, dir)
	if !*r.Tracked {
		t.Fatal("tracked modification missing")
	}
	fixtureGit(t, dir, "add", ".")
	fixtureGit(t, dir, "commit", "-m", "second")
	fixtureGit(t, dir, "mv", filepath.Base(path), "renamed")
	r = requireRepository(t, dir)
	if !*r.Tracked {
		t.Fatal("rename missing")
	}
	data, _ := json.Marshal(r)
	if bytes.Contains(data, []byte("private filename")) || bytes.Contains(data, []byte("contents not retained")) {
		t.Fatal("retained file data")
	}
	fixtureGit(t, dir, "commit", "-am", "rename")
	fixtureGit(t, dir, "checkout", "--detach", "HEAD~1")
	r = requireRepository(t, dir)
	if r.Head != "detached" || r.Branch != "" {
		t.Fatalf("detached %+v", r)
	}
}

func TestRepositoryWorktreesIgnoredFilesAndOverrides(t *testing.T) {
	dir := fixtureRepository(t)
	original := requireRepository(t, dir)
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("ignored\n"), 0600); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, dir, "add", ".gitignore")
	fixtureGit(t, dir, "commit", "-m", "ignore")
	if err := os.WriteFile(filepath.Join(dir, "ignored"), []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	r := requireRepository(t, dir)
	if *r.Tracked || *r.Untracked {
		t.Fatal("ignored files marked dirty")
	}
	indexBefore, _ := os.ReadFile(filepath.Join(dir, ".git", "index"))
	worktree := filepath.Join(t.TempDir(), "linked worktree")
	fixtureGit(t, dir, "worktree", "add", "-b", "feature", worktree)
	w := requireRepository(t, worktree)
	if w.ID != original.ID || w.Root == original.Root || w.Branch != "feature" {
		t.Fatalf("worktree identity %+v %+v", original, w)
	}
	other := fixtureRepository(t)
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	r = requireRepository(t, dir)
	if r.Root != dir || r.ID != original.ID {
		t.Fatal("inherited Git environment redirected observation")
	}
	indexAfter, _ := os.ReadFile(filepath.Join(dir, ".git", "index"))
	if !bytes.Equal(indexBefore, indexAfter) {
		t.Fatal("probe rewrote index")
	}
	link := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if requireRepository(t, link).ID != original.ID {
		t.Fatal("symlink changed identity")
	}
}

func TestRepositoryFailuresAreBoundedAndNeverClean(t *testing.T) {
	r := observeRepository(t.TempDir())
	if r.State != "not-repository" || r.Tracked != nil {
		t.Fatalf("non-repository %+v", r)
	}
	t.Run("missing", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		r := observeRepository(t.TempDir())
		if r.State != "unavailable" || r.Tracked != nil || r.Untracked != nil {
			t.Fatalf("missing git %+v", r)
		}
	})
	for _, body := range []string{"printf 'private-error-value' >&2; exit 1", "/bin/sleep 10"} {
		t.Run(body, func(t *testing.T) {
			bin := t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\n"+body+"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)
			start := time.Now()
			r := observeRepository(t.TempDir())
			if time.Since(start) > 2*time.Second || r.State != "unavailable" || r.Tracked != nil || r.Untracked != nil || strings.Contains(r.Reason, "private-error-value") {
				t.Fatalf("failed Git %+v", r)
			}
		})
	}
	t.Run("fsmonitor", func(t *testing.T) {
		dir := fixtureRepository(t)
		marker := filepath.Join(t.TempDir(), "ran")
		script := filepath.Join(t.TempDir(), "monitor")
		if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf bad > "+shellQuote(marker)+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		fixtureGit(t, dir, "config", "core.fsmonitor", script)
		requireRepository(t, dir)
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("probe invoked fsmonitor callback")
		}
	})
}

func TestRepositoryContextAcrossCommandsAndShells(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	one, two := fixtureRepository(t), fixtureRepository(t)
	s, dir, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	readyCommands(t, s, dir)
	sendCommand(t, s, "cd "+shellQuote(one))
	rows := commandRows(t, dir, 1, true)
	if rows[0].RepositoryAfter.Root != one || rows[0].RepositoryAfter.State != "observed" {
		t.Fatal("cd context missing")
	}
	sendCommand(t, s, "printf changed >> tracked")
	rows = commandRows(t, dir, 2, true)
	if *rows[1].RepositoryBefore.Tracked || !*rows[1].RepositoryAfter.Tracked {
		t.Fatal("dirty transition missing")
	}
	sendCommand(t, s, "git -c user.name=fixture -c user.email=fixture@local commit -am changed")
	rows = commandRows(t, dir, 3, true)
	if rows[2].RepositoryBefore.Commit == rows[2].RepositoryAfter.Commit || *rows[2].RepositoryAfter.Tracked {
		t.Fatal("commit transition missing")
	}
	sendCommand(t, s, "git checkout --detach HEAD~1")
	rows = commandRows(t, dir, 4, true)
	if rows[3].RepositoryBefore.Head != "branch" || rows[3].RepositoryAfter.Head != "detached" {
		t.Fatal("detachment missing")
	}
	outside := t.TempDir()
	sendCommand(t, s, "cd "+shellQuote(outside))
	rows = commandRows(t, dir, 5, true)
	if rows[4].RepositoryAfter.State != "not-repository" {
		t.Fatal("leaving repository missing")
	}
	child := addFixtureShell(t, root, s.ID, "second", two, "bash", "--noprofile", "--norc", "-i")
	childDir := filepath.Join(dir, "shells", child.ID)
	readyCommands(t, child, childDir)
	if child.InitialRepository.Root != two || child.InitialRepository.ID == rows[0].RepositoryAfter.ID {
		t.Fatal("initial member context mixed")
	}
	sendCommand(t, child, "false")
	commandRows(t, childDir, 1, true)
	if _, err := cli(root, "stop", s.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := cli(root, "terminate", s.ID); err != nil {
		t.Fatal(err)
	}
	fixtureGit(t, two, "checkout", "-b", "later")
	data, err := cli(root, "inspect", "--commands", "--json", s.ID)
	if err != nil {
		t.Fatalf("offline inspect %s %v", data, err)
	}
	var i Inspection
	if err := json.Unmarshal(data, &i); err != nil {
		t.Fatal(err)
	}
	if i.Completeness != "verified" || len(i.Shells) != 2 || i.Shells[1].Commands[0].RepositoryBefore.Branch != "main" {
		t.Fatal("inspection re-probed current repository")
	}
	// Corruption in a retained context must be covered by existing event hashes.
	path := filepath.Join(childDir, "events.jsonl")
	b, _ := os.ReadFile(path)
	b = bytes.Replace(b, []byte(`"branch":"main"`), []byte(`"branch":"tampered"`), 1)
	if err := os.WriteFile(path, b, 0600); err != nil {
		t.Fatal(err)
	}
	i, err = Inspect(dir, false)
	if err != nil || i.State != "corrupt" {
		t.Fatal("repository context corruption accepted")
	}
}

func TestRepositoryValidationAndLegacyCommandEvidence(t *testing.T) {
	clean := false
	if validateRepository(&RepositoryObservation{State: "unavailable", Started: now(), Finished: now(), Reason: "failure", Tracked: &clean}) == nil {
		t.Fatal("unknown repository reported clean")
	}
	r := &RepositoryObservation{}
	if parseRepositoryStatus("# branch.oid (initial)\x00# branch.head (detached)\x00", r) == nil || r.Head != "" {
		t.Fatal("malformed status left partial head")
	}
	// New reader still accepts schema-3 command evidence without repository data.
	s := Session{Schema: 3, ID: "0123456789abcdef01234567", MultiShell: true, Runtime: "/tmp/follow-legacy", Pane: "%0", MaxBytes: 100, CommandProtocol: commandProtocol}
	dir := filepath.Join(t.TempDir(), s.ID)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := atomicJSON(filepath.Join(dir, "session.json"), s); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSession(dir); err != nil {
		t.Fatal(err)
	}
	exit := 0
	events := []Event{{Kind: "command-start", Seq: 1, Time: now(), Command: &CommandEvent{ID: 1, Invocation: 1, Cwd: "/", TextBasis: "bash-history", Text: "true"}}, {Kind: "command-return", Seq: 2, Time: now(), Command: &CommandEvent{ID: 1, Invocation: 1, Cwd: "/", ExitStatus: &exit}}}
	var b bytes.Buffer
	for _, e := range events {
		if err := json.NewEncoder(&b).Encode(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), b.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	_, rows, err := inspectCommands(dir, s, "stopped")
	if err != nil || len(rows) != 1 || rows[0].RepositoryBefore != nil {
		t.Fatalf("legacy commands %+v %v", rows, err)
	}
	s.RepositoryProtocol = repositoryProtocol
	if _, _, err := inspectCommands(dir, s, "stopped"); err == nil {
		t.Fatal("new capability silently accepted missing context")
	}
}

func TestRepositoryProbeBoundsSubprocessOutput(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "git")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n/usr/bin/head -c 2097152 /dev/zero\n"), 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	out, stderr, err := gitProbe(ctx, bin, t.TempDir(), "status")
	if err == nil || out != "" || stderr != "" {
		t.Fatal("oversized subprocess output accepted")
	}
}
