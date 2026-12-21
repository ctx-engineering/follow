package follow

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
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
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed network_addon.py
var networkAddon []byte

const networkBackendVersion = "12.3.0"

type networkResponse struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    string            `json:"body,omitempty"`
}
type networkRule struct {
	ID       string           `json:"id"`
	Method   string           `json:"method"`
	URL      string           `json:"url"`
	Action   string           `json:"action"`
	Response *networkResponse `json:"response,omitempty"`
}
type networkRules struct {
	Schema        int           `json:"schema"`
	DefaultAction string        `json:"default_action"`
	Rules         []networkRule `json:"rules"`
}
type networkConfig struct {
	Capture          string          `json:"capture,omitempty"`
	Ports            []int           `json:"ports,omitempty"`
	Bypass           []string        `json:"bypass,omitempty"`
	Replay           *replayFixture  `json:"replay,omitempty"`
	ExchangeProtocol string          `json:"exchange_protocol,omitempty"`
	Profile          *networkProfile `json:"profile,omitempty"`
	SetupSources     []string        `json:"setup_sources,omitempty"`
	Name             string          `json:"name,omitempty"`
	Runtime          string          `json:"runtime,omitempty"`
	Schema           int             `json:"schema"`
	ID               string          `json:"id"`
	SessionID        string          `json:"session_id,omitempty"`
	Direction        string          `json:"direction"`
	Listen           string          `json:"listen"`
	Upstream         string          `json:"upstream,omitempty"`
	Backend          string          `json:"backend"`
	Created          time.Time       `json:"created"`
	BodyBytes        int             `json:"body_bytes"`
	MaxBytes         int64           `json:"max_bytes"`
	TimeoutSeconds   int             `json:"timeout_seconds"`
	Streaming        bool            `json:"streaming,omitempty"` // relay live; no exchange deadline or connection cap
	Rules            networkRules    `json:"rules"`
}
type networkMessage struct {
	TrailersPresent  *bool       `json:"trailers_present,omitempty"`
	Headers          [][2]string `json:"headers"`
	HeadersTruncated bool        `json:"headers_truncated"`
	Body             []byte      `json:"body_base64"`
	BodyBytes        int         `json:"body_bytes"`
	BodyAvailable    bool        `json:"body_available"`
	BodyTruncated    bool        `json:"body_truncated"`
}
type networkEvent struct {
	Replay             *replayDecision `json:"replay,omitempty"`
	Probe              string          `json:"probe,omitempty"`
	Schema             int             `json:"schema"`
	Seq                int64           `json:"seq"`
	Time               float64         `json:"time"`
	Kind               string          `json:"kind"`
	ID                 string          `json:"id,omitempty"`
	Method             string          `json:"method,omitempty"`
	URL                string          `json:"url,omitempty"`
	Headers            [][2]string     `json:"headers,omitempty"`
	HeadersTruncated   bool            `json:"headers_truncated,omitempty"`
	Route              string          `json:"route,omitempty"`
	Rule               string          `json:"rule,omitempty"`
	Status             int             `json:"status,omitempty"`
	Message            *networkMessage `json:"message,omitempty"`
	Error              string          `json:"error,omitempty"`
	Pending            int             `json:"pending,omitempty"`
	UpstreamConnection bool            `json:"upstream_connection,omitempty"`
}
type networkFinal struct {
	Schema int               `json:"schema"`
	ID     string            `json:"id"`
	State  string            `json:"state"`
	Ended  time.Time         `json:"ended"`
	Events int64             `json:"events"`
	Hashes map[string]string `json:"hashes"`
}
type networkInspection struct {
	Replay           *replaySummary `json:"replay,omitempty"`
	Config           networkConfig  `json:"config"`
	State            string         `json:"state"`
	Integrity        string         `json:"integrity"`
	Coverage         string         `json:"coverage"`
	Reason           string         `json:"reason"`
	Events           int64          `json:"events"`
	Requests         int            `json:"requests"`
	Responses        int            `json:"responses"`
	LocalResponses   int            `json:"local_responses"`
	Errors           int            `json:"errors"`
	Gaps             int            `json:"gaps"`
	Truncated        int            `json:"truncated_observations"`
	Pending          int            `json:"pending"`
	RecordsTruncated bool           `json:"records_truncated,omitempty"`
	Records          []networkEvent `json:"records,omitempty"`
	ended            bool
}

