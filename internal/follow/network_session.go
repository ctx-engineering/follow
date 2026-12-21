package follow

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"time"
)

type networkRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type networkMembers struct {
	Schema    int          `json:"schema"`
	SessionID string       `json:"session_id"`
	Sources   []networkRef `json:"sources"`
}
type networkMemberFinal struct {
	networkRef
	FinalSHA256 string `json:"final_sha256"`
}
type managedNetworkInspection struct {
	networkRef
	Capture    networkInspection `json:"capture"`
	ProxyState string            `json:"proxy_state"`
}
type managedNetworkStatus struct {
	Listen6     string `json:"listen6,omitempty"`
	CaptureMode string `json:"capture_mode,omitempty"`
	ID          string `json:"id"`
	Capture     string `json:"capture"`
	Listen      string `json:"listen"`
	CA          string `json:"ca"`
	Error       string `json:"error,omitempty"`
}
type networkLaunch struct {
	Directory  string        `json:"directory"`
	Config     networkConfig `json:"config"`
	UpstreamCA string        `json:"upstream_ca"`
}

func networkSourceDir(dir string, ref networkRef) string {
	return filepath.Join(dir, "network", ref.ID)
}
func readNetworkMembers(dir string, s Session) (networkMembers, error) {
	m := networkMembers{Schema: 1, SessionID: s.ID, Sources: []networkRef{}}
	if s.Schema < 8 {
		return m, nil
	}
	if err := readJSON(filepath.Join(dir, "networks.json"), &m); err != nil {
		return m, err
	}
	if m.Schema != 1 || m.SessionID != s.ID || m.Sources == nil || len(m.Sources) > 8 {
		return m, errors.New("invalid network membership")
	}
	names, ids := map[string]bool{}, map[string]bool{}
	for _, r := range m.Sources {
		if !idPattern.MatchString(r.ID) || validateAlias(r.Name) != nil || names[r.Name] || ids[r.ID] {
			return m, errors.New("invalid network source identity")
		}
		names[r.Name], ids[r.ID] = true, true
	}
	return m, nil
}
func sourceConfig(dir string, s Session, r networkRef) (networkConfig, error) {
	var c networkConfig
	err := strictNetworkJSON(filepath.Join(networkSourceDir(dir, r), "config.json"), &c)
	if err == nil && c.Profile != nil {
		err = validateConfig(followConfig{Version: 1, Network: map[string]networkProfile{r.Name: *c.Profile}})
	}
	if err == nil && (c.ID != r.ID || c.Name != r.Name || c.SessionID != s.ID || c.Runtime != filepath.Join(s.Runtime, "net-"+r.ID)) {
		err = errors.New("network source metadata differs from membership")
	}
	return c, err
}
func requestManaged(c networkConfig, action string, timeout time.Duration) (managedNetworkStatus, error) {
	var r managedNetworkStatus
	conn, err := net.DialTimeout("unix", filepath.Join(c.Runtime, "control.sock"), timeout)
	if err != nil {
		return r, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if err = json.NewEncoder(conn).Encode(map[string]string{"action": action}); err != nil {
		return r, err
	}
	err = json.NewDecoder(io.LimitReader(conn, 8192)).Decode(&r)
	if err == nil && r.ID != c.ID {
		err = errors.New("network control identity mismatch")
	}
	if err == nil && r.Error != "" {
		err = errors.New(r.Error)
	}
	return r, err
}
func freezeAdapter(c networkConfig) error {
	conn, err := net.DialTimeout("unix", filepath.Join(c.Runtime, "adapter.sock"), time.Second)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(7 * time.Second))
	if err = json.NewEncoder(conn).Encode(map[string]string{"action": "freeze"}); err != nil {
		return err
	}
	var r struct {
		Frozen bool `json:"frozen"`
	}
	if err = json.NewDecoder(io.LimitReader(conn, 1024)).Decode(&r); err != nil {
		return err
	}
	if !r.Frozen {
		return errors.New("capture freeze unconfirmed")
	}
	return nil
}
func serveManagedNetwork(dir string, c networkConfig, cancel context.CancelFunc) (func(), error) {
	listener, err := net.Listen("unix", filepath.Join(c.Runtime, "control.sock"))
	if err != nil {
		return nil, err
	}
	_ = os.Chmod(filepath.Join(c.Runtime, "control.sock"), 0600)
	slots := make(chan struct{}, 8)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			select {
			case slots <- struct{}{}:
			default:
				conn.Close()
				continue
			}
			go func() {
				defer func() { <-slots }()
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(12 * time.Second))
				var req struct {
					Action string `json:"action"`
				}
				if json.NewDecoder(io.LimitReader(conn, 1024)).Decode(&req) != nil {
					return
				}
				r := managedNetworkStatus{ID: c.ID, Capture: "recording"}
				var ready struct {
					Listen  string `json:"listen"`
					Listen6 string `json:"listen6"`
					CA      string `json:"ca"`
				}
				_ = readJSON(filepath.Join(dir, "ready.json"), &ready)
				r.Listen, r.CA = ready.Listen, ready.CA
				r.Listen6, r.CaptureMode = ready.Listen6, c.Capture
				var final networkFinal
				finalErr := readJSON(filepath.Join(dir, "final.json"), &final)
				if finalErr == nil {
					r.Capture = final.State
				}
				switch req.Action {
				case "status":
				case "freeze", "terminate":
					if os.IsNotExist(finalErr) {
						if err := freezeAdapter(c); err != nil {
							r.Error = err.Error()
						} else {
							deadline := time.Now().Add(2 * time.Second)
							for time.Now().Before(deadline) {
								if readJSON(filepath.Join(dir, "final.json"), &final) == nil {
									r.Capture = final.State
									break
								}
								time.Sleep(20 * time.Millisecond)
							}
							if r.Capture == "recording" {
								r.Error = "capture finalization not confirmed"
							}
						}
					} else if finalErr != nil {
						r.Error = "network final manifest is invalid"
					}
					if req.Action == "terminate" {
						defer cancel() // Deliver the acknowledgment before the supervisor exits.
					}
				default:
					r.Error = "unknown network control action"
				}
				_ = json.NewEncoder(conn).Encode(r)
			}()
		}
	}()
	return func() { _ = listener.Close() }, nil
}

