package follow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const repositoryProtocol = "git-observation-v1"
const repositoryTimeout = 400 * time.Millisecond

type RepositoryObservation struct {
	State     string    `json:"state"`
	Started   time.Time `json:"probe_started_at"`
	Finished  time.Time `json:"probe_finished_at"`
	Reason    string    `json:"reason,omitempty"`
	Root      string    `json:"root,omitempty"`
	ID        string    `json:"local_repository_id,omitempty"`
	Head      string    `json:"head,omitempty"`
	Commit    string    `json:"commit,omitempty"`
	Branch    string    `json:"branch,omitempty"`
	Tracked   *bool     `json:"tracked_changes,omitempty"`
	Untracked *bool     `json:"untracked_files,omitempty"`
}

type boundedGitOutput struct {
	buffer   bytes.Buffer
	limit    int
	overflow bool
}

func (b *boundedGitOutput) Write(p []byte) (int, error) {
	n := len(p)
	if len(p) > b.limit-b.buffer.Len() {
		b.overflow = true
		p = p[:max(0, b.limit-b.buffer.Len())]
	}
	_, _ = b.buffer.Write(p)
	return n, nil
}

func (b *boundedGitOutput) String() string { return b.buffer.String() }

// Observe cwd, not a caller's alternate index/worktree/config environment.
// Normal config (including safe.directory) remains effective. No network or
// remote configuration query is used, and optional index refresh is disabled.
func repositoryEnv() []string {
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "GIT_") && !strings.HasPrefix(e, "LC_ALL=") && !strings.HasPrefix(e, "LANGUAGE=") {
			env = append(env, e)
		}
	}
	return append(env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "LANGUAGE=C")
}

func gitProbe(ctx context.Context, executable, cwd string, args ...string) (string, string, error) {
	base := []string{"--no-optional-locks", "-c", "core.fsmonitor=false", "-c", "core.untrackedCache=false", "-C", cwd}
	cmd := exec.CommandContext(ctx, executable, append(base, args...)...)
	cmd.Env = repositoryEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 50 * time.Millisecond
	out, stderr := &boundedGitOutput{limit: 1 << 20}, &boundedGitOutput{limit: 4096}
	cmd.Stdout, cmd.Stderr = out, stderr
	err := cmd.Run()
	if out.overflow || stderr.overflow {
		return "", "", errors.New("git output limit exceeded")
	}
	return out.String(), stderr.String(), err
}

func observeRepository(cwd string) *RepositoryObservation {
	r := &RepositoryObservation{State: "unavailable", Started: now()}
	defer func() { r.Finished = now() }()
	git, err := exec.LookPath("git")
	if err != nil {
		r.Reason = "git executable unavailable"
		return r
	}
	ctx, cancel := context.WithTimeout(context.Background(), repositoryTimeout)
	defer cancel()
	root, stderr, err := gitProbe(ctx, git, cwd, "rev-parse", "--path-format=absolute", "--show-toplevel")
	if err != nil {
		if ctx.Err() == nil && (strings.HasPrefix(stderr, "fatal: not a git repository (or any of the parent directories):") || strings.HasPrefix(stderr, "fatal: not a git repository (or any parent up to mount point ")) {
			r.State = "not-repository"
			return r
		}
		r.Reason = "git worktree discovery failed"
		if ctx.Err() != nil {
			r.Reason = "git probe timed out"
		}
		return r
	}
	root = strings.TrimSuffix(root, "\n")
	common, _, err := gitProbe(ctx, git, cwd, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		r.Reason = "git repository identity unavailable"
		if ctx.Err() != nil {
			r.Reason = "git probe timed out"
		}
		return r
	}
	common = strings.TrimSuffix(common, "\n")
	if !validRepositoryPath(root) || !validRepositoryPath(common) {
		r.Reason = "invalid git repository paths"
		return r
	}
	data, _, err := gitProbe(ctx, git, cwd, "status", "--porcelain=v2", "--branch", "-z", "--untracked-files=normal", "--ignore-submodules=none")
	if err != nil {
		r.Reason = "git status unavailable"
		if ctx.Err() != nil {
			r.Reason = "git probe timed out"
		}
		return r
	}
	if err := parseRepositoryStatus(data, r); err != nil {
		r.Reason = "invalid git status response"
		return r
	}
	r.Root = root
	r.ID = fmt.Sprintf("local-%x", sha256.Sum256([]byte(common)))
	r.State = "observed"
	return r
}