func strictNetworkJSON(path string, target any) error {
	f, _, err := recoveryFile(path)
	if err != nil {
		return err
	}
	defer f.Close()
	d := json.NewDecoder(io.LimitReader(f, 1<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(target); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("unexpected data after JSON document")
	}
	return nil
}

var networkMethod = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

func validNetworkURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil && u.Fragment == "" && u.Opaque == ""
}

// Normalize only origin spelling; path and query remain exact and case-sensitive.
func canonicalNetworkURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	host, port := strings.ToLower(u.Hostname()), u.Port()
	if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		u.Host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		u.Host = "[" + host + "]"
	} else {
		u.Host = host
	}
	if u.Path == "" {
		u.Path = "/"
	}
	return u.String()
}

func validateNetworkRules(r networkRules) error {
	if r.Rules == nil || r.Schema != 1 || (r.DefaultAction != "observe" && r.DefaultAction != "reject") || len(r.Rules) > 128 {
		return errors.New("rules require schema 1, default_action observe or reject, and at most 128 rules")
	}
	ids, matches := map[string]bool{}, map[string]bool{}
	for _, rule := range r.Rules {
		match := rule.Method + " " + canonicalNetworkURL(rule.URL)
		if validateAlias(rule.ID) != nil || ids[rule.ID] || matches[match] || !networkMethod.MatchString(rule.Method) || !validNetworkURL(rule.URL) {
			return errors.New("invalid or duplicate rule identity/method/URL")
		}
		u, _ := url.Parse(rule.URL)
		if u.Path == "" {
			return errors.New("rule URL must include a path, e.g. /")
		}
		ids[rule.ID], matches[match] = true, true
		switch rule.Action {
		case "observe":
			if rule.Response != nil {
				return errors.New("observe rule cannot supply a response")
			}
		case "respond":
			p := rule.Response
			if p == nil || p.Status < 200 || p.Status > 599 || len(p.Body) > 1<<20 || len(p.Headers) > 64 {
				return errors.New("respond requires status 200..599 and bounded response")
			}
			for name, value := range p.Headers {
				canonical := http.CanonicalHeaderKey(name)
				if !networkMethod.MatchString(name) || strings.IndexFunc(value, func(r rune) bool { return (r < 32 && r != '\t') || r == 127 }) >= 0 || len(name)+len(value) > 8192 {
					return errors.New("invalid response header")
				}
				switch canonical {
				case "Connection", "Transfer-Encoding", "Content-Length", "Upgrade", "Trailer", "Proxy-Authenticate":
					return errors.New("response rule cannot set transport headers")
				}
			}
		default:
			return errors.New("supported rule actions are observe and respond")
		}
	}
	return nil
}

func findNetworkBackend() (string, error) {
	if p := os.Getenv("FOLLOW_MITMDUMP"); p != "" {
		return exec.LookPath(p)
	}
	cache, err := os.UserCacheDir()
	if err == nil {
		p := filepath.Join(cache, "follow-network", "venv", "bin", "mitmdump")
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	if p, err := exec.LookPath("mitmdump"); err == nil {
		return p, nil
	}
	return "", errors.New("mitmproxy 12.3.0 is required; run scripts/install-network or set FOLLOW_MITMDUMP")
}

type networkLog struct {
	mu        sync.Mutex
	file      *os.File
	remaining int
}

func (w *networkLog) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := min(len(p), w.remaining)
	if n > 0 {
		_, _ = w.file.Write(p[:n])
		w.remaining -= n
	}
	return len(p), nil
}

