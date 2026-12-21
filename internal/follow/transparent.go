package follow

// Linux transparent routing is intentionally scoped to launches, not host PIDs.
// cgroup membership is assigned by clone3 before exec and inherited by children.
// nftables only redirects declared TCP ports; all other traffic stays direct.
import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const transparentMode = "transparent"

type transparentLaunch struct {
	Config    networkConfig        `json:"config"`
	Status    managedNetworkStatus `json:"status"`
	Argv      []string             `json:"argv"`
	Env       []string             `json:"env"`
	Directory string               `json:"directory"`
}

func validateCapture(mode string, ports []int, bypass []string) error {
	if mode != "" && mode != "explicit" && mode != transparentMode {
		return errors.New("capture must be transparent or explicit")
	}
	if len(ports) > 32 || len(bypass) > 32 {
		return errors.New("capture ports/bypass limit is 32")
	}
	seen := map[int]bool{}
	for _, p := range ports {
		if p < 1 || p > 65535 || seen[p] {
			return errors.New("capture ports must be unique integers in 1..65535")
		}
		seen[p] = true
	}
	for _, v := range bypass {
		if _, _, e := net.ParseCIDR(v); e != nil {
			return errors.New("capture bypass entries must be IP CIDRs")
		}
	}
	return nil
}
func capturePorts(c networkConfig) []int {
	if len(c.Ports) == 0 {
		return []int{80, 443}
	}
	return c.Ports
}
func transparentCaller() (int, int, error) {
	if os.Geteuid() != 0 {
		return 0, 0, errors.New("transparent routing helper requires root privileges")
	}
	uid, gid := os.Getuid(), os.Getgid()
	if os.Getenv("SUDO_UID") != "" {
		var err error
		uid, err = strconv.Atoi(os.Getenv("SUDO_UID"))
		if err != nil || uid < 0 {
			return 0, 0, errors.New("invalid sudo identity")
		}
		gid, err = strconv.Atoi(os.Getenv("SUDO_GID"))
		if err != nil || gid < 0 {
			return 0, 0, errors.New("invalid sudo group")
		}
	}
	return uid, gid, nil
}
func nft(script string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/sbin/nft", "-f", "-")
	cmd.Env = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}
	cmd.Stdin = strings.NewReader(script)
	b, err := cmd.CombinedOutput()
	if err != nil {
		if len(b) > 2048 {
			b = b[:2048]
		}
		return fmt.Errorf("nftables: %w: %s", err, b)
	}
	return nil
}

// The cgroup mount itself is the coordination inode; no lock-file inventory.
func scopeTransaction(fn func() error) error {
	f, e := os.Open("/sys/fs/cgroup")
	if e != nil {
		return e
	}
	defer f.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		e = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if e == nil {
			break
		}
		if e != syscall.EWOULDBLOCK || time.Now().After(deadline) {
			return fmt.Errorf("scope coordination: %w", e)
		}
		time.Sleep(10 * time.Millisecond)
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return fn()
}
func deleteScopeTable(name string) error {
	err := nft("delete table inet " + name + "\n")
	if err != nil && strings.Contains(err.Error(), "No such file or directory") {
		return nil
	}
	return err
}
func scopeRules(name string, c networkConfig, status managedNetworkStatus, blocked bool) (string, error) {
	if !regexp.MustCompile(`^follow_[0-9]+_[a-f0-9]{24}_[a-f0-9]{24}$`).MatchString(name) {
		return "", errors.New("invalid scope name")
	}
	if err := validateCapture(c.Capture, c.Ports, c.Bypass); err != nil {
		return "", err
	}
	ports := []string{}
	for _, p := range capturePorts(c) {
		ports = append(ports, strconv.Itoa(p))
	}
	match := fmt.Sprintf("socket cgroupv2 level 1 %q ", name)
	s := fmt.Sprintf("table inet %s {\n chain route {\n type nat hook output priority dstnat; policy accept;\n", name)
	for _, cidr := range c.Bypass {
		ip, n, _ := net.ParseCIDR(cidr)
		family := "ip"
		if ip.To4() == nil {
			family = "ip6"
		}
		s += fmt.Sprintf("%s%s daddr %s return\n", match, family, n.String())
	}
	for _, a := range []struct{ address, family string }{{status.Listen, "ipv4"}, {status.Listen6, "ipv6"}} {
		host, p, err := net.SplitHostPort(a.address)
		n, e := strconv.Atoi(p)
		if err != nil || e != nil || n < 1 || n > 65535 || (host != "127.0.0.1" && host != "::1") {
			return "", errors.New("transparent source needs ready IPv4 and IPv6 loopback listeners")
		}
		s += fmt.Sprintf("%smeta nfproto %s tcp dport { %s } redirect to :%d\n", match, a.family, strings.Join(ports, ", "), n)
	}
	s += "}\n chain guard {\n type filter hook output priority -110; policy accept;\n"
	for _, cidr := range c.Bypass {
		ip, n, _ := net.ParseCIDR(cidr)
		family := "ip"
		if ip.To4() == nil {
			family = "ip6"
		}
		s += fmt.Sprintf("%s%s daddr %s return\n", match, family, n.String())
	}
	// QUIC must not silently bypass an HTTP/1 capture on the declared ports.
	s += fmt.Sprintf("%sudp dport { %s } reject\n", match, strings.Join(ports, ", "))
	if blocked {
		s += fmt.Sprintf("%stcp dport { %s } reject with tcp reset\n", match, strings.Join(ports, ", "))
	}
	return s + "}\n}\n", nil
}

