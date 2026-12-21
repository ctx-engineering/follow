package follow

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

var ignoreName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.+-]{0,127}$`)

func parseIgnore(data []byte) ([]string, error) {
	if len(data) > 16<<10 {
		return nil, errors.New(".followignore exceeds 16 KiB")
	}
	names := []string{}
	seen := map[string]bool{}
	for n, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !ignoreName.MatchString(line) || line == "follow" || line == "." || line == ".." {
			return nil, fmt.Errorf(".followignore line %d: use an exact executable name (no paths, arguments or globs; follow is reserved)", n+1)
		}
		if !seen[line] {
			names = append(names, line)
			seen[line] = true
		}
		if len(names) > 64 {
			return nil, errors.New(".followignore supports at most 64 commands")
		}
	}
	return names, nil
}
func readIgnorePolicy() (string, []string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", nil, err
	}
	path := filepath.Join(cwd, ".followignore")
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if os.IsNotExist(err) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", nil, err
	}
	if !info.Mode().IsRegular() {
		return "", nil, errors.New(".followignore must be a regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, (16<<10)+1))
	if err != nil {
		return "", nil, err
	}
	names, err := parseIgnore(b)
	return path, names, err
}
func prepareIgnoreShims(s Session, dir string) error {
	if len(s.IgnoreCommands) == 0 {
		return nil
	}
	runtime := captureRuntime(s)
	shim := filepath.Join(runtime, "ignore-bin")
	if err := privateDir(shim); err != nil {
		return err
	}
	for _, name := range s.IgnoreCommands {
		if !ignoreName.MatchString(name) || name == "follow" {
			return errors.New("invalid retained ignore command")
		}
		body := "#!/bin/sh\nexec " + shellQuote(filepath.Join(runtime, "recorder")) + " _ignored " + shellQuote(dir) + " " + shellQuote(name) + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(shim, name), []byte(body), 0700); err != nil {
			return err
		}
	}
	return nil
}

type ignoredLaunch struct {
	Argv []string `json:"argv"`
	Env  []string `json:"env"`
	Cwd  string   `json:"cwd"`
}

func launchIgnored(dir string, argv []string, stdin *os.File, out, stderr io.Writer) error {
	s, err := loadSession(dir)
	if err != nil {
		return err
	}
	allowed := false
	for _, name := range s.IgnoreCommands {
		if filepath.Base(argv[0]) == name {
			allowed = true
		}
	}
	if !allowed {
		return errors.New("command is not in this session's .followignore snapshot")
	}
	stdout, ok := out.(*os.File)
	stderrFile, errOK := stderr.(*os.File)
	if !ok || !isTerminal(stdout) || !errOK || !isTerminal(stderrFile) || stdin == nil || !isTerminal(stdin) {
		return errors.New("ignored commands require terminal input/output; pipes and redirections are unsupported (command was not run)")
	}
	// Excluded children inherit an ordinary PATH, never recursively invoke shims.
	env, err := restoreCaptureEnvironment(captureRuntime(s), withoutFollowEnvironment(os.Environ()))
	if err != nil {
		return err
	}
	pathParts := []string{}
	for _, part := range filepath.SplitList(envMap(env)["PATH"]) {
		if strings.HasPrefix(part, s.Runtime+string(filepath.Separator)) && filepath.Base(part) == "ignore-bin" {
			continue
		}
		pathParts = append(pathParts, part)
	}
	path := strings.Join(pathParts, string(os.PathListSeparator))
	env = mergeEnvironment(env, map[string]*string{"PATH": &path})
	// LookPath uses the calling process environment; this process only dispatches.
	if err = os.Setenv("PATH", path); err != nil {
		return err
	}
	exe, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	exe, err = filepath.Abs(exe)
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	job, err := os.MkdirTemp(captureRuntime(s), "ignored-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(job)
	launch := ignoredLaunch{Argv: append([]string{exe}, argv[1:]...), Env: env, Cwd: cwd}
	if err = atomicJSON(filepath.Join(job, "launch.json"), launch); err != nil {
		return err
	}
	// The original pane continues recording concurrent background output.
	pane, err := tmux(s, "new-window", "-d", "-t", tmuxSession(s)+":", "-n", "ignored:"+filepath.Base(argv[0]), "-P", "-F", "#{pane_id}", "-c", cwd, filepath.Join(captureRuntime(s), "recorder"), "_ignored-exec", job)
	if err != nil {
		return err
	}
	defer tmux(s, "kill-pane", "-t", pane)
	_, _ = tmux(s, "set-option", "-w", "-t", pane, "@follow_state", "ignored")
	_, _ = tmux(s, "set-option", "-w", "-t", pane, "@follow_shell", filepath.Base(argv[0]))
	// Ctrl-b s and Ctrl-b m resolve their helper through this window option; a
	// new window does not inherit it from the recorded one, so without it the
	// popups start an empty path and fail inside the agent window.
	_, _ = tmux(s, "set-option", "-w", "-t", pane, "@follow_mark_runtime", captureRuntime(s))
	// The child waits until the window is configured, avoiding fast-exit races.
	if err = os.WriteFile(filepath.Join(job, "ready"), nil, 0600); err != nil {
		return err
	}
	_, _ = tmux(s, "select-window", "-t", pane)
	defer tmux(s, "select-window", "-t", s.Pane)
	for {
		var result struct {
			Code int `json:"code"`
		}
		if err = readJSON(filepath.Join(job, "result.json"), &result); err == nil {
			if result.Code != 0 {
				return commandExit(result.Code)
			}
			return nil
		}
		if !os.IsNotExist(err) {
			return err
		}
		if dead, e := tmux(s, "display-message", "-p", "-t", pane, "#{pane_dead}"); e != nil || dead == "1" {
			return errors.New("ignored command window closed before exit status was received")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func execIgnored(job string, stdin *os.File, out, stderr io.Writer) (err error) {
	code := 1
	defer func() { _ = atomicJSON(filepath.Join(job, "result.json"), map[string]int{"code": code}) }()
	if err = outsideCaptureScope(); err != nil {
		return err
	}
	var l ignoredLaunch
	if err = strictNetworkJSON(filepath.Join(job, "launch.json"), &l); err != nil {
		return err
	}
	if len(l.Argv) == 0 || !filepath.IsAbs(l.Argv[0]) {
		return errors.New("invalid ignored launch")
	}
	// Remove environment/arguments as soon as the unrecorded process reads them.
	_ = os.Remove(filepath.Join(job, "launch.json"))
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, e := os.Stat(filepath.Join(job, "ready")); e == nil {
			break
		}
		if time.Now().After(deadline) {
			return errors.New("ignored window readiness timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Use the new pane identity rather than the recorded parent's TMUX_PANE.
	changes := map[string]*string{}
	for _, k := range []string{"TMUX", "TMUX_PANE"} {
		v := os.Getenv(k)
		changes[k] = &v
	}
	cmd := exec.Command(l.Argv[0], l.Argv[1:]...)
	cmd.Dir = l.Cwd
	cmd.Env = mergeEnvironment(l.Env, changes)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, out, stderr
	// Child shares this pane's foreground group. Catch the same terminal signals
	// here so the wrapper can retain the child's exit status and close its window.
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	if err = cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case sig := <-signals:
			_ = cmd.Process.Signal(sig)
		case err = <-done:
			code = 0
			if err != nil {
				code = 1
				var e *exec.ExitError
				if errors.As(err, &e) {
					code = e.ExitCode()
					if code < 0 {
						if w, ok := e.Sys().(syscall.WaitStatus); ok && w.Signaled() {
							code = 128 + int(w.Signal())
						}
					}
				}
			}
			if code != 0 {
				return commandExit(code)
			}
			return nil
		}
	}
}