func recordNetwork(ctx context.Context, dir string, c networkConfig, upstreamCA string, out io.Writer) error {
	ctx, cancelRecord := context.WithCancel(ctx)
	defer cancelRecord()
	backend, err := findNetworkBackend()
	if err != nil {
		return err
	}
	versionCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	version, err := exec.CommandContext(versionCtx, backend, "--version").Output()
	cancel()
	if err != nil || !strings.Contains(string(version), "Mitmproxy: "+networkBackendVersion+"\n") {
		return fmt.Errorf("network backend must be mitmproxy %s", networkBackendVersion)
	}
	encoded, err := json.MarshalIndent(c, "", "  ")
	if err != nil || len(encoded) >= 1<<20 {
		return errors.New("network configuration exceeds 1 MiB")
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return fmt.Errorf("network output must be a new directory: %w", err)
	}
	unlock, err := nonblockingLock(filepath.Join(dir, ".network.lock"), true)
	if err != nil {
		return err
	}
	defer unlock()
	if c.Runtime != "" {
		closeControl, err := serveManagedNetwork(dir, c, cancelRecord)
		if err != nil {
			return err
		}
		defer closeControl()
	}
	if err := atomicJSON(filepath.Join(dir, "config.json"), c); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "addon.py"), networkAddon, 0600); err != nil {
		return err
	}
	caDir := filepath.Join(dir, "ca")
	if err := privateDir(caDir); err != nil {
		return err
	}
	host, port, _ := net.SplitHostPort(c.Listen)
	mode := "regular"
	if c.Capture == transparentMode {
		mode = "transparent"
	}
	if c.Direction == "inbound" {
		mode = "reverse:" + c.Upstream
	}
	args := []string{"--quiet", "--listen-host", host, "--listen-port", port, "--mode", mode, "-s", filepath.Join(dir, "addon.py")}
	if c.Capture == transparentMode {
		// An nftables redirect keeps the source address chosen for the real
		// destination, so on a host with a public address the redirected
		// client looks "global". The listener is loopback-only and reachable
		// solely by local redirected sockets, so the block does not apply.
		args = append(args, "--mode", "transparent@::1:0", "--set", "block_global=false")
	}
	for _, option := range []string{"confdir=" + caDir, "connection_strategy=lazy", "upstream_cert=false", "http2=false", "websocket=false", "rawtcp=false", "udp=false", "body_size_limit=1m", "tcp_timeout=10", "keep_host_header=true", "ssl_insecure=false", "termlog_verbosity=error", "flow_detail=0"} {
		if c.Capture == transparentMode && option == "rawtcp=false" {
			option = "rawtcp=true"
		}
		if c.Streaming {
			// Large bodies pass through instead of being rejected, and idle
			// non-HTTP connections are not cut after ten seconds.
			switch option {
			case "body_size_limit=1m":
				option = "stream_large_bodies=1m"
			case "tcp_timeout=10":
				option = "tcp_timeout=86400"
			}
		}
		args = append(args, "--set", option)
	}
	if upstreamCA != "" {
		if err := copyRecoveryFile(upstreamCA, filepath.Join(dir, "upstream-ca.pem"), -1); err != nil {
			return err
		}
		args = append(args, "--set", "ssl_verify_upstream_trusted_ca="+filepath.Join(dir, "upstream-ca.pem"))
	}
	logFile, err := os.OpenFile(filepath.Join(dir, "backend.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	log := &networkLog{file: logFile, remaining: 64 << 10}
	cmd := exec.Command(backend, args...)
	cmd.Env = append(cleanEnv(), "FOLLOW_NETWORK_DIR="+dir)
	cmd.Stdout, cmd.Stderr = log, log
	// Own process group; parent death cannot leave an interception backend behind.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	ready := false
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	startup := time.NewTimer(15 * time.Second)
	defer startup.Stop()
	var processErr error
	stopping := false
	for !stopping {
		select {
		case processErr = <-done:
			stopping = true
		case <-ctx.Done():
			_ = cmd.Process.Signal(syscall.SIGINT)
			select {
			case processErr = <-done:
			case <-time.After(5 * time.Second):
				_ = cmd.Process.Kill()
				processErr = <-done
			}
			stopping = true
		case <-startup.C:
			_ = cmd.Process.Kill()
			processErr = <-done
			stopping = true
		case <-tick.C:
			if c.Runtime != "" {
				if _, err := os.Stat(filepath.Join(c.Runtime, "frozen.json")); err == nil {
					_ = finalizeNetwork(dir, c, nil, true)
				}
			}
			if !ready {
				var address struct {
					Listen string `json:"listen"`
					CA     string `json:"ca"`
				}
				if readJSON(filepath.Join(dir, "ready.json"), &address) == nil {
					ready = true
					startup.Stop()
					_ = json.NewEncoder(out).Encode(struct {
						ID        string `json:"id"`
						Directory string `json:"directory"`
						Listen    string `json:"listen"`
						CA        string `json:"ca"`
						Direction string `json:"direction"`
					}{c.ID, dir, address.Listen, address.CA, c.Direction})
				}
			}
		}
	}
	return finalizeNetwork(dir, c, processErr, ready)
}

func finalizeNetwork(dir string, c networkConfig, processErr error, ready bool) error {
	if _, err := os.Lstat(filepath.Join(dir, "final.json")); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}

	i, scanErr := scanNetwork(dir, false)
	state := "stopped"
	if processErr != nil || scanErr != nil || !i.ended || i.Pending != 0 || i.Gaps > 0 || i.Truncated > 0 || !ready {
		state = "incomplete"
	}
	final := networkFinal{Schema: 1, ID: c.ID, State: state, Ended: now(), Events: i.Events, Hashes: map[string]string{}}
	for _, name := range []string{"config.json", "addon.py", "events.jsonl"} {
		hash, _, err := digest(filepath.Join(dir, name))
		if err != nil {
			return fmt.Errorf("network evidence unfinalized: %w", err)
		}
		final.Hashes[name] = hash
	}
	if err := atomicJSON(filepath.Join(dir, "final.json"), final); err != nil {
		return err
	}
	if state != "stopped" {
		return errors.New("network capture incomplete; inspect bundle and backend.log")
	}
	return nil
}

