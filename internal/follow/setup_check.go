package follow

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"syscall"
	"time"
)

type clientCheckResult struct {
	Fingerprint string    `json:"fingerprint"`
	Status      string    `json:"status"`
	Time        time.Time `json:"time"`
	Reason      string    `json:"reason"`
}

func setupReportPath(r resolvedConfig) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	key := sha256.Sum256([]byte(r.Directory + "\x00" + fmt.Sprint(r.Sources)))
	return filepath.Join(cache, "follow", "setup", hex.EncodeToString(key[:])+".json"), nil
}
func setupFingerprint(p networkProfile, c clientSetup) (string, error) {
	h := sha256.New()
	b, _ := json.Marshal(struct {
		Profile networkProfile
		Client  clientSetup
	}{p, c})
	h.Write(b)
	for _, file := range c.Files {
		f, size, err := recoveryFile(file)
		if err != nil {
			return "", err
		}
		if size > 16<<20 {
			f.Close()
			return "", errors.New("verification input exceeds 16 MiB")
		}
		fmt.Fprint(h, file, "\x00")
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil {
			return "", err
		}
	}
	if len(c.Check) > 0 {
		exe, err := exec.LookPath(c.Check[0])
		if err != nil {
			return "", err
		}
		info, err := os.Stat(exe)
		if err != nil {
			return "", err
		}
		fmt.Fprint(h, exe, "\x00", info.Size(), "\x00", info.ModTime().UnixNano())
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
func readSetupReport(r resolvedConfig) map[string]clientCheckResult {
	report := map[string]clientCheckResult{}
	path, err := setupReportPath(r)
	if err == nil {
		_ = readJSON(path, &report)
	}
	if report == nil {
		report = map[string]clientCheckResult{}
	}
	return report
}
func setupStatuses(r resolvedConfig) map[string]string {
	result := map[string]string{}
	previous := readSetupReport(r)
	for name, p := range r.Config.Network {
		if len(p.Clients) == 0 {
			result[name] = "configured; no client check"
		}
		for client, c := range p.Clients {
			key := name + "/" + client
			status := "configured; unverified"
			if c.NeedsAdapter != "" {
				status = "needs-adapter"
			} else if len(c.Check) == 0 {
				status = "unverified; no client check"
			} else if old, ok := previous[key]; ok {
				fingerprint, err := setupFingerprint(p, c)
				if err != nil || fingerprint != old.Fingerprint {
					status = "stale"
				} else {
					status = old.Status
				}
			}
			result[key] = status
		}
	}
	return result
}
func unrelatedCA(path string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	c := x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Follow negative trust check"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, &c, &c, &key.PublicKey, key)
	if err != nil {
		return err
	}
	return os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0600)
}
func runClientCheck(cwd string, p networkProfile, c clientSetup, status managedNetworkStatus, target string, source networkConfig) error {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	argv := []string{}
	for _, arg := range append(append([]string{}, p.CommandPrefix...), c.Check...) {
		argv = append(argv, expandProxy(arg, status))
	}
	if len(argv) == 0 {
		return errors.New("missing client check")
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = cwd
	values := profileEnvironment(p, status, "outbound")
	values["FOLLOW_CHECK_URL"] = &target
	cmd.Env = mergeEnvironment(withoutFollowEnvironment(os.Environ()), values)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killCommandGroup(cmd) }
	cmd.WaitDelay = time.Second
	var runErr error
	if p.Capture == transparentMode {
		runErr = runTransparent(ctx, source, status, cmd, nil, io.Discard, io.Discard)
	} else {
		runErr = cmd.Run()
	}
	if err := runErr; err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	return nil
}
func checkOneClient(cwd string, p networkProfile, client clientSetup) (err error) {
	dir, err := os.MkdirTemp("", "follow-client-check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	id, err := newID()
	if err != nil {
		return err
	}
	positive := "https://follow-check.invalid/" + id + "/trusted"
	negative := "https://follow-check.invalid/" + id + "/untrusted"
	c := networkConfig{Schema: 1, ID: id, Direction: "outbound", Listen: "127.0.0.1:0", Backend: "mitmproxy " + networkBackendVersion, Created: now(), BodyBytes: 1024, MaxBytes: 1 << 20, TimeoutSeconds: 5, Rules: networkRules{Schema: 1, DefaultAction: "reject", Rules: []networkRule{}}}
	if p.Capture == transparentMode {
		c.Capture = transparentMode
		c.Runtime = filepath.Join(dir, "runtime")
		if err := privateDir(c.Runtime); err != nil {
			return err
		}
		listener, e := net.Listen("tcp4", "127.0.0.1:0")
		if e != nil {
			return e
		}
		_, port, _ := net.SplitHostPort(listener.Addr().String())
		listener.Close()
		n, _ := strconv.Atoi(port)
		c.Ports = []int{n}
		positive = "https://127.0.0.1:" + port + "/" + id + "/trusted"
		negative = "https://127.0.0.1:" + port + "/" + id + "/untrusted"
	}
	for i, target := range []string{positive, negative} {
		c.Rules.Rules = append(c.Rules.Rules, networkRule{ID: fmt.Sprintf("check-%d", i), Method: "GET", URL: target, Action: "respond", Response: &networkResponse{Status: 200, Body: "follow-client-check"}})
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	evidence := filepath.Join(dir, "capture")
	done := make(chan error, 1)
	go func() { done <- recordNetwork(ctx, evidence, c, "", io.Discard) }()
	finished := false
	defer func() {
		cancel()
		if !finished {
			select {
			case <-done:
			case <-time.After(7 * time.Second):
				if err == nil {
					err = errors.New("check proxy cleanup unconfirmed")
				}
			}
		}
	}()
	var status managedNetworkStatus
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if readJSON(filepath.Join(evidence, "ready.json"), &status) == nil && status.Listen != "" {
			break
		}
		select {
		case err := <-done:
			finished = true
			return fmt.Errorf("check proxy startup: %w", err)
		default:
		}
		time.Sleep(25 * time.Millisecond)
	}
	if status.Listen == "" {
		return errors.New("check proxy startup timeout")
	}
	status.ID = c.ID
	status.Capture = "recording"
	status.CaptureMode = c.Capture
	if err := runClientCheck(cwd, p, client, status, positive, c); err != nil {
		return fmt.Errorf("client did not complete trusted HTTPS check: %w", err)
	}
	seen := func(target string) bool {
		i, err := scanNetwork(evidence, true)
		if err != nil {
			return false
		}
		ids := map[string]bool{}
		for _, e := range i.Records {
			if e.Kind == "request" && e.URL == target {
				ids[e.ID] = true
			}
			if e.Kind == "response" && e.Status == 200 && ids[e.ID] {
				return true
			}
		}
		return false
	}
	deadline = time.Now().Add(time.Second)
	for !seen(positive) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !seen(positive) {
		return errors.New("client exited successfully but its HTTPS exchange was not captured")
	}
	badCA := filepath.Join(dir, "unrelated-ca.pem")
	if err := unrelatedCA(badCA); err != nil {
		return err
	}
	status.CA = badCA
	if err := runClientCheck(cwd, p, client, status, negative, c); err == nil || errors.Is(err, context.DeadlineExceeded) || seen(negative) {
		return errors.New("client accepted an unrelated CA or failed to report TLS failure; trust verification is unproven")
	}
	return nil
}
func checkSetup(r resolvedConfig, profile, clientName string, out, stderr io.Writer) error {
	if profile == "" {
		profile = r.Config.DefaultNetwork
	}
	p, ok := r.Config.Network[profile]
	if !ok {
		return fmt.Errorf("no configuration for network profile %q", profile)
	}
	names := []string{}
	for name := range p.Clients {
		if clientName == "" || clientName == name {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return errors.New("no configured client checks; use follow setup or add network.PROFILE.clients")
	}
	report := readSetupReport(r)
	var failures []error
	for _, name := range names {
		c := p.Clients[name]
		key := profile + "/" + name
		fingerprint, err := setupFingerprint(p, c)
		if c.NeedsAdapter != "" {
			err = errors.New("client needs an application adapter")
		} else if len(c.Check) == 0 {
			err = errors.New("client has no check command")
		}
		if err == nil {
			fmt.Fprintf(stderr, "Checking %s through its configured client (trusted and unrelated CA)...\n", key)
			err = checkOneClient(r.Directory, p, c)
		}
		result := clientCheckResult{Fingerprint: fingerprint, Status: "verified", Time: now(), Reason: "configured client completed a captured HTTPS GET and rejected unrelated CA trust; scoped to this check and recorded inputs"}
		if err != nil {
			result.Status = "unverified"
			result.Reason = err.Error()
			failures = append(failures, err)
		}
		report[key] = result
		fmt.Fprintf(out, "%s: %s — %s\n", key, result.Status, result.Reason)
	}
	path, err := setupReportPath(r)
	if err != nil {
		return err
	}
	if err := privateDir(filepath.Dir(path)); err != nil {
		return err
	}
	if err := atomicJSON(path, report); err != nil {
		return err
	}
	return errors.Join(failures...)
}