var commitPattern = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
var localRepositoryPattern = regexp.MustCompile(`^local-[0-9a-f]{64}$`)

func validRepositoryPath(p string) bool {
	return filepath.IsAbs(p) && len(p) <= 4096 && utf8.ValidString(p) && !strings.ContainsRune(p, 0)
}

func parseRepositoryStatus(data string, r *RepositoryObservation) error {
	if !strings.HasSuffix(data, "\x00") {
		return errors.New("unterminated git status")
	}
	var oid, branch string
	tracked, untracked := false, false
	records := strings.Split(strings.TrimSuffix(data, "\x00"), "\x00")
	for index := 0; index < len(records); index++ {
		record := records[index]
		switch {
		case strings.HasPrefix(record, "# branch.oid "):
			if oid != "" {
				return errors.New("duplicate oid")
			}
			oid = strings.TrimPrefix(record, "# branch.oid ")
		case strings.HasPrefix(record, "# branch.head "):
			if branch != "" {
				return errors.New("duplicate branch")
			}
			branch = strings.TrimPrefix(record, "# branch.head ")
		case strings.HasPrefix(record, "# "):
		case strings.HasPrefix(record, "1 "), strings.HasPrefix(record, "u "):
			tracked = true
		case strings.HasPrefix(record, "2 "):
			tracked = true
			index++
			if index >= len(records) {
				return errors.New("missing rename source")
			}
		case strings.HasPrefix(record, "? "):
			untracked = true
		default:
			return errors.New("unknown status record")
		}
	}
	if branch == "" || len(branch) > 4096 || !utf8.ValidString(branch) || (oid != "(initial)" && !commitPattern.MatchString(oid)) {
		return errors.New("missing or invalid git head")
	}
	if oid == "(initial)" && branch == "(detached)" {
		return errors.New("invalid unborn head")
	}
	// Populate only after a complete successful parse. Failed status must never
	// leave plausible clean flags or a partial revision on an unavailable result.
	r.Head, r.Branch = "branch", branch
	if branch == "(detached)" {
		r.Head, r.Branch = "detached", ""
	}
	if oid == "(initial)" {
		r.Head = "unborn"
	} else {
		r.Commit = oid
	}
	r.Tracked, r.Untracked = &tracked, &untracked
	return nil
}

func validateRepository(r *RepositoryObservation) error {
	if r == nil {
		return nil
	} // Historical command events have no observation.
	if r.Started.IsZero() || r.Finished.IsZero() {
		return errors.New("missing repository probe times")
	}
	if r.State == "not-repository" || r.State == "unavailable" {
		if r.Root != "" || r.ID != "" || r.Head != "" || r.Commit != "" || r.Branch != "" || r.Tracked != nil || r.Untracked != nil || (r.State == "unavailable" && r.Reason == "") {
			return errors.New("invalid unavailable repository state")
		}
		return nil
	}
	if r.State != "observed" || r.Reason != "" || !validRepositoryPath(r.Root) || !localRepositoryPattern.MatchString(r.ID) || r.Tracked == nil || r.Untracked == nil || len(r.Branch) > 4096 || !utf8.ValidString(r.Branch) {
		return errors.New("invalid repository observation")
	}
	switch r.Head {
	case "branch":
		if r.Branch == "" || !commitPattern.MatchString(r.Commit) {
			return errors.New("invalid branch head")
		}
	case "detached":
		if r.Branch != "" || !commitPattern.MatchString(r.Commit) {
			return errors.New("invalid detached head")
		}
	case "unborn":
		if r.Branch == "" || r.Commit != "" {
			return errors.New("invalid unborn head")
		}
	default:
		return errors.New("invalid head state")
	}
	return nil
}

func sameRepository(a, b *RepositoryObservation) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	x, y := *a, *b
	x.Started, x.Finished, y.Started, y.Finished = time.Time{}, time.Time{}, time.Time{}, time.Time{}
	return reflect.DeepEqual(x, y)
}

func repositoryLabel(r *RepositoryObservation) string {
	if r == nil {
		return "not recorded"
	}
	if r.State != "observed" {
		if r.Reason == "" {
			return r.State
		}
		return fmt.Sprintf("%s %q", r.State, r.Reason)
	}
	commit := r.Commit
	if len(commit) > 12 {
		commit = commit[:12]
	}
	return fmt.Sprintf("root=%q id=%s head=%s branch=%q commit=%s tracked_changes=%t untracked_files=%t", r.Root, r.ID[:18], r.Head, r.Branch, commit, *r.Tracked, *r.Untracked)
}