func scanNetwork(dir string, records bool) (networkInspection, error) {
	i := networkInspection{State: "interrupted", Integrity: "unfinalized", Coverage: "unverified", Reason: "only explicitly routed HTTP exchanges are observable; bypass and environment-wide coverage are unverified"}
	if err := strictNetworkJSON(filepath.Join(dir, "config.json"), &i.Config); err != nil {
		return i, err
	}
	if validateCapture(i.Config.Capture, i.Config.Ports, i.Config.Bypass) != nil {
		return i, errors.New("invalid capture mode/scope")
	}
	if i.Config.Capture == transparentMode {
		i.Reason = "only declared TCP ports of follow run application scopes are intercepted; other ports/CIDR bypasses stay direct; existing processes and QUIC are not covered"
	}
	if i.Config.Schema != 1 || !idPattern.MatchString(i.Config.ID) || i.Config.MaxBytes < 8192 || i.Config.MaxBytes > 256<<20 || i.Config.BodyBytes < 0 || i.Config.BodyBytes > 64<<10 || validateNetworkRules(i.Config.Rules) != nil {
		return i, errors.New("invalid network capture configuration")
	}
	if i.Config.Replay != nil {
		if i.Config.ExchangeProtocol != exchangeProtocol || i.Config.Rules.DefaultAction != "reject" || len(i.Config.Rules.Rules) != 0 {
			return i, errors.New("invalid replay capture protocol or fallback policy")
		}
		if err := validateFixture(*i.Config.Replay, true); err != nil {
			return i, err
		}
		i.Replay = &replaySummary{Verdict: "pending", Reason: "replay assertions require finalized, complete evidence", Unused: []string{}}
	}
	f, size, err := recoveryFile(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		return i, err
	}
	defer f.Close()
	if size > i.Config.MaxBytes {
		return i, errors.New("network evidence exceeds retention bound")
	}
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 64<<10), 512<<10)
	pending := map[string]networkEvent{}
	seen := map[string]bool{}
	bodies := map[string]bool{}
	requestBodies := map[string]*networkMessage{}
	decisions := map[string]replayDecision{}
	replayPosition := 0
	for scan.Scan() {
		var e networkEvent
		if json.Unmarshal(scan.Bytes(), &e) != nil || e.Schema != 1 || e.Seq != i.Events+1 || e.Time <= 0 || i.ended {
			return i, errors.New("invalid network event sequence")
		}
		if i.Events == 0 && e.Kind != "capture-started" {
			return i, errors.New("missing network capture start")
		}
		switch e.Kind {
		case "capture-started":
			if i.Events != 0 {
				return i, errors.New("duplicate capture start")
			}
		case "request":
			if e.ID == "" || seen[e.ID] || !networkMethod.MatchString(e.Method) || !validNetworkURL(e.URL) || (e.Route != "observe" && e.Route != "respond" && e.Route != "reject" && e.Route != "replay") {
				return i, errors.New("invalid request observation")
			}
			if (i.Config.Replay != nil) != (e.Route == "replay") {
				return i, errors.New("request route differs from configured replay mode")
			}
			seen[e.ID] = true
			pending[e.ID] = e
			i.Requests++
		case "request-body":
			if _, ok := pending[e.ID]; !ok || bodies[e.ID] || e.Message == nil {
				return i, errors.New("invalid request body observation")
			}
			bodies[e.ID] = true
			if i.Config.Replay != nil {
				requestBodies[e.ID] = e.Message
			}
		case "replay-decision":
			request, ok := pending[e.ID]
			if !ok || i.Config.Replay == nil || e.Replay == nil || !bodies[e.ID] {
				return i, errors.New("replay decision lacks a captured request/body")
			}
			if _, exists := decisions[e.ID]; exists {
				return i, errors.New("duplicate replay decision")
			}
			d := *e.Replay
			entries := i.Config.Replay.Entries
			if d.Position != replayPosition {
				return i, errors.New("invalid replay cursor")
			}
			if replayPosition == len(entries) {
				if d.Outcome != "exhausted" || d.EntryID != "" {
					return i, errors.New("invalid exhausted replay decision")
				}
				i.Replay.Mismatches++
			} else {
				entry := entries[replayPosition]
				if d.EntryID != entry.ID || (d.Outcome != "matched" && d.Outcome != "mismatch") {
					return i, errors.New("invalid replay entry decision")
				}
				body := requestBodies[e.ID]
				if body.BodyAvailable && !body.BodyTruncated && !body.HeadersTruncated && !request.HeadersTruncated && (matchFixture(entry, request, body) != (d.Outcome == "matched")) {
					return i, errors.New("replay decision contradicts captured request")
				}
				if d.Outcome == "matched" {
					i.Replay.Matched++
					replayPosition++
				} else {
					i.Replay.Mismatches++
				}
			}
			decisions[e.ID] = d
		case "response", "error":
			request, ok := pending[e.ID]
			if !ok || request.Route != e.Route || request.Rule != e.Rule {
				return i, errors.New("unmatched exchange outcome")
			}
			if e.Kind == "response" {
				if e.Status < 100 || e.Status > 599 || e.Message == nil {
					return i, errors.New("invalid response")
				}
				if i.Config.Replay != nil {
					d, ok := decisions[e.ID]
					if !ok || e.UpstreamConnection {
						return i, errors.New("replay response lacks local decision proof")
					}
					if d.Outcome == "matched" {
						expected := i.Config.Replay.Entries[d.Position].Response
						if e.Status != expected.Status || e.Message.BodyBytes != len(expected.Body) || len(e.Message.Body) > len(expected.Body) || !bytes.Equal(e.Message.Body, expected.Body[:len(e.Message.Body)]) || (!e.Message.HeadersTruncated && !sameFixtureHeaders(safeResponseHeaders(e.Message.Headers), expected.Headers)) || (e.Message.TrailersPresent != nil && *e.Message.TrailersPresent) {
							return i, errors.New("replay response differs from fixture")
						}
					} else if e.Status != 409 {
						return i, errors.New("replay mismatch did not return local rejection")
					}
				}
				i.Responses++
				if e.Route == "respond" || e.Route == "replay" {
					i.LocalResponses++
				}
			} else {
				if e.Error == "" {
					return i, errors.New("missing exchange error")
				}
				i.Errors++
			}
			delete(pending, e.ID)
			delete(requestBodies, e.ID)
		case "gap":
			if e.Error == "" {
				return i, errors.New("missing gap reason")
			}
			i.Gaps++
		case "capture-ended":
			if e.Pending != len(pending) {
				return i, errors.New("invalid pending count")
			}
			i.ended = true
		default:
			return i, errors.New("unknown network event")
		}
		if e.HeadersTruncated {
			i.Truncated++
		}
		if e.Message != nil {
			m := e.Message
			if i.Config.ExchangeProtocol == exchangeProtocol && m.TrailersPresent == nil {
				return i, errors.New("missing trailer observation")
			}
			if len(m.Body) > i.Config.BodyBytes || m.BodyBytes < len(m.Body) || (!m.BodyAvailable && len(m.Body) > 0) || (m.BodyAvailable && m.BodyTruncated != (m.BodyBytes > len(m.Body))) {
				return i, errors.New("invalid body retention accounting")
			}
			if m.BodyTruncated || m.HeadersTruncated || !m.BodyAvailable {
				i.Truncated++
			}
		}
		i.Events++
		if records {
			if len(i.Records) < 1000 {
				i.Records = append(i.Records, e)
			} else {
				i.Records[(i.Events-1)%1000] = e
				i.RecordsTruncated = true
			}
		}
	}
	sort.Slice(i.Records, func(a, b int) bool { return i.Records[a].Seq < i.Records[b].Seq })
	i.Pending = len(pending)
	if i.Replay != nil {
		for _, e := range i.Config.Replay.Entries[replayPosition:] {
			i.Replay.Unused = append(i.Replay.Unused, e.ID)
		}
	}
	if err := scan.Err(); err != nil {
		return i, err
	}
	// Scanner accepts a final unterminated token; evidence publication does not.
	if size > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], size-1); err != nil || last[0] != '\n' {
			return i, errors.New("partial trailing network event")
		}
	}
	if i.Requests > 0 {
		i.Coverage = "observed-explicit-paths"
		if i.Config.Capture == transparentMode {
			i.Coverage = "observed-scoped-ports"
		}
	}
	return i, nil
}

