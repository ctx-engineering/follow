package follow

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed bash_env.sh
var bashEnvironment string

type environmentActivation struct {
	Capture  string             `json:"capture,omitempty"`
	Revision string             `json:"revision"`
	SourceID string             `json:"source_id,omitempty"`
	Name     string             `json:"name,omitempty"`
	Runtime  string             `json:"runtime,omitempty"`
	Values   map[string]*string `json:"values"`
}
type originalVariable struct {
	Present  bool    `json:"present"`
	Exported bool    `json:"exported"`
	Value    string  `json:"value"`
	Applied  *string `json:"applied"`
}
type shellEnvironmentState struct {
	Revision string                      `json:"revision"`
	Status   string                      `json:"status"`
	Original map[string]originalVariable `json:"original"`
}

func activateNetwork(s Session, c networkConfig, status managedNetworkStatus) error {
	revision, err := newID()
	if err != nil {
		return err
	}
	p := networkProfile{}
	if c.Profile != nil {
		p = *c.Profile
	}
	values := profileEnvironment(p, status, c.Direction)
	if c.Capture == transparentMode {
		values = map[string]*string{}
	}
	return atomicJSON(filepath.Join(s.Runtime, "environment.json"), environmentActivation{Capture: c.Capture, Revision: revision, SourceID: c.ID, Name: c.Name, Runtime: c.Runtime, Values: values})
}
func deactivateNetwork(runtime, id string) error {
	var a environmentActivation
	if err := readJSON(filepath.Join(runtime, "environment.json"), &a); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	if a.SourceID != id {
		return nil
	}
	revision, err := newID()
	if err != nil {
		return err
	}
	return atomicJSON(filepath.Join(runtime, "environment.json"), environmentActivation{Revision: revision, Values: map[string]*string{}})
}
func environmentRead(runtime string, out io.Writer) error {
	var a environmentActivation
	if err := readJSON(filepath.Join(runtime, "environment.json"), &a); os.IsNotExist(err) {
		fmt.Fprint(out, "none\x00")
		return nil
	} else if err != nil {
		return err
	}
	if !idPattern.MatchString(a.Revision) || len(a.Values) > 64 {
		return errors.New("invalid environment activation")
	}
	if a.SourceID != "" {
		if _, err := requestManaged(networkConfig{ID: a.SourceID, Runtime: a.Runtime}, "status", 100*time.Millisecond); err != nil {
			// A socket failure alone does not prove the proxy is gone.
			release, lockErr := nonblockingLock(filepath.Join(runtime, "evidence", "network", a.SourceID, ".network.lock"), false)
			if lockErr != nil {
				return errors.New("proxy state unconfirmed; existing routing retained")
			}
			release()
			fmt.Fprint(out, "unavailable-"+a.Revision+"\x00")
			return nil
		}
	}
	keys := []string{}
	for k, v := range a.Values {
		if !routingVariable(k) || (v != nil && (len(*v) > 8192 || strings.ContainsRune(*v, 0))) {
			return errors.New("invalid routing environment")
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b bytes.Buffer
	fmt.Fprint(&b, a.Revision, "\x00")
	for _, k := range keys {
		v := a.Values[k]
		if v == nil {
			fmt.Fprint(&b, k, "\x00unset\x00\x00")
		} else {
			fmt.Fprint(&b, k, "\x00set\x00", *v, "\x00")
		}
	}
	_, err := out.Write(b.Bytes())
	return err
}
func environmentSave(runtime, revision, status string, input io.Reader) error {
	if (!idPattern.MatchString(revision) && revision != "none" && !strings.HasPrefix(revision, "unavailable-")) || (status != "applied" && status != "conflict") {
		return errors.New("invalid environment acknowledgment")
	}
	b, err := io.ReadAll(io.LimitReader(input, 128<<10))
	if err != nil {
		return err
	}
	fields := bytes.Split(b, []byte{0})
	if len(fields) > 513 || len(fields)%7 != 1 || len(fields[len(fields)-1]) != 0 {
		return errors.New("invalid environment baseline")
	}
	state := shellEnvironmentState{Revision: revision, Status: status, Original: map[string]originalVariable{}}
	for i := 0; i+6 < len(fields); i += 7 {
		k := string(fields[i])
		if !routingVariable(k) {
			return errors.New("invalid baseline variable")
		}
		v := originalVariable{Present: string(fields[i+1]) == "1", Exported: string(fields[i+2]) == "1", Value: string(fields[i+3])}
		if string(fields[i+4]) == "set" {
			s := string(fields[i+5])
			v.Applied = &s
		}
		state.Original[k] = v
	}
	return atomicJSON(filepath.Join(runtime, "environment-state.json"), state)
}

// Restore only variables still equal to Follow's assigned value. Never drop
// unrelated user proxy settings or authentication from an agent subprocess.
func withoutFollowEnvironment(base []string) []string {
	root, err := dataRoot()
	if err != nil {
		return base
	}
	dir, err := resolveSession(root, "", true)
	if err != nil {
		return base
	}
	s, _, err := findShell(dir, os.Getenv("FOLLOW_SHELL"))
	if err != nil {
		return base
	}
	var state shellEnvironmentState
	if readJSON(filepath.Join(captureRuntime(s), "environment-state.json"), &state) != nil {
		return base
	}
	current := map[string]string{}
	for _, item := range base {
		k, v, _ := strings.Cut(item, "=")
		current[k] = v
	}
	restore := map[string]*string{}
	for k, v := range state.Original {
		value, ok := current[k]
		if (v.Applied == nil && !ok) || (v.Applied != nil && ok && value == *v.Applied) {
			if v.Present && v.Exported {
				s := v.Value
				restore[k] = &s
			} else {
				restore[k] = nil
			}
		}
	}
	return mergeEnvironment(base, restore)
}
func selectedNetwork(dir, name string) (networkConfig, managedNetworkStatus, error) {
	s, err := loadSession(dir)
	if err != nil {
		return networkConfig{}, managedNetworkStatus{}, err
	}
	if name == "" {
		var a environmentActivation
		if readJSON(filepath.Join(s.Runtime, "environment.json"), &a) == nil {
			name = a.SourceID
		}
	}
	m, err := readNetworkMembers(dir, s)
	if err != nil {
		return networkConfig{}, managedNetworkStatus{}, err
	}
	for _, ref := range m.Sources {
		if ref.Name == name || ref.ID == name {
			c, err := sourceConfig(dir, s, ref)
			if err != nil {
				return c, managedNetworkStatus{}, err
			}
			status, err := requestManaged(c, "status", time.Second)
			return c, status, err
		}
	}
	return networkConfig{}, managedNetworkStatus{}, errors.New("select a running proxy with --network NAME or follow network use NAME")
}
func runWithNetwork(args []string, stdin *os.File, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	session := fs.String("session", "", "session ID or alias")
	name := fs.String("network", "", "proxy name (default: active source)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("usage: follow run [--network NAME] -- COMMAND ARGS...")
	}
	root, err := dataRoot()
	if err != nil {
		return err
	}
	dir, err := resolveSession(root, *session, true)
	if err != nil {
		return err
	}
	c, status, err := selectedNetwork(dir, *name)
	if err != nil {
		return err
	}
	p := networkProfile{}
	if c.Profile != nil {
		p = *c.Profile
	}
	command := []string{}
	for _, v := range p.CommandPrefix {
		command = append(command, expandProxy(v, status))
	}
	command = append(command, fs.Args()...)
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Env = mergeEnvironment(withoutFollowEnvironment(os.Environ()), profileEnvironment(p, status, c.Direction))
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, out, stderr
	if c.Capture == transparentMode {
		return runTransparent(context.Background(), c, status, cmd, stdin, out, stderr)
	}
	if err := cmd.Run(); err != nil {
		var e *exec.ExitError
		if errors.As(err, &e) {
			return commandExit(e.ExitCode())
		}
		return err
	}
	return nil
}

type commandExit int

func (e commandExit) Error() string { return "command exited with status " + strconv.Itoa(int(e)) }

func printEnvironmentStatus(s Session, out io.Writer) {
	var a environmentActivation
	if readJSON(filepath.Join(s.Runtime, "environment.json"), &a) != nil || a.SourceID == "" {
		return
	}
	if a.Capture == transparentMode {
		if s.AutoNetwork == a.Name {
			fmt.Fprintf(out, "Active capture: %s; session shells and descendants enroll automatically\n", a.Name)
			return
		}
		fmt.Fprintf(out, "Active capture: %s; use follow run to enroll applications and descendants\n", a.Name)
		return
	}
	fmt.Fprintf(out, "Active routing: %s; applies when each supported shell next displays its prompt\n", a.Name)
	root, err := dataRoot()
	if err != nil {
		return
	}
	dir, err := sessionDir(root, s.ID)
	if err != nil {
		return
	}
	m, err := members(dir, s)
	if err != nil {
		return
	}
	for _, ref := range m.Shells {
		child, err := loadMember(dir, s, ref)
		if err != nil {
			continue
		}
		status := "unavailable"
		if child.EnvironmentProtocol != "" {
			status = "pending"
			var state shellEnvironmentState
			if readJSON(filepath.Join(captureRuntime(child), "environment-state.json"), &state) == nil && state.Revision == a.Revision {
				status = state.Status
			}
		}
		fmt.Fprintf(out, "  shell %s: %s\n", ref.Name, status)
	}
}

// Run a bounded check command in its own process group so a timeout does not
// leave a helper's grandchildren behind. Agent sessions use an ordinary TTY.
func killCommandGroup(cmd *exec.Cmd) error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
