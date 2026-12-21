package follow

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

func shellCommand(root string, args []string, stdin *os.File, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: follow shell new|exec|result|list|attach|terminate")
	}
	fs := flag.NewFlagSet("shell "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	target := fs.String("session", "", "session ID or alias (defaults to current)")
	detach, readOnly, asJSON, managed := false, false, false, false
	wait := time.Duration(0)
	requestID := ""
	cwd := "."
	switch args[0] {
	case "new":
		fs.BoolVar(&managed, "managed", false, "create an agent-controlled Bash worker; use shell exec")
		fs.BoolVar(&detach, "detach", false, "create without attaching")
		fs.StringVar(&cwd, "cwd", ".", "initial working directory")
	case "list":
		fs.BoolVar(&asJSON, "json", false, "structured shell status")
	case "attach":
		fs.BoolVar(&readOnly, "read-only", false, "view without input")
	case "terminate":
	case "exec", "result":
		fs.DurationVar(&wait, "wait", 0, "wait for a recorded return, up to 5m; timeout never cancels the command")
		if args[0] == "exec" {
			fs.StringVar(&requestID, "request-id", "", "24-hex retry identity; reuse only with identical argv")
		}
	default:
		return fmt.Errorf("unknown shell command %q", args[0])
	}
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if wait < 0 || wait > 5*time.Minute {
		return errors.New("wait must be between 0 and 5m")
	}
	rest := fs.Args()
	if args[0] == "list" && len(rest) == 1 && *target == "" {
		*target = rest[0]
		rest = nil
	}
	dir, err := resolveSession(root, *target, true)
	if err != nil {
		return err
	}
	if args[0] == "exec" || args[0] == "result" {
		return managedShellCommand(dir, args[0], rest, requestID, wait, stdout)
	}
	if args[0] == "list" {
		if len(rest) != 0 {
			return errors.New("usage: follow shell list [--json] [SESSION]")
		}
		s, err := loadSession(dir)
		if err != nil {
			return err
		}
		m, err := members(dir, s)
		if err != nil {
			return err
		}
		type row struct {
			CommandState string  `json:"command_state,omitempty"`
			Session      Session `json:"shell"`
			Process      string  `json:"process"`
			Recording    string  `json:"recording"`
			Bytes        int64   `json:"bytes"`
			Current      bool    `json:"current"`
		}
		rows := []row{}
		for _, ref := range m.Shells {
			child, e := loadMember(dir, s, ref)
			if e != nil {
				return e
			}
			i, e := inspectSingle(memberDir(dir, ref), false)
			if e != nil {
				return e
			}
			current := os.Getenv("FOLLOW_SHELL") == child.ID
			commandState := ""
			if child.Managed {
				commandState = "unavailable"
				if r, e := managedRPC(child, "managed-result", nil, time.Second); e == nil {
					commandState = "not-ready"
					if r.ManagedReady {
						commandState = "ready"
					}
					if r.ManagedBusy {
						commandState = "busy"
					}
				}
			}
			rows = append(rows, row{CommandState: commandState, Session: child, Process: shellProcess(child), Recording: i.State, Bytes: i.Bytes, Current: current})
			if !asJSON {
				prefix := " "
				if current {
					prefix = "*"
				}
				fmt.Fprintf(stdout, "%s %s\n", prefix, shellLine(child, i))
			}
		}
		if asJSON {
			return json.NewEncoder(stdout).Encode(rows)
		}
		return nil
	}
	if len(rest) == 0 {
		return errors.New("provide a shell name or ID")
	}
	name := rest[0]
	if args[0] == "new" {
		if !detach && !isTerminal(stdin) {
			return errors.New("shell new requires a terminal; use --detach")
		}
		command := rest[1:]
		separator := len(command) > 0 && command[0] == "--"
		if separator {
			command = command[1:]
		}
		if managed && len(rest) != 1 {
			return errors.New("managed shells take commands through shell exec; omit startup argv")
		}
		command, err := explicitCommand("shell new", command, separator)
		if err != nil {
			return err
		}
		if len(command) == 0 {
			command = []string{"bash", "-i"}
		}
		if managed {
			command = []string{"bash", "--noprofile", "--norc"}
		}
		if err := checkStartCommand("shell new", cwd, command); err != nil {
			return err
		}
		s, err := newShellMode(dir, name, cwd, command, managed)
		if err != nil {
			return err
		}
		if detach {
			return json.NewEncoder(stdout).Encode(s)
		}
		fmt.Fprintf(stderr, "Created shell %s (%s)\n", s.ShellName, s.ID)
		return attachShell(s, managed, stdin, stdout, stderr)
	}
	if len(rest) != 1 {
		return errors.New("provide exactly one shell name or ID")
	}
	s, childDir, err := findShell(dir, name)
	if err != nil {
		return err
	}
	if args[0] == "attach" {
		return attachShell(s, readOnly, stdin, stdout, stderr)
	}
	if err := terminateShell(dir, childDir); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Shell %s terminated; evidence retained\n", name)
	return nil
}

// terminateShell stops one shell's recording, then closes only its terminal.
func terminateShell(dir, childDir string) error {
	unlock, err := fileLock(filepath.Join(dir, ".session.lock"))
	if err != nil {
		return err
	}
	_, stopErr := stopSingle(childDir)
	unlock()
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "_terminate-shell", childDir)
	cmd.Env = cleanEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if data, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("terminate shell: %w (%s)", err, data)
	}
	return stopErr
}