func startManagedNetwork(dir, name string, c networkConfig, ca string, out io.Writer) error {
	unlock, err := fileLock(filepath.Join(dir, ".session.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	return startManagedNetworkLocked(dir, name, c, ca, out)
}

// The caller owns .session.lock, including initial automatic session startup.
func startManagedNetworkLocked(dir, name string, c networkConfig, ca string, out io.Writer) error {
	if validateAlias(name) != nil {
		return errors.New("invalid network source name")
	}
	s, err := loadSession(dir)
	if err != nil {
		return err
	}
	if s.Schema < 8 {
		return errors.New("managed proxies require a fresh schema-8 Follow session")
	}
	if _, err := os.Stat(filepath.Join(dir, "recording-stop.json")); !os.IsNotExist(err) {
		return errors.New("session is stopping or stopped; new proxies cannot join")
	}
	m, err := readNetworkMembers(dir, s)
	if err != nil {
		return err
	}
	if len(m.Sources) >= 8 {
		return errors.New("session network source limit is eight")
	}
	for _, r := range m.Sources {
		if r.Name == name {
			return errors.New("network source name is already reserved")
		}
	}
	setup, err := sessionSetup(s)
	if err != nil {
		return err
	}
	profile, profileExists := setup.Config.Network[name]
	if c.Direction == "outbound" {
		if c.Capture == "" {
			c.Capture = profile.Capture
		}
		if c.Capture == "" {
			c.Capture = "explicit"
			if !profileExists && setup.Config.Version == 2 {
				c.Capture = transparentMode
			}
		}
		profile.Capture = c.Capture
		if c.Ports == nil {
			c.Ports = profile.Ports
		}
		if c.Bypass == nil {
			c.Bypass = profile.Bypass
		}
		if c.Capture == transparentMode && len(c.Ports) == 0 {
			c.Ports = []int{80, 443}
		}
		profile.Ports, profile.Bypass = c.Ports, c.Bypass
		if err := validateConfig(followConfig{Version: 2, Network: map[string]networkProfile{name: profile}}); err != nil {
			return err
		}
	}
	if s.Schema >= 9 {
		c.Profile, c.SetupSources = &profile, setup.Sources
	}
	c.Name, c.Runtime = name, filepath.Join(s.Runtime, "net-"+c.ID)
	if err := privateDir(c.Runtime); err != nil {
		return err
	}
	if err := privateDir(filepath.Join(dir, "network")); err != nil {
		return err
	}
	ref := networkRef{ID: c.ID, Name: name}
	m.Sources = append(m.Sources, ref)
	if err := atomicJSON(filepath.Join(dir, "networks.json"), m); err != nil {
		return err
	}
	launch := networkLaunch{Directory: networkSourceDir(dir, ref), Config: c, UpstreamCA: ca}
	path := filepath.Join(c.Runtime, "launch.json")
	if err := atomicJSON(path, launch); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	log, err := os.OpenFile(filepath.Join(c.Runtime, "manager.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer log.Close()
	done, kill, err := launchNetworkSupervisor(s, c, exe, path, log)
	if err != nil {
		return err
	}
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-done:
			return fmt.Errorf("network source %s failed to start; inspect %s", name, filepath.Join(c.Runtime, "manager.log"))
		default:
		}
		status, err := requestManaged(c, "status", 200*time.Millisecond)
		if err == nil && status.Listen != "" {
			if s.Schema >= 9 && c.Direction == "outbound" && name == setup.Config.DefaultNetwork && (setup.Config.AutoEnv == nil || *setup.Config.AutoEnv) {
				if err := activateNetwork(s, c, status); err != nil {
					return fmt.Errorf("proxy started but shell activation failed: %w", err)
				}
			}
			activation := "not-selected"
			var active environmentActivation
			if readJSON(filepath.Join(s.Runtime, "environment.json"), &active) == nil && active.SourceID == c.ID {
				activation = "pending-next-prompt"
				if c.Capture == transparentMode {
					activation = "follow-run-required"
				}
			}
			return json.NewEncoder(out).Encode(struct {
				managedNetworkStatus
				Name         string `json:"name"`
				Directory    string `json:"directory"`
				ShellRouting string `json:"shell_routing"`
				UseFollowRun bool   `json:"use_follow_run,omitempty"`
			}{status, ref.Name, launch.Directory, activation, len(profile.CommandPrefix) > 0 || c.Capture == transparentMode})
		}
		time.Sleep(25 * time.Millisecond)
	}
	kill()
	<-done
	return errors.New("proxy startup timed out; source remains registered as incomplete")
}

// A proxy must never inherit a recorded shell's transparent route: its own
// upstream sockets would otherwise be redirected back into a proxy. Ask the
// uncaptured tmux server to launch it in a private infrastructure session.
func launchNetworkSupervisor(s Session, c networkConfig, exe, path string, log *os.File) (<-chan error, func(), error) {
	done := make(chan error, 1)
	if outsideCaptureScope() == nil {
		cmd := exec.Command(exe, "_network", path)
		cmd.Env = cleanEnv()
		cmd.Stdout, cmd.Stderr = log, log
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return nil, nil, err
		}
		go func() { done <- cmd.Wait() }()
		return done, func() { _ = cmd.Process.Kill() }, nil
	}
	name := "network-" + c.ID
	pane, err := tmux(s, "new-session", "-d", "-s", name, "-P", "-F", "#{pane_id}",
		"bash", "--noprofile", "--norc", "-c", `exec "$1" _network "$2" >>"$3" 2>&1`, "follow-network", exe, path, log.Name())
	if err != nil {
		return nil, nil, err
	}
	_, _ = tmux(s, "set-option", "-w", "-t", pane, "remain-on-exit", "off")
	kill := func() { _, _ = tmux(s, "kill-session", "-t", name) }
	go func() {
		defer kill()
		for {
			dead, e := tmux(s, "display-message", "-p", "-t", pane, "#{pane_dead}")
			if e != nil || dead == "1" {
				done <- e
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	return done, kill, nil
}

func freezeManagedSources(dir string, s Session) ([]networkMemberFinal, string, error) {
	m, err := readNetworkMembers(dir, s)
	if err != nil {
		return nil, "", err
	}
	if s.Schema < 8 {
		return nil, "", nil
	}
	var frozen networkMembers
	if err := readJSON(filepath.Join(dir, "network-stop.json"), &frozen); os.IsNotExist(err) {
		if err := atomicJSON(filepath.Join(dir, "network-stop.json"), m); err != nil {
			return nil, "", err
		}
	} else if err != nil || !reflect.DeepEqual(frozen, m) {
		return nil, "", errors.New("network membership differs from stop boundary")
	}
	finals := []networkMemberFinal{}
	var failures []error
	for _, ref := range m.Sources {
		c, err := sourceConfig(dir, s, ref)
		if err == nil {
			if _, e := os.Stat(filepath.Join(networkSourceDir(dir, ref), "final.json")); os.IsNotExist(e) {
				_, err = requestManaged(c, "freeze", 10*time.Second)
			}
		}
		if err == nil {
			var i networkInspection
			i, err = inspectNetwork(networkSourceDir(dir, ref), false)
			if err == nil && i.State != "stopped" {
				err = fmt.Errorf("network source %s is %s", ref.Name, i.State)
			}
		}
		if err != nil {
			failures = append(failures, err)
		}
		hash, _, e := digest(filepath.Join(networkSourceDir(dir, ref), "final.json"))
		if e != nil {
			failures = append(failures, e)
		}
		finals = append(finals, networkMemberFinal{networkRef: ref, FinalSHA256: hash})
	}
	hash, _, err := digest(filepath.Join(dir, "networks.json"))
	if err != nil {
		failures = append(failures, err)
	}
	return finals, hash, errors.Join(failures...)
}

// A successful control reply is not proof of process exit. Wait for the
// supervisor's lifetime lock, which is released only after its backend exits.
func terminateManagedSource(dir string, c networkConfig) error {
	if err := cleanupTransparent(c); err != nil {
		return err
	}
	_, controlErr := requestManaged(c, "terminate", 10*time.Second)
	if controlErr == nil {
		controlErr = errors.New("supervisor still holds its lifetime lock")
	}
	deadline := time.Now().Add(7 * time.Second)
	for time.Now().Before(deadline) {
		release, err := nonblockingLock(filepath.Join(dir, ".network.lock"), false)
		if err == nil {
			release()
			return nil
		}
		if os.IsNotExist(err) {
			return nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	return fmt.Errorf("proxy termination unconfirmed: %w", controlErr)
}

func terminateManagedNetworks(dir string) error {
	s, err := loadSession(dir)
	if err != nil {
		return err
	}
	m, err := readNetworkMembers(dir, s)
	if err != nil {
		return err
	}
	var failures []error
	for _, ref := range m.Sources {
		c, err := sourceConfig(dir, s, ref)
		if err != nil {
			// A registered launch may have failed before creating evidence.
			c = networkConfig{ID: ref.ID, Runtime: filepath.Join(s.Runtime, "net-"+ref.ID)}
		}
		if err := terminateManagedSource(networkSourceDir(dir, ref), c); err != nil {
			failures = append(failures, fmt.Errorf("proxy %s: %w", ref.Name, err))
		}
	}
	return errors.Join(failures...)
}

func inspectManagedSources(i *Inspection, dir string) (bool, error) {
	m, err := readNetworkMembers(dir, i.Session)
	if err != nil {
		return false, err
	}
	allDone := true
	for _, ref := range m.Sources {
		n := managedNetworkInspection{networkRef: ref, ProxyState: "unavailable"}
		c, e := sourceConfig(dir, i.Session, ref)
		if e == nil {
			n.Capture, e = inspectNetwork(networkSourceDir(dir, ref), false)
		}
		if e != nil {
			n.Capture.State, n.Capture.Integrity, n.Capture.Reason = "corrupt", "failed", e.Error()
		}
		if c.Runtime != "" {
			if _, e := requestManaged(c, "status", 100*time.Millisecond); e == nil {
				n.ProxyState = "running"
			}
		}
		i.Network = append(i.Network, n)
		allDone = allDone && n.Capture.State == "stopped"
		if n.Capture.Integrity != "verified" && i.Integrity != "failed" {
			i.Integrity = "unfinalized"
		}
		switch n.Capture.State {
		case "corrupt":
			i.State, i.Integrity, i.Completeness = "corrupt", "failed", "failed"
		case "incomplete", "interrupted":
			if i.State != "corrupt" {
				i.State, i.Completeness = "incomplete", "incomplete"
			}
		case "recording":
			if i.State != "corrupt" && i.State != "incomplete" {
				i.State = "recording"
				i.Completeness = "unverified"
				i.Reason = "managed HTTP capture is still recording"
			}
		}
	}
	if len(m.Sources) > 0 && i.Completeness == "verified" {
		i.Completeness = "scoped"
		i.Reason = "terminal capture verified; HTTP evidence covers explicitly routed exchanges only, not environment-wide traffic"
	}
	if i.Session.Schema >= 8 {
		var frozen networkMembers
		if err := readJSON(filepath.Join(dir, "network-stop.json"), &frozen); err == nil {
			if !reflect.DeepEqual(frozen, m) {
				return false, errors.New("network membership differs from stop boundary")
			}
		} else if !os.IsNotExist(err) {
			return false, err
		}
	}
	return allDone, nil
}
func verifyManagedFinal(dir string, s Session, final RecordingFinal) bool {
	if s.Schema < 8 {
		return len(final.Networks) == 0 && final.NetworkRegistryHash == ""
	}
	m, err := readNetworkMembers(dir, s)
	if err != nil || len(m.Sources) != len(final.Networks) {
		return false
	}
	var frozen networkMembers
	if readJSON(filepath.Join(dir, "network-stop.json"), &frozen) != nil || !reflect.DeepEqual(frozen, m) {
		return false
	}
	hash, _, err := digest(filepath.Join(dir, "networks.json"))
	if err != nil || hash != final.NetworkRegistryHash {
		return false
	}
	for index, ref := range m.Sources {
		if final.Networks[index].networkRef != ref {
			return false
		}
		hash, _, err := digest(filepath.Join(networkSourceDir(dir, ref), "final.json"))
		if err != nil || hash != final.Networks[index].FinalSHA256 {
			return false
		}
	}
	return true
}

func managedNetworkCommand(args []string, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("network "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	session := fs.String("session", os.Getenv("FOLLOW_SESSION"), "session ID or alias")
	jsonOut := fs.Bool("json", false, "structured output")
	target := fs.String("url", "", "explicit GET probe target")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	root, err := dataRoot()
	if err != nil {
		return err
	}
	dir, err := resolveSession(root, *session, true)
	if err != nil {
		return err
	}
	s, err := loadSession(dir)
	if err != nil {
		return err
	}
	if args[0] == "stop" || args[0] == "terminate" || args[0] == "use" {
		unlock, err := fileLock(filepath.Join(dir, ".session.lock"))
		if err != nil {
			return err
		}
		defer unlock()
	}
	m, err := readNetworkMembers(dir, s)
	if err != nil {
		return err
	}
	if args[0] == "list" {
		if fs.NArg() != 0 {
			return errors.New("network list takes no source name")
		}
		i := Inspection{Session: s}
		_, err = inspectManagedSources(&i, dir)
		if err != nil {
			return err
		}
		if *jsonOut {
			return json.NewEncoder(out).Encode(i.Network)
		}
		printEnvironmentStatus(s, out)
		for _, n := range i.Network {
			fmt.Fprintf(out, "%s (%s): capture=%s proxy=%s requests=%d coverage=%s\n", n.Name, n.ID, n.Capture.State, n.ProxyState, n.Capture.Requests, n.Capture.Coverage)
		}
		return nil
	}
	if fs.NArg() != 1 {
		return errors.New("network command requires one source name after options")
	}
	var ref networkRef
	for _, r := range m.Sources {
		if r.Name == fs.Arg(0) || r.ID == fs.Arg(0) {
			ref = r
			break
		}
	}
	if ref.ID == "" {
		return errors.New("unknown network source")
	}
	c, err := sourceConfig(dir, s, ref)
	if err != nil && args[0] != "terminate" {
		return err
	}
	if err != nil {
		c = networkConfig{ID: ref.ID, Runtime: filepath.Join(s.Runtime, "net-"+ref.ID)}
	}
	switch args[0] {
	case "use":
		status, err := requestManaged(c, "status", time.Second)
		if err != nil {
			return err
		}
		if err := activateNetwork(s, c, status); err != nil {
			return err
		}
		if c.Capture == transparentMode {
			fmt.Fprintf(out, "Capture selected: %s; launch applications with follow run\n", ref.Name)
		} else {
			fmt.Fprintf(out, "Routing selected: %s; supported shells apply it at their next prompt\n", ref.Name)
		}
		return nil
	case "terminate":
		if err := terminateManagedSource(networkSourceDir(dir, ref), c); err != nil {
			return err
		}
		if err := deactivateNetwork(s.Runtime, ref.ID); err != nil {
			return err
		}
		capture, err := inspectNetwork(networkSourceDir(dir, ref), false)
		status := managedNetworkStatus{ID: ref.ID, Capture: capture.State}
		if writeErr := json.NewEncoder(out).Encode(status); writeErr != nil {
			return writeErr
		}
		if err != nil {
			return err
		}
		if capture.State != "stopped" {
			return fmt.Errorf("proxy terminated; capture is %s", capture.State)
		}
		return nil
	case "stop":
		// Repeated stops, including after termination, do not rewrite evidence.
		if _, err := os.Lstat(filepath.Join(networkSourceDir(dir, ref), "final.json")); err == nil {
			capture, err := inspectNetwork(networkSourceDir(dir, ref), false)
			if err != nil {
				return err
			}
			if err := json.NewEncoder(out).Encode(managedNetworkStatus{ID: ref.ID, Capture: capture.State}); err != nil {
				return err
			}
			if capture.State != "stopped" {
				return fmt.Errorf("network capture is %s", capture.State)
			}
			return nil
		}
		action := "freeze"
		status, err := requestManaged(c, action, 10*time.Second)
		if err != nil {
			return err
		}
		if err = json.NewEncoder(out).Encode(status); err != nil {
			return err
		}
		if status.Capture != "stopped" {
			return fmt.Errorf("network capture is %s", status.Capture)
		}
		return nil
	case "env":
		if c.Capture == transparentMode {
			return errors.New("transparent capture requires follow run; environment variables alone do not enroll an application")
		}
		status, err := requestManaged(c, "status", time.Second)
		if err != nil {
			return err
		}
		if status.Listen == "" {
			return errors.New("proxy is not ready")
		}
		profile := networkProfile{}
		if c.Profile != nil {
			profile = *c.Profile
		}
		values := profileEnvironment(profile, status, c.Direction)
		if *jsonOut {
			return json.NewEncoder(out).Encode(values)
		}
		keys := []string{}
		for k := range values {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if values[k] == nil {
				fmt.Fprintf(out, "unset %s\n", k)
			} else {
				fmt.Fprintf(out, "export %s=%s\n", k, shellQuote(*values[k]))
			}
		}
		return nil
	case "probe":
		if c.Capture == transparentMode {
			return errors.New("use follow setup --check for transparent client routing/trust verification, or follow run for a recorded request")
		}
		return probeManagedNetwork(dir, ref, c, *target, out)
	}
	return errors.New("unknown managed network operation")
}

type networkProbeResult struct {
	SourceID         string `json:"source_id"`
	ProbeID          string `json:"probe_id"`
	ExchangeID       string `json:"exchange_id,omitempty"`
	Status           int    `json:"status"`
	Route            string `json:"route,omitempty"`
	Captured         bool   `json:"captured"`
	UpstreamObserved bool   `json:"upstream_response_observed"`
	Basis            string `json:"basis"`
	Error            string `json:"error,omitempty"`
}

func probeManagedNetwork(dir string, ref networkRef, c networkConfig, target string, out io.Writer) error {
	if !validNetworkURL(target) {
		return errors.New("probe requires --url with an explicit HTTP(S) GET target")
	}
	status, err := requestManaged(c, "status", time.Second)
	if err != nil {
		return err
	}
	if status.Capture != "recording" {
		return errors.New("probe requires active capture")
	}
	id, err := newID()
	if err != nil {
		return err
	}
	p := networkProbeResult{SourceID: c.ID, ProbeID: id, Basis: "probe header matched to captured exchange; this proves only this client's explicit path"}
	tr := &http.Transport{DisableKeepAlives: true}
	defer tr.CloseIdleConnections()
	if c.Direction == "outbound" {
		proxy, _ := url.Parse("http://" + status.Listen)
		tr.Proxy = http.ProxyURL(proxy)
		cert, err := os.ReadFile(status.CA)
		if err != nil {
			return err
		}
		pool, _ := x509.SystemCertPool()
		if pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(cert) {
			return errors.New("invalid capture CA")
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	} else {
		u, _ := url.Parse(target)
		if u.Scheme != "http" || u.Host != status.Listen {
			return errors.New("inbound probe URL must address this proxy's HTTP listener")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Follow-Probe", id)
	client := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, requestErr := client.Do(req)
	if requestErr == nil {
		p.Status = response.StatusCode
		_, requestErr = io.Copy(io.Discard, io.LimitReader(response.Body, (1<<20)+1))
		response.Body.Close()
	}
	if requestErr != nil {
		p.Error = requestErr.Error()
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		i, e := inspectNetwork(networkSourceDir(dir, ref), true)
		if e == nil {
			for _, event := range i.Records {
				if event.Kind == "request" && event.Probe == id {
					p.ExchangeID, p.Route = event.ID, event.Route
				}
				if event.ID == p.ExchangeID && p.ExchangeID != "" && (event.Kind == "response" || event.Kind == "error") {
					p.Captured = true
					p.UpstreamObserved = event.Kind == "response" && event.Route == "observe"
				}
			}
		}
		if p.Captured || requestErr != nil {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if err := json.NewEncoder(out).Encode(p); err != nil {
		return err
	}
	if requestErr != nil || !p.Captured || p.Status < 200 || p.Status >= 400 {
		return errors.New("probe did not verify a successful captured exchange; inspect network evidence")
	}
	return nil
}

type timelineEntry struct {
	Time       time.Time `json:"time"`
	Source     string    `json:"source"`
	SourceID   string    `json:"source_id"`
	Name       string    `json:"name"`
	Seq        int64     `json:"seq"`
	Kind       string    `json:"kind"`
	ExchangeID string    `json:"exchange_id,omitempty"`
	Text       string    `json:"text,omitempty"`
	Offset     int64     `json:"output_offset,omitempty"`
}

func includeSessionNetwork(i *Inspection, dir string, timeline, records bool) error {
	entries := []timelineEntry{}
	if timeline {
		shells := i.Shells
		if len(shells) == 0 {
			shells = []Inspection{*i}
		}
		for _, shell := range shells {
			f, err := os.Open(filepath.Join(memberDir(dir, ShellRef{ID: shell.Session.ID}), "events.jsonl"))
			if err != nil {
				return err
			}
			scan := bufio.NewScanner(f)
			scan.Buffer(make([]byte, 64<<10), 64<<10)
			local := []timelineEntry{}
			count := 0
			for scan.Scan() {
				var e Event
				if json.Unmarshal(scan.Bytes(), &e) != nil {
					f.Close()
					return errors.New("invalid shell timeline event")
				}
				if e.Kind != "mark" && !strings.HasPrefix(e.Kind, "command-") {
					continue
				}
				row := timelineEntry{Time: e.Time, Source: "shell", SourceID: shell.Session.ID, Name: shell.Session.ShellName, Seq: e.Seq, Kind: e.Kind, Offset: e.Offset}
				if e.Mark != nil {
					row.Text = e.Mark.Text
				}
				if e.Command != nil {
					row.Text = e.Command.Text
				}
				if len(local) < 1000 {
					local = append(local, row)
				} else {
					local[count%1000] = row
					i.TimelineTruncated = true
				}
				count++
			}
			err = scan.Err()
			f.Close()
			if err != nil {
				return err
			}
			entries = append(entries, local...)
		}
	}
	for index := range i.Network {
		n := &i.Network[index]
		capture, err := inspectNetwork(networkSourceDir(dir, n.networkRef), true)
		if err != nil {
			return err
		}
		if timeline {
			for _, e := range capture.Records {
				if e.Kind == "request-body" {
					continue
				}
				entries = append(entries, timelineEntry{Time: time.Unix(0, int64(e.Time*1e9)).UTC(), Source: "network", SourceID: n.ID, Name: n.Name, Seq: e.Seq, Kind: e.Kind, ExchangeID: e.ID, Text: e.Method + " " + e.URL})
			}
			i.TimelineTruncated = i.TimelineTruncated || capture.RecordsTruncated
		}
		if records {
			n.Capture = capture
		}
	}
	if timeline {
		sort.SliceStable(entries, func(a, b int) bool {
			if entries[a].Time.Equal(entries[b].Time) {
				if entries[a].SourceID == entries[b].SourceID {
					return entries[a].Seq < entries[b].Seq
				}
				return entries[a].SourceID < entries[b].SourceID
			}
			return entries[a].Time.Before(entries[b].Time)
		})
		if len(entries) > 1000 {
			entries = entries[len(entries)-1000:]
			i.TimelineTruncated = true
		}
		i.Timeline = entries
		i.TimelineBasis = "receipt-time ordering only; cross-source proximity is not causality; exchange IDs relate HTTP request/outcome"
	}
	return nil
}
