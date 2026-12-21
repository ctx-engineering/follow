package follow

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type terminalClient struct {
	Name, Pane, Session string
	PID                 int
	ReadOnly            bool
}

func terminalClients(s Session) ([]terminalClient, error) {
	data, err := tmux(s, "list-clients", "-F", "#{client_name}\t#{pane_id}\t#{client_pid}\t#{client_readonly}\t#{session_name}")
	if err != nil {
		return nil, err
	}
	var clients []terminalClient
	for _, line := range strings.Split(data, "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 5 {
			return nil, errors.New("invalid tmux client response")
		}
		pid, err := strconv.Atoi(fields[2])
		if err != nil {
			return nil, err
		}
		clients = append(clients, terminalClient{Name: fields[0], Pane: fields[1], PID: pid, ReadOnly: fields[3] == "1", Session: fields[4]})
	}
	return clients, nil
}

// disableManagedInput turns off tmux input for an agent-managed pane. Keys,
// pastes and send-keys are then dropped by tmux for every client, while key
// bindings, copy mode and selections still work. Managed commands arrive over
// the private socket, never as terminal input.
func disableManagedInput(s Session) error {
	if !s.Managed {
		return nil
	}
	if _, err := tmux(s, "select-pane", "-d", "-t", s.Pane, ";", "set-option", "-w", "-t", s.Pane, "@follow_shell", s.ShellName+" (agent-managed: view only)"); err != nil {
		return fmt.Errorf("cannot disable input for managed shell: %w", err)
	}
	return nil
}

func attachShell(s Session, readOnly bool, stdin *os.File, stdout, stderr io.Writer) error {
	// Managed shells have input disabled, so any client is only a viewer.
	if err := disableManagedInput(s); err != nil {
		return err
	}
	if !isTerminal(stdin) {
		return errors.New("attach requires a terminal")
	}
	if _, err := os.Stat(s.Runtime); err != nil {
		return errors.New("session runtime is unavailable; the shell may already be terminated")
	}
	unlock, err := fileLock(filepath.Join(s.Runtime, ".clients.lock"))
	if err != nil {
		return err
	}
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()
	clients, err := terminalClients(s)
	if err != nil {
		return err
	}
	current := ""
	// Only switch a unique writable client looking at the invoking pane on
	// this private server. Never select an unrelated user's terminal.
	inside := strings.HasPrefix(os.Getenv("TMUX"), filepath.Join(s.Runtime, "tmux.sock")+",") && os.Getenv("TMUX_PANE") != ""
	if inside {
		for _, c := range clients {
			if c.Pane == os.Getenv("TMUX_PANE") && !c.ReadOnly {
				if current != "" {
					return errors.New("ambiguous current client; detach and attach from another terminal")
				}
				current = c.Name
			}
		}
		if current == "" {
			return errors.New("no writable client for the current shell; attach from another terminal")
		}
	}
	if !readOnly && !s.Managed {
		for _, c := range clients {
			if c.Session == tmuxSession(s) && !c.ReadOnly && c.Name != current {
				return errors.New("shell already has a writable attachment; use --read-only or detach its current client")
			}
		}
	}
	if inside {
		if _, err := tmux(s, "switch-client", "-c", current, "-t", tmuxSession(s)); err != nil {
			return err
		}
		if readOnly {
			_, err = tmux(s, "refresh-client", "-t", current, "-f", "read-only,ignore-size")
		}
		return err
	}
	args := []string{"attach-session", "-t", tmuxSession(s)}
	if readOnly {
		args = append(args, "-r")
	}
	cmd := tmuxCommand(context.Background(), s, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	if err = cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case err = <-done:
			unlock()
			locked = false
			return attachmentExit(s, err)
		default:
		}
		clients, e := terminalClients(s)
		if e == nil {
			for _, c := range clients {
				if c.PID == cmd.Process.Pid {
					unlock()
					locked = false
					return attachmentExit(s, <-done)
				}
			}
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			<-done
			return errors.New("terminal attachment did not become ready")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func attachmentExit(s Session, err error) error {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if _, e := os.Stat(s.Runtime); errors.Is(e, os.ErrNotExist) {
				return nil
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	return err
}

func shellProcess(s Session) string {
	// tmux 3.5 prints nothing and exits 0 for a vanished pane, so require the
	// response to name the queried pane.
	status, err := tmux(s, "display-message", "-p", "-t", s.Pane, "#{pane_id} #{pane_dead}")
	id, dead, _ := strings.Cut(strings.TrimSpace(status), " ")
	if err != nil || id != s.Pane {
		return "unavailable"
	}
	if dead == "1" {
		return "exited"
	}
	return "running"
}

func shellLine(s Session, i Inspection) string {
	return fmt.Sprintf("%s\t%s\tprocess=%s\trecording=%s\t%d bytes", s.ShellName, s.ID, shellProcess(s), i.State, i.Bytes)
}

// switchClientTo moves an existing client of this private server to the target
// shell, applying the same exclusivity rules as follow shell attach.
func switchClientTo(s Session, client string, readOnly bool) error {
	if err := disableManagedInput(s); err != nil {
		return err
	}
	unlock, err := fileLock(filepath.Join(s.Runtime, ".clients.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	clients, err := terminalClients(s)
	if err != nil {
		return err
	}
	found := false
	for _, c := range clients {
		if c.Name == client {
			found = true
			continue
		}
		if !readOnly && !s.Managed && c.Session == tmuxSession(s) && !c.ReadOnly {
			return errors.New("shell already has a writable attachment; detach its other client first")
		}
	}
	if !found {
		return errors.New("terminal client is no longer attached")
	}
	_, err = tmux(s, "switch-client", "-c", client, "-t", tmuxSession(s))
	return err
}