func inspectNetwork(dir string, records bool) (networkInspection, error) {
	i, err := scanNetwork(dir, records)
	if err != nil {
		i.State, i.Integrity = "corrupt", "failed"
		return i, err
	}
	var final networkFinal
	err = strictNetworkJSON(filepath.Join(dir, "final.json"), &final)
	if os.IsNotExist(err) {
		if unlock, e := nonblockingLock(filepath.Join(dir, ".network.lock"), false); e == nil {
			unlock()
		} else if errors.Is(e, syscall.EWOULDBLOCK) {
			i.State = "recording"
		}
		return i, nil
	}
	if err != nil {
		return i, err
	}
	if final.Schema != 1 || final.ID != i.Config.ID || final.Events != i.Events || (final.State != "stopped" && final.State != "incomplete") || len(final.Hashes) != 3 {
		return i, errors.New("invalid network final manifest")
	}
	for _, name := range []string{"config.json", "addon.py", "events.jsonl"} {
		hash, _, err := digest(filepath.Join(dir, name))
		if err != nil || final.Hashes[name] != hash {
			return i, errors.New("network evidence hash mismatch")
		}
	}
	if final.State == "stopped" && (!i.ended || i.Pending != 0 || i.Gaps != 0 || i.Truncated != 0) {
		return i, errors.New("unproven network capture finalization")
	}
	i.State, i.Integrity = final.State, "verified"
	if i.Replay != nil {
		i.Replay.Verdict, i.Replay.Reason = "failed", "replay has unmatched requests, unused entries, errors or incomplete evidence"
		if i.State == "stopped" && i.Replay.Mismatches == 0 && len(i.Replay.Unused) == 0 && i.Errors == 0 && i.Gaps == 0 && i.Truncated == 0 && i.Pending == 0 {
			i.Replay.Verdict, i.Replay.Reason = "passed", "all ordered fixture entries served locally during the captured interval; this is not an application-behavior assertion"
		}
	}
	return i, nil
}