func privilegedCommand(args ...string) (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if os.Geteuid() == 0 {
		return exec.Command(exe, args...), nil
	}
	// sudo is explicit and noninteractive: no detached password prompt or setuid install.
	return exec.Command("sudo", append([]string{"-n", "--", exe}, args...)...), nil
}
func runTransparent(ctx context.Context, c networkConfig, status managedNetworkStatus, cmd *exec.Cmd, stdin *os.File, out, stderr io.Writer, environmentReady ...func([]string) error) error {
	if status.Capture != "recording" {
		return errors.New("transparent launches require a recording source")
	}
	if len(cmd.Args) == 0 {
		return errors.New("missing command")
	}
	path, err := exec.LookPath(cmd.Args[0])
	if err != nil {
		return err
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return err
	}
	argv := append([]string{path}, cmd.Args[1:]...)
	dir := cmd.Dir
	if dir == "" {
		dir, err = os.Getwd()
		if err != nil {
			return err
		}
	}
	f, err := os.CreateTemp("", "follow-transparent-launch-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	trustDir := filepath.Dir(status.CA)
	cmd.Env, err = transparentTrust(cmd.Env, status.CA, trustDir)
	if err != nil {
		f.Close()
		return err
	}
	for _, ready := range environmentReady {
		if err := ready(cmd.Env); err != nil {
			f.Close()
			return err
		}
	}
	err = json.NewEncoder(f).Encode(transparentLaunch{c, status, argv, cmd.Env, dir})
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	helper, err := privilegedCommand("_transparent_run", f.Name())
	if err != nil {
		return err
	}
	helper = exec.CommandContext(ctx, helper.Path, helper.Args[1:]...)
	helper.Cancel = func() error { return helper.Process.Signal(syscall.SIGTERM) }
	helper.WaitDelay = 7 * time.Second
	helper.Stdin, helper.Stdout, helper.Stderr = stdin, out, stderr
	if err = helper.Run(); err != nil {
		var e *exec.ExitError
		if errors.As(err, &e) {
			return commandExit(e.ExitCode())
		}
		return err
	}
	return nil
}

// This helper only reads a caller-owned, bounded regular launch file. It never
// executes the application as root when invoked through sudo by another user.
func transparentRunHelper(path string, stdin *os.File, out, stderr io.Writer) error {
	uid, gid, err := transparentCaller()
	if err != nil {
		return err
	}
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != uid || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 1<<20 {
		return errors.New("launch file must be private, regular, bounded and owned by the invoking user")
	}
	var l transparentLaunch
	d := json.NewDecoder(io.LimitReader(f, 1<<20))
	d.DisallowUnknownFields()
	if err = d.Decode(&l); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("trailing launch data")
	}
	c := l.Config
	if c.Capture != transparentMode || c.Direction != "outbound" || !idPattern.MatchString(c.ID) || c.Runtime == "" || len(l.Argv) == 0 || !filepath.IsAbs(l.Argv[0]) {
		return errors.New("invalid transparent launch")
	}
	if err = validateCapture(c.Capture, c.Ports, c.Bypass); err != nil {
		return err
	}
	status, err := requestManaged(c, "status", time.Second)
	if err != nil || status.Capture != "recording" || status.Listen != l.Status.Listen || status.Listen6 != l.Status.Listen6 {
		return errors.New("transparent source changed or is not recording")
	}
	id, err := newID()
	if err != nil {
		return err
	}
	name := fmt.Sprintf("follow_%d_%s_%s", uid, c.ID, id)
	group := filepath.Join("/sys/fs/cgroup", name)
	if _, err = os.Stat("/sys/fs/cgroup/cgroup.controllers"); err != nil {
		return errors.New("transparent capture requires cgroup v2")
	}
	if err = scopeTransaction(func() error {
		entries, e := os.ReadDir("/sys/fs/cgroup")
		if e != nil {
			return e
		}
		count := 0
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), fmt.Sprintf("follow_%d_", uid)) {
				count++
			}
		}
		if count >= 32 {
			return errors.New("transparent scope limit is 32 per user; terminate unused sources first")
		}
		return os.Mkdir(group, 0700)
	}); err != nil {
		return fmt.Errorf("create application cgroup: %w", err)
	}
	defer os.Remove(group) // May remain after an externally killed helper; cleanup is explicit.
	script, err := scopeRules(name, c, status, false)
	if err != nil {
		return err
	}
	if err = scopeTransaction(func() error {
		if _, e := os.Stat(filepath.Join(c.Runtime, "transparent-terminated")); e == nil {
			return errors.New("source terminated before launch")
		}
		return nft(script)
	}); err != nil {
		return err
	}
	started := false
	defer func() {
		if started {
			b, _ := os.ReadFile(filepath.Join(group, "cgroup.events"))
			if !strings.Contains(string(b), "populated 0") {
				return
			}
		}
		if e := scopeTransaction(func() error { return deleteScopeTable(name) }); e != nil {
			fmt.Fprintln(stderr, e)
		}
	}()
	cg, err := os.Open(group)
	if err != nil {
		return err
	}
	defer cg.Close()
	cmd := exec.Command(l.Argv[0], l.Argv[1:]...)
	cmd.Dir = l.Directory
	cmd.Env = l.Env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, out, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, UseCgroupFD: true, CgroupFD: int(cg.Fd())}
	restoreTerminal := func() {}
	if stdin != nil && isTerminal(stdin) {
		cmd.SysProcAttr.Foreground = true
		cmd.SysProcAttr.Ctty = int(stdin.Fd())
		var foreground int32
		syscall.Syscall(syscall.SYS_IOCTL, stdin.Fd(), syscall.TIOCGPGRP, uintptr(unsafe.Pointer(&foreground)))
		restoreTerminal = func() {
			signal.Ignore(syscall.SIGTTOU)
			syscall.Syscall(syscall.SYS_IOCTL, stdin.Fd(), syscall.TIOCSPGRP, uintptr(unsafe.Pointer(&foreground)))
			signal.Reset(syscall.SIGTTOU)
		}
		defer restoreTerminal()
	}
	if uid != 0 {
		u, e := user.LookupId(strconv.Itoa(uid))
		if e != nil {
			return e
		}
		ids, e := u.GroupIds()
		if e != nil {
			return e
		}
		groups := []uint32{}
		for _, v := range ids {
			n, e := strconv.ParseUint(v, 10, 32)
			if e != nil {
				return e
			}
			groups = append(groups, uint32(n))
		}
		cmd.SysProcAttr.Credential = &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), Groups: groups}
	}
	if err = cmd.Start(); err != nil {
		return fmt.Errorf("launch in cgroup (clone3 required): %w", err)
	}
	started = true
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(signals)
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	finished, blocked, detached := false, false, false
	var commandErr error
	var interruptDeadline time.Time
	for {
		select {
		case commandErr = <-done:
			restoreTerminal()
			if e, ok := commandErr.(*exec.ExitError); ok && e.ExitCode() < 0 && interruptDeadline.IsZero() {
				interruptDeadline = time.Now().Add(5 * time.Second)
			}
			finished = true
			done = nil
		case sig := <-signals:
			_ = syscall.Kill(-cmd.Process.Pid, sig.(syscall.Signal))
			if interruptDeadline.IsZero() {
				interruptDeadline = time.Now().Add(5 * time.Second)
			}
		case <-tick.C:
			b, e := os.ReadFile(filepath.Join(group, "cgroup.events"))
			if e != nil {
				return e
			}
			if finished && strings.Contains(string(b), "populated 0") {
				if blocked {
					return errors.New("capture source failed; selected ports were blocked until the application exited")
				}
				if commandErr != nil {
					var e *exec.ExitError
					if errors.As(commandErr, &e) {
						code := e.ExitCode()
						if code < 0 {
							if w, ok := e.Sys().(syscall.WaitStatus); ok && w.Signaled() {
								code = 128 + int(w.Signal())
							}
						}
						return commandExit(code)
					}
				}
				return commandErr
			}
			if !interruptDeadline.IsZero() && time.Now().After(interruptDeadline) {
				_ = os.WriteFile(filepath.Join(group, "cgroup.kill"), []byte("1"), 0600)
			}
			if !detached {
				if _, e := os.Stat(filepath.Join(c.Runtime, "transparent-terminated")); e == nil {
					if e = scopeTransaction(func() error { return deleteScopeTable(name) }); e != nil {
						return e
					}
					detached = true
				} else if !blocked {
					_, e = requestManaged(c, "status", 500*time.Millisecond)
					if e != nil {
						s, e := scopeRules(name, c, status, true)
						if e != nil {
							return e
						}
						if e = scopeTransaction(func() error {
							if _, e := os.Stat(filepath.Join(c.Runtime, "transparent-terminated")); e == nil {
								detached = true
								return deleteScopeTable(name)
							}
							return nft("delete table inet " + name + "\n" + s)
						}); e != nil {
							return e
						}
						blocked = true
						fmt.Fprintln(stderr, "Follow: capture source failed; blocking selected ports. Use follow network terminate to release routing.")
					}
				}
			}
		}
	}
}

