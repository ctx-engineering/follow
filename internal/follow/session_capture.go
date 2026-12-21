package follow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// enableSessionNetwork completes a real enrollment probe before releasing any
// application. A ready HTTP listener alone does not prove cgroup privileges.
func enableSessionNetwork(dir string, s *Session) error {
	if err := outsideCaptureScope(); err != nil {
		return err
	}
	setup, err := sessionSetup(*s)
	if err != nil {
		return err
	}
	name := setup.Config.DefaultNetwork
	if name == "" {
		name = "egress"
	}
	p, exists := setup.Config.Network[name]
	if p.Capture == "explicit" || (p.Capture == "" && exists && setup.Config.Version < 2) || len(p.CommandPrefix) != 0 {
		return fmt.Errorf("profile %s needs migration with follow setup --transparent --network %s", name, name)
	}
	if _, err := findNetworkBackend(); err != nil {
		return err
	}
	id, err := newID()
	if err != nil {
		return err
	}
	c := networkConfig{Schema: 1, ID: id, SessionID: s.ID, Direction: "outbound", Capture: transparentMode, Listen: "127.0.0.1:0", Backend: "mitmproxy " + networkBackendVersion, Created: now(), ExchangeProtocol: exchangeProtocol, BodyBytes: 64 << 10, MaxBytes: 64 << 20, TimeoutSeconds: 0, Streaming: true, Rules: networkRules{Schema: 1, DefaultAction: "observe", Rules: []networkRule{}}}
	if err = startManagedNetworkLocked(dir, name, c, "", io.Discard); err != nil {
		_ = terminateManagedNetworks(dir)
		return err
	}
	c, status, err := selectedNetwork(dir, name)
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		probe := exec.Command("/bin/true")
		probe.Env = os.Environ()
		var diagnostic bytes.Buffer
		err = runTransparent(ctx, c, status, probe, nil, io.Discard, &diagnostic)
		if err != nil && diagnostic.Len() > 0 {
			err = fmt.Errorf("%w: %s", err, strings.TrimSpace(diagnostic.String()))
		}
	}
	if err != nil {
		cleanupErr := terminateManagedNetworks(dir)
		_ = deactivateNetwork(s.Runtime, id)
		return errors.Join(fmt.Errorf("transparent enrollment: %w", err), cleanupErr)
	}
	s.AutoNetwork, s.NetworkStartup = name, "enabled"
	return nil
}

// Ignore windows are created by the tmux server, which must remain outside all
// Follow cgroups. Refuse nested captured servers rather than leak ignored I/O.
func outsideCaptureScope() error {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return err
	}
	for _, line := range strings.Split(string(b), "\n") {
		_, path, ok := strings.Cut(line, "::")
		if !ok {
			continue
		}
		for _, part := range strings.Split(path, "/") {
			if strings.HasPrefix(part, "follow_") {
				return errors.New("nested Follow capture scope; start this session from an outside terminal")
			}
		}
	}
	return nil
}

func launchSessionShell(dir string, argv []string, stdin *os.File, out, stderr io.Writer) error {
	s, err := loadSession(dir)
	if err != nil {
		return err
	}
	if err = prepareIgnoreShims(s, dir); err != nil {
		return err
	}
	for _, name := range s.IgnoreCommands {
		if filepath.Base(argv[0]) == name {
			return launchIgnored(dir, s.Command, stdin, out, stderr)
		}
	}
	env := os.Environ()
	if len(s.IgnoreCommands) > 0 {
		path := filepath.Join(captureRuntime(s), "ignore-bin") + ":" + os.Getenv("PATH")
		env = mergeEnvironment(env, map[string]*string{"PATH": &path})
	}
	if s.AutoNetwork != "" {
		parentDir := dir
		if s.ParentID != "" {
			parentDir = filepath.Dir(filepath.Dir(dir))
		}
		c, status, err := selectedNetwork(parentDir, s.AutoNetwork)
		if err != nil {
			return fmt.Errorf("automatic capture: %w", err)
		}
		p := networkProfile{Capture: transparentMode}
		if c.Profile != nil {
			p = *c.Profile
		}
		routed := mergeEnvironment(env, profileEnvironment(p, status, c.Direction))
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env = routed
		return runTransparent(context.Background(), c, status, cmd, stdin, out, stderr, func(applied []string) error {
			return saveCaptureEnvironment(captureRuntime(s), env, applied)
		})
	}
	// Replace the gate process to preserve normal terminal/job-control behavior.
	for _, pair := range env {
		k, v, _ := strings.Cut(pair, "=")
		_ = os.Setenv(k, v)
	}
	path, err := exec.LookPath(argv[0])
	if err != nil {
		return err
	}
	return syscall.Exec(path, argv, env)
}

func envMap(env []string) map[string]string {
	m := map[string]string{}
	for _, p := range env {
		k, v, _ := strings.Cut(p, "=")
		m[k] = v
	}
	return m
}
func saveCaptureEnvironment(runtime string, before, after []string) error {
	a, b := envMap(before), envMap(after)
	changes := map[string]originalVariable{}
	for k, v := range a {
		if next, ok := b[k]; !ok || next != v {
			old := originalVariable{Present: true, Exported: true, Value: v}
			if ok {
				copy := next
				old.Applied = &copy
			}
			changes[k] = old
		}
	}
	for k, v := range b {
		if _, ok := a[k]; !ok {
			copy := v
			changes[k] = originalVariable{Applied: &copy}
		}
	}
	return atomicJSON(filepath.Join(runtime, "capture-environment.json"), changes)
}
func restoreCaptureEnvironment(runtime string, env []string) ([]string, error) {
	var changes map[string]originalVariable
	if err := readJSON(filepath.Join(runtime, "capture-environment.json"), &changes); err != nil {
		if os.IsNotExist(err) {
			return env, nil
		}
		return nil, err
	}
	current := envMap(env)
	restore := map[string]*string{}
	for k, v := range changes {
		got, ok := current[k]
		if (v.Applied == nil && !ok) || (v.Applied != nil && ok && got == *v.Applied) {
			if v.Present {
				copy := v.Value
				restore[k] = &copy
			} else {
				restore[k] = nil
			}
		}
	}
	return mergeEnvironment(env, restore), nil
}

func validateSessionCapture(s Session) error {
	switch s.NetworkStartup {
	case "", "disabled", "unavailable":
		if s.AutoNetwork != "" {
			return errors.New("invalid automatic network metadata")
		}
	case "enabled":
		if validateAlias(s.AutoNetwork) != nil {
			return errors.New("invalid automatic network name")
		}
	default:
		return errors.New("invalid network startup state")
	}
	if s.IgnoreFile != "" && !filepath.IsAbs(s.IgnoreFile) {
		return errors.New("invalid ignore policy origin")
	}
	if len(s.IgnoreCommands) > 64 {
		return errors.New("too many retained ignore commands")
	}
	seen := map[string]bool{}
	for _, name := range s.IgnoreCommands {
		if !ignoreName.MatchString(name) || name == "follow" || name == "." || name == ".." || seen[name] {
			return errors.New("invalid retained ignore commands")
		}
		seen[name] = true
	}
	return nil
}
