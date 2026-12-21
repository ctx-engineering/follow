package follow

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// explicitCommand returns the startup argv that follows an explicit "--".
// A stray word or a flag placed after the positional arguments would otherwise
// become the shell's program, leaving a dead pane. Require the separator so that
// mistake is reported before any session or shell exists.
func explicitCommand(op string, extra []string, sawSeparator bool) ([]string, error) {
	if len(extra) == 0 || sawSeparator {
		return extra, nil
	}
	if strings.HasPrefix(extra[0], "-") {
		return nil, fmt.Errorf("%s: flag %q must come before positional arguments", op, extra[0])
	}
	return nil, fmt.Errorf("%s: unexpected argument %q; to run a program in the shell, put it after --", op, extra[0])
}

// checkStartCommand verifies that argv[0] can be executed before Follow creates
// a recording or shell around it. Relative paths resolve against the shell's
// working directory; bare names use the current PATH, which the shell inherits.
func checkStartCommand(op, cwd string, argv []string) error {
	name := argv[0]
	if !strings.Contains(name, "/") {
		if _, err := exec.LookPath(name); err != nil {
			return fmt.Errorf("%s: command %q not found in PATH; nothing was created", op, name)
		}
		return nil
	}
	path := name
	if !filepath.IsAbs(path) {
		path = filepath.Join(cwd, path)
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s: command %q is not an executable file; nothing was created", op, name)
	}
	return nil
}