func transparentCleanupHelper(id string) error {
	uid, _, err := transparentCaller()
	if err != nil {
		return err
	}
	if !idPattern.MatchString(id) {
		return errors.New("invalid source ID")
	}
	entries, err := os.ReadDir("/sys/fs/cgroup")
	if err != nil {
		return err
	}
	prefix := fmt.Sprintf("follow_%d_%s_", uid, id)
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), prefix) || !idPattern.MatchString(strings.TrimPrefix(e.Name(), prefix)) {
			continue
		}
		if err = scopeTransaction(func() error { return deleteScopeTable(e.Name()) }); err != nil {
			return err
		}
		_ = os.Remove(filepath.Join("/sys/fs/cgroup", e.Name())) // Live applications survive termination.
	}
	return nil
}
func cleanupTransparent(c networkConfig) error {
	if !idPattern.MatchString(c.ID) {
		return errors.New("invalid source ID for cleanup")
	}
	if c.Capture != transparentMode {
		// Damaged/missing capture config must not prevent release of owned routes.
		entries, _ := os.ReadDir("/sys/fs/cgroup")
		found := false
		prefix := fmt.Sprintf("follow_%d_%s_", os.Getuid(), c.ID)
		for _, e := range entries {
			if e.IsDir() && strings.HasPrefix(e.Name(), prefix) && idPattern.MatchString(strings.TrimPrefix(e.Name(), prefix)) {
				found = true
				break
			}
		}
		if !found {
			return nil
		}
	}
	if err := os.WriteFile(filepath.Join(c.Runtime, "transparent-terminated"), []byte("terminated\n"), 0600); err != nil && !os.IsNotExist(err) {
		return err
	}
	cmd, err := privilegedCommand("_transparent_cleanup", c.ID)
	if err != nil {
		return err
	}
	b, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("transparent cleanup: %w: %.2048s", err, b)
	}
	return nil
}