func networkCommand(args []string, stdout, stderr io.Writer) (err error) {
	defer func() {
		if errors.Is(err, flag.ErrHelp) {
			err = nil
		}
	}()
	if len(args) > 0 && (args[0] == "help" || args[0] == "--help") {
		_, err = fmt.Fprintln(stdout, "follow network start [--session SESSION] [--capture transparent|explicit] [--ports 80,443] [--bypass CIDR,CIDR] [--listen 127.0.0.1:PORT] [--upstream ORIGIN] [--rules FILE | --replay FILE] NAME\nfollow network list [--session SESSION] [--json]\nfollow network env [--session SESSION] [--json] NAME\nfollow network probe [--session SESSION] --url URL NAME\nfollow network stop|terminate|use [--session SESSION] NAME\nfollow network record --out NEW_DIRECTORY [--listen 127.0.0.1:PORT] [--upstream ORIGIN] [--rules FILE | --replay FILE]\nfollow network inspect [--json] [--exchanges] [--assert-replay] DIRECTORY\nfollow network validate RULES.json\nfollow network export --out NEW_FILE [--exchanges ID,ID] CAPTURE_DIRECTORY\nfollow network export --out NEW_FILE [--session SESSION] --source NAME\nfollow network fixture inspect|validate FILE")
		return err
	}
	if len(args) == 0 {
		return errors.New("usage: follow network start|list|env|probe|stop|terminate|use|record|inspect|validate|export|fixture")
	}
	switch args[0] {
	case "fixture":
		return fixtureCommand(args[1:], stdout, stderr)
	case "export":
		return fixtureCommand(args, stdout, stderr)
	case "list", "env", "probe", "stop", "terminate", "use":
		return managedNetworkCommand(args, stdout, stderr)
	}
	fs := flag.NewFlagSet("network "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	switch args[0] {
	case "validate":
		if len(args) != 2 {
			return errors.New("usage: follow network validate RULES.json")
		}
		var r networkRules
		if err := strictNetworkJSON(args[1], &r); err != nil {
			return err
		}
		if err := validateNetworkRules(r); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "Network rules valid")
		return nil
	case "inspect":
		jsonOut := fs.Bool("json", false, "structured inspection")
		records := fs.Bool("exchanges", false, "include request/outcome records and bounded bodies")
		assertReplay := fs.Bool("assert-replay", false, "fail unless a finalized replay consumed every entry without mismatches")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 1 {
			return errors.New("usage: follow network inspect [--json] [--exchanges] [--assert-replay] DIRECTORY")
		}
		i, err := inspectNetwork(fs.Arg(0), *records)
		if err != nil {
			return err
		}
		if *jsonOut {
			if err := json.NewEncoder(stdout).Encode(i); err != nil {
				return err
			}
			if *assertReplay {
				return assertReplayPassed(i)
			}
			return nil
		}
		fmt.Fprintf(stdout, "%s: %s\nIntegrity: %s\nCoverage: %s\nRequests: %d; responses: %d (%d local); errors: %d; pending: %d; gaps: %d; truncated: %d\n%s\n", i.Config.ID, i.State, i.Integrity, i.Coverage, i.Requests, i.Responses, i.LocalResponses, i.Errors, i.Pending, i.Gaps, i.Truncated, i.Reason)
		for _, e := range i.Records {
			fmt.Fprintf(stdout, "  #%d %s id=%q route=%q method=%q url=%q status=%d error=%q\n", e.Seq, e.Kind, e.ID, e.Route, e.Method, e.URL, e.Status, e.Error)
		}
		if i.RecordsTruncated {
			fmt.Fprintln(stdout, "Showing latest 1000 records; full evidence retained on disk")
		}
		printReplaySummary(stdout, i)
		if *assertReplay {
			return assertReplayPassed(i)
		}
		return nil
	case "record", "start":
		directory := fs.String("out", "", "new evidence directory")
		defaultListen := "127.0.0.1:8080"
		if args[0] == "start" {
			defaultListen = "127.0.0.1:0"
		}
		listen := fs.String("listen", defaultListen, "loopback listener, port 0 selects a free port")
		capture := fs.String("capture", "", "transparent or explicit egress (defaults to profile)")
		ports := fs.String("ports", "", "comma-separated transparent TCP ports (default 80,443)")
		bypass := fs.String("bypass", "", "comma-separated IP CIDRs to leave direct")
		upstream := fs.String("upstream", "", "reverse-proxy HTTP(S) origin")
		rulesPath := fs.String("rules", "", "external JSON rule set")
		replayPath := fs.String("replay", "", "reviewed ordered HTTP fixture; never forwards unmatched traffic")
		upstreamCA := fs.String("upstream-ca", "", "additional upstream trust PEM")
		session := fs.String("session", os.Getenv("FOLLOW_SESSION"), "Follow session ID or alias (record: context only; start: managed source)")
		body := fs.Int("body-bytes", 64<<10, "retained prefix per body, 0..65536")
		maxBytes := fs.Int64("max-bytes", 64<<20, "event retention bound, 8192..268435456")
		timeout := fs.Int("timeout", 30, "exchange deadline seconds, 1..300")
		stream := fs.Bool("stream", false, "relay responses live with no exchange deadline or connection cap")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		managed := args[0] == "start"
		if (!managed && (fs.NArg() != 0 || *directory == "")) || (managed && (fs.NArg() != 1 || *directory != "")) {
			return errors.New("usage: follow network start [options] NAME; or follow network record --out NEW_DIRECTORY [options]")
		}
		host, port, err := net.SplitHostPort(*listen)
		p, pe := strconv.Atoi(port)
		if err != nil || host != "127.0.0.1" || pe != nil || p < 0 || p > 65535 {
			return errors.New("listen must be 127.0.0.1:PORT")
		}
		if *body < 0 || *body > 64<<10 || *maxBytes < 8192 || *maxBytes > 256<<20 || *timeout < 1 || *timeout > 300 {
			return errors.New("invalid network retention/deadline limit")
		}
		if *upstream != "" {
			u, e := url.Parse(*upstream)
			if e != nil || !validNetworkURL(*upstream) || (u.Path != "" && u.Path != "/") || u.RawQuery != "" {
				return errors.New("upstream must be an HTTP(S) origin without credentials/path/query")
			}
		}
		rules := networkRules{Schema: 1, DefaultAction: "observe", Rules: []networkRule{}}
		if *rulesPath != "" {
			if err := strictNetworkJSON(*rulesPath, &rules); err != nil {
				return err
			}
		}
		if err := validateNetworkRules(rules); err != nil {
			return err
		}
		var replay *replayFixture
		if *replayPath != "" {
			if *rulesPath != "" {
				return errors.New("choose --rules or --replay")
			}
			f, err := loadFixture(*replayPath, true)
			if err != nil {
				return err
			}
			replay = &f
			rules.DefaultAction = "reject"
		}
		id, err := newID()
		if err != nil {
			return err
		}
		c := networkConfig{Replay: replay, ExchangeProtocol: exchangeProtocol, Schema: 1, ID: id, Direction: "outbound", Listen: *listen, Upstream: *upstream, Backend: "mitmproxy " + networkBackendVersion, Created: now(), BodyBytes: *body, MaxBytes: *maxBytes, TimeoutSeconds: *timeout, Rules: rules}
		if *stream {
			c.Streaming, c.TimeoutSeconds = true, 0
		}
		c.Capture = *capture
		if *ports != "" {
			for _, v := range strings.Split(*ports, ",") {
				n, e := strconv.Atoi(v)
				if e != nil {
					return e
				}
				c.Ports = append(c.Ports, n)
			}
		}
		if *bypass != "" {
			c.Bypass = strings.Split(*bypass, ",")
		}
		if err := validateCapture(c.Capture, c.Ports, c.Bypass); err != nil {
			return err
		}
		if c.Capture == transparentMode && (!managed || *upstream != "") {
			return errors.New("transparent capture requires a managed outbound source")
		}
		if *upstream != "" {
			c.Direction = "inbound"
		}
		managedDir := ""
		if managed && *session == "" {
			return errors.New("network start requires --session or a current Follow session")
		}
		if *session != "" {
			root, e := dataRoot()
			if e != nil {
				return e
			}
			dir, e := resolveSession(root, *session, true)
			if e != nil {
				return e
			}
			s, e := loadSession(dir)
			if e != nil {
				return e
			}
			c.SessionID = s.ID
			managedDir = dir
		}
		dir, err := filepath.Abs(*directory)
		if err != nil {
			return err
		}
		ca := ""
		if *upstreamCA != "" {
			ca, err = filepath.Abs(*upstreamCA)
			if err != nil {
				return err
			}
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer cancel()
		if managed {
			return startManagedNetwork(managedDir, fs.Arg(0), c, ca, stdout)
		}
		if err := outsideCaptureScope(); err != nil {
			return errors.New("standalone network record must run outside a captured shell; use network start for a managed source")
		}
		return recordNetwork(ctx, dir, c, ca, stdout)
	default:
		return errors.New("usage: follow network start|list|env|probe|stop|terminate|use|record|inspect|validate|export|fixture")
	}
}
