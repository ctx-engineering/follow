package follow

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var panePattern = regexp.MustCompile(`^%[0-9]+$`)

func captureRuntime(s Session) string {
	if s.ParentID != "" {
		return filepath.Join(s.Runtime, "shell-"+s.ID)
	}
	return s.Runtime
}

func tmuxSession(s Session) string {
	if s.ParentID != "" {
		return "shell-" + s.ID
	}
	return "follow"
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }

func cleanEnv() []string {
	env := []string{}
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "TMUX=") && !strings.HasPrefix(entry, "TMUX_PANE=") {
			env = append(env, entry)
		}
	}
	return env
}

func tmuxCommand(ctx context.Context, s Session, args ...string) *exec.Cmd {
	base := []string{"-S", filepath.Join(s.Runtime, "tmux.sock"), "-f", filepath.Join(s.Runtime, "tmux.conf")}
	cmd := exec.CommandContext(ctx, "tmux", append(base, args...)...)
	cmd.Env = cleanEnv()
	return cmd
}

func tmux(s Session, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	data, err := tmuxCommand(ctx, s, args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("tmux %s: %w (%s)", args[0], err, strings.TrimSpace(string(data)))
	}
	return strings.TrimSpace(string(data)), nil
}

func paneExited(s Session) bool {
	value, err := tmux(s, "display-message", "-p", "-t", s.Pane, "#{pane_dead}")
	return err == nil && value == "1"
}