// CA-file runtimes replace their normal trust store. Preserve system and caller
// roots, including for TLS connections that deliberately bypass interception.
func transparentTrust(env []string, ca, dir string) ([]string, error) {
	values := map[string]*string{}
	for _, key := range []string{"SSL_CERT_FILE", "CURL_CA_BUNDLE", "REQUESTS_CA_BUNDLE", "NODE_EXTRA_CA_CERTS"} {
		paths := []string{ca}
		if key != "NODE_EXTRA_CA_CERTS" {
			paths = append(paths, "/etc/ssl/certs/ca-certificates.crt")
		}
		if old := os.Getenv(key); old != "" {
			paths = append(paths, old)
		}
		for _, pair := range env {
			if strings.HasPrefix(pair, key+"=") {
				paths = append(paths, strings.TrimPrefix(pair, key+"="))
			}
		}
		data := []byte{}
		seen := map[string]bool{}
		for _, path := range paths {
			if path == "" || seen[path] {
				continue
			}
			seen[path] = true
			f, e := os.Open(path)
			if e != nil {
				return nil, fmt.Errorf("read %s trust file: %w", key, e)
			}
			b, e := io.ReadAll(io.LimitReader(f, 4<<20+1))
			f.Close()
			if e != nil || len(b) > 4<<20 {
				return nil, errors.New("trust file unreadable or exceeds 4 MiB")
			}
			data = append(data, b...)
			data = append(data, '\n')
		}
		digest := sha256.Sum256(data)
		path := filepath.Join(dir, fmt.Sprintf("client-trust-%x.pem", digest))
		file, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e == nil {
			_, e = file.Write(data)
			closeErr := file.Close()
			if e != nil {
				return nil, e
			}
			if closeErr != nil {
				return nil, closeErr
			}
		} else if os.IsExist(e) {
			b, e := os.ReadFile(path)
			if e != nil || sha256.Sum256(b) != digest {
				return nil, errors.New("retained client trust differs")
			}
		} else {
			return nil, e
		}
		values[key] = &path
	}
	return mergeEnvironment(env, values), nil
}
