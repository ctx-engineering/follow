package follow

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sessionCount(t *testing.T, root string) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(root, "sessions"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

func TestStartRejectsStrayArgumentsAndMissingCommands(t *testing.T) {
	root := filepath.Join(t.TempDir(), "state")
	work := t.TempDir()
	plain := filepath.Join(work, "plain.sh")
	if err := os.WriteFile(plain, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"stray word", []string{"session", "start"}, `unexpected argument "session"`},
		{"flag after word", []string{"session", "--alias", "kb"}, `unexpected argument "session"`},
		{"missing program", []string{"--", "definitely-not-a-follow-command"}, `"definitely-not-a-follow-command" not found in PATH`},
		{"relative missing", []string{"--cwd", work, "--", "./missing.sh"}, `"./missing.sh" is not an executable file`},
		{"not executable", []string{"--cwd", work, "--", "./plain.sh"}, `"./plain.sh" is not an executable file`},
		{"directory", []string{"--", work}, "is not an executable file"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			args := append([]string{"start", "--no-network", "--detach"}, c.args...)
			data, err := cli(root, args...)
			if err == nil || !strings.Contains(string(data), c.want) {
				t.Fatalf("want error containing %q, got %v: %s", c.want, err, data)
			}
			if n := sessionCount(t, root); n != 0 {
				t.Fatalf("rejected start created %d sessions", n)
			}
		})
	}
	// A relative executable resolves against --cwd, and an alias still parses before --.
	if err := os.Chmod(plain, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := cli(root, "start", "--no-network", "--detach", "--cwd", work, "--alias", "ok", "--", "./plain.sh")
	if err != nil {
		t.Fatalf("valid relative command rejected: %s %v", data, err)
	}
	t.Cleanup(func() { _, _ = cli(root, "terminate", "ok") })
}

func TestShellNewRejectsStrayArgumentsAndMissingCommands(t *testing.T) {
	s, _, root := fixture(t, "1048576", "sleep", "60")
	t.Cleanup(func() { _, _ = cli(root, "terminate", s.ID) })
	before := len(shellRows(t, root, s.ID))
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"api", "--detach"}, `flag "--detach" must come before positional arguments`},
		{[]string{"api", "session"}, `unexpected argument "session"`},
		{[]string{"api", "--", "definitely-not-a-follow-command"}, "not found in PATH"},
		{[]string{"--managed", "api", "--", "true"}, "omit startup argv"},
	}
	for _, c := range cases {
		args := append([]string{"shell", "new", "--session", s.ID, "--detach"}, c.args...)
		data, err := cli(root, args...)
		if err == nil || !strings.Contains(string(data), c.want) {
			t.Fatalf("%v: want %q, got %v: %s", c.args, c.want, err, data)
		}
	}
	if after := len(shellRows(t, root, s.ID)); after != before {
		t.Fatalf("rejected shell new changed shell count %d -> %d", before, after)
	}
	requireCLI(t, root, "shell", "new", "--session", s.ID, "--detach", "worker", "--", "sleep", "60")
}

func shellRows(t *testing.T, root, session string) []string {
	t.Helper()
	data := requireCLI(t, root, "shell", "list", session)
	return strings.Split(strings.TrimSpace(string(data)), "\n")
}
