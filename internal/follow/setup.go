package follow

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

func setupDefault() followConfig {
	return followConfig{Version: 2, DefaultNetwork: "egress", Network: map[string]networkProfile{"egress": {Capture: transparentMode, Ports: []int{80, 443}}}}
}

func harnessArguments(agent, prompt string) ([]string, error) {
	switch agent {
	case "claude", "codex", "pi":
		return []string{prompt}, nil
	case "opencode":
		return []string{"--prompt", prompt}, nil
	}
	return nil, errors.New("unknown setup agent")
}
func chooseSetupAgent(preferred string, input io.Reader, out io.Writer) (string, error) {
	if preferred != "" {
		if !knownAgent(preferred) {
			return "", errors.New("agent must be claude, codex, opencode or pi")
		}
		if _, err := exec.LookPath(preferred); err != nil {
			return "", fmt.Errorf("preferred agent %s is not installed on PATH", preferred)
		}
		return preferred, nil
	}
	available := []string{}
	for _, a := range []string{"claude", "codex", "opencode", "pi"} {
		if _, err := exec.LookPath(a); err == nil {
			available = append(available, a)
		}
	}
	if len(available) == 0 {
		return "", errors.New("no supported agent found; install one, or use follow setup --init and edit .follow.json")
	}
	if len(available) == 1 {
		return available[0], nil
	}
	fmt.Fprintln(out, "Choose the agent for this project:")
	for i, a := range available {
		fmt.Fprintf(out, "  %d. %s\n", i+1, a)
	}
	fmt.Fprint(out, "Agent (name or number): ")
	b, err := bufio.NewReader(io.LimitReader(input, 256)).ReadString('\n')
	if err != nil {
		return "", errors.New("choose explicitly with --agent claude|codex|opencode|pi")
	}
	answer := strings.TrimSpace(b)
	if n, e := strconv.Atoi(answer); e == nil && n > 0 && n <= len(available) {
		return available[n-1], nil
	}
	for _, a := range available {
		if a == answer {
			return a, nil
		}
	}
	return "", errors.New("invalid agent selection")
}
func setupPrompt(cwd, target, candidate string) string {
	return fmt.Sprintf(`Configure this project for Follow HTTP(S) capture. Work in %q and honor this project's normal instructions.
Write the proposed configuration ONLY to %q; Follow will validate it and publish it atomically to %q when you exit. Read existing.json beside the candidate for the current target configuration or starter. Write a complete candidate; preserve existing profiles and user settings. Do not write the final config yourself.
Prefer transparent Linux egress capture for new profiles. It captures declared TCP ports (default 80,443) for applications launched with follow run and their descendants. Other ports and configured IP CIDR bypasses stay direct. It requires cgroup v2, nftables and root or noninteractive sudo for a small routing helper; the application keeps the invoking user's identity. Inbound capture still uses reverse mode. Existing version-1/explicit profiles remain compatible; do not silently reinterpret them.
Inspect HTTP client construction, runtime trust settings and launch commands. For transparent profiles, do NOT create proxy adapters, inject proxy variables, enable NODE_USE_ENV_PROXY, or use command_prefix. Follow supplies normal CA-file trust for common clients at launch, retaining system/user trust; custom trust stores or certificate pinning still need explicit coverage checks. Use env only for additional native CA settings. Do not disable TLS verification or remove intentional security controls. Configure nonstandard HTTP ports and explicit IP CIDR bypasses where needed, without claiming database/cache traffic is captured.
You may create minimal durable client-check scripts when required. The word ONLY restricts configuration publication, not these check files. Write checks at final project paths, declare their files, and explain edits. Preserve existing application source and launch settings. Legacy explicit profiles may still require adapters; preserve their helpers and configuration unless deliberately migrating them. If migrating, retain a named explicit profile for rollback and explain any launch prefix that must move into the user's command. Do not delete user helper files, install dependencies/global certificates, edit shell profiles or call production APIs.
The JSON contract is:
{
  "version": 2,
  "agent": "claude|codex|opencode|pi",
  "default_network": "egress",
  "auto_env": true,
  "network": {
    "egress": {
      "capture": "transparent",
      "ports": [80, 443],
      "bypass": [],
      "env": {},
      "command_prefix": [],
      "clients": {
        "client-name": {
          "check": ["executable", "arguments"],
          "files": ["dependency-lockfile", "path/to/client-code"],
          "needs_adapter": ""
        }
      }
    }
  }
}
Use actual values, not the agent enum string. capture is transparent or explicit. ports is a list of TCP destination ports; bypass contains IP CIDRs. command_prefix must be empty for transparent profiles. Normal launch arguments belong after follow run --. Explicit profiles retain their legacy routing/trust env and command_prefix behavior. Show follow network start egress followed by follow run --network egress -- COMMAND; starting a transparent source does not enroll arbitrary commands already running in a shell.
The only placeholders are ${proxy.url}, ${proxy.caFile}, ${config.dir}. No shell expansion occurs. Resolve project paths against the FINAL config's directory, not the temporary candidate's directory. Relative files paths are relative to that final directory.
A client check must use the ACTUAL application HTTP library, GET the URL in FOLLOW_CHECK_URL and require HTTP 200. It must exit nonzero on HTTP/TLS failure. Follow's check uses a temporary response-only HTTPS proxy and tests both trusted and unrelated CA certificates. No real upstream request is needed. Include every adapter/check helper, plus dependency/client/runtime files whose changes invalidate the check, in that client's files list. All referenced runnable files must exist at their final paths before you finish; never reference temporary scratch or candidate paths. Never claim a client is verified based on reading code or a Follow-only probe. When an adapter is implemented and its check is executable, remove needs_adapter and include the check. Keep needs_adapter nonempty and omit check only for a genuine unresolved requirement; explain the specific blocker.
Follow setup --check runs these checks explicitly after publication. Scratch-config checks are provisional, not verification of the published configuration. Do not run broad tests or live app workflows merely to configure networking. Summarize helper files changed, which clients are configured, which require follow run, and specific remaining blockers. Do not describe a profile with missing helpers or unresolved clients as ready. Tell the user to exit this interactive session normally for publication, then run follow setup --check against the final config. Exit this interactive session when the candidate is ready.
`, cwd, candidate, target)
}
func setupTarget(cwd, explicit string, global bool) (string, error) {
	if explicit != "" {
		return filepath.Abs(explicit)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if global {
		return filepath.Join(home, ".follow.json"), nil
	}
	path, dir := projectConfigPath(cwd, home)
	if path != "" && path != filepath.Join(home, ".follow.json") {
		return path, nil
	}
	return filepath.Join(dir, ".follow.json"), nil
}
func fileIdentity(path string) (string, error) {
	h, _, err := digest(path)
	if os.IsNotExist(err) {
		return "missing", nil
	}
	return h, err
}
func publishSetupConfig(target, expected string, c followConfig) error {
	cache, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(cache, "follow", "setup-locks")
	if err := privateDir(dir); err != nil {
		return err
	}
	key := sha256.Sum256([]byte(target))
	unlock, err := fileLock(filepath.Join(dir, hex.EncodeToString(key[:])+".lock"))
	if err != nil {
		return err
	}
	defer unlock()
	if current, err := fileIdentity(target); err != nil || current != expected {
		return errors.New("target configuration changed during setup; candidate not published")
	}
	if err := validateSetupFiles(target, c); err != nil {
		return err
	}
	return atomicJSON(target, c)
}

// Check declarations against the final config directory, never the disposable
// candidate directory. This validates inputs only; it does not execute code or
// establish that a client uses the proxy. Unresolved clients remain explicit.
func validateSetupFiles(target string, c followConfig) error {
	for profile, p := range c.Network {
		for name, client := range p.Clients {
			if len(client.Check) == 0 || client.NeedsAdapter != "" {
				continue
			}
			for _, path := range client.Files {
				path = strings.ReplaceAll(path, "${config.dir}", filepath.Dir(target))
				if !filepath.IsAbs(path) {
					path = filepath.Join(filepath.Dir(target), path)
				}
				resolved, err := filepath.EvalSymlinks(path)
				if err == nil {
					for _, part := range strings.Split(filepath.Clean(resolved), string(os.PathSeparator)) {
						if strings.HasPrefix(part, ".follow-setup-") {
							return fmt.Errorf("%s/%s: declared check input %q is in temporary setup staging; move it to its final path", profile, name, path)
						}
					}
				}
				file, size, err := recoveryFile(path)
				if err != nil {
					return fmt.Errorf("%s/%s: declared check input %q is unavailable; create the helper at its final path or mark this client needs_adapter: %w", profile, name, path, err)
				}
				file.Close()
				if size > 16<<20 {
					return fmt.Errorf("%s/%s: declared check input %q exceeds 16 MiB", profile, name, path)
				}
			}
		}
	}
	return nil
}

func setupCommand(args []string, stdin *os.File, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	agent := fs.String("agent", "", "preferred installed interactive agent")
	explicit := fs.String("config", os.Getenv("FOLLOW_CONFIG"), "configuration file")
	global := fs.Bool("global", false, "write ~/.follow.json")
	migrate := fs.Bool("transparent", false, "migrate one profile to transparent capture; retain an explicit rollback profile")
	initOnly := fs.Bool("init", false, "create a starter without invoking an agent")
	show := fs.Bool("show", false, "show resolved configuration, origins and check status")
	check := fs.Bool("check", false, "run configured client checks against a temporary HTTPS proxy")
	profile := fs.String("network", "", "profile to check")
	client := fs.String("client", "", "check one client")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || (*global && *explicit != "") {
		return errors.New("setup accepts flags only; choose --global or --config")
	}
	modes := 0
	for _, v := range []bool{*initOnly, *show, *check, *migrate} {
		if v {
			modes++
		}
	}
	if modes > 1 {
		return errors.New("choose one of --init, --show, --check")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	target, err := setupTarget(cwd, *explicit, *global)
	if err != nil {
		return err
	}
	if *migrate {
		return migrateTransparent(target, *profile, out)
	}
	if *initOnly {
		if _, err := os.Lstat(target); !os.IsNotExist(err) {
			return errors.New("config already exists or cannot be inspected; left unchanged")
		}
		c := setupDefault()
		if *agent != "" {
			c.Agent = *agent
		}
		if err := validateConfig(c); err != nil {
			return err
		}
		if err := publishSetupConfig(target, "missing", c); err != nil {
			return err
		}
		fmt.Fprintf(out, "Created %s. Client routing is configured, not yet verified.\n", target)
		return nil
	}
	resolved, err := resolveConfig(cwd, *explicit)
	if os.IsNotExist(err) && *explicit != "" && !*check && !*show {
		resolved, err = resolveConfig(cwd, "")
	}
	if err != nil {
		return err
	}
	if *global {
		resolved, err = resolveConfig(cwd, target)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if *show {
		checks := setupStatuses(resolved)
		return json.NewEncoder(out).Encode(struct {
			resolvedConfig
			Checks map[string]string `json:"checks"`
		}{resolved, checks})
	}
	if *check {
		return checkSetup(resolved, *profile, *client, out, stderr)
	}
	if !isTerminal(stdin) {
		return errors.New("agent-assisted setup requires a terminal; use --init, --show or --check for noninteractive use")
	}
	offerWorkspace(cwd, stdin, out)
	preferred := *agent
	if preferred == "" {
		preferred = resolved.Config.Agent
	}
	chosen, err := chooseSetupAgent(preferred, stdin, out)
	if err != nil {
		return err
	}
	existing := setupDefault()
	if c, err := configAt(target); err == nil {
		existing = c
	} else if !os.IsNotExist(err) {
		return err
	}
	before, err := fileIdentity(target)
	if err != nil {
		return err
	}
	staging, err := os.MkdirTemp(filepath.Dir(target), ".follow-setup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	candidate := filepath.Join(staging, "candidate.json")
	existing.Agent = chosen
	if err := atomicJSON(filepath.Join(staging, "existing.json"), existing); err != nil {
		return err
	}
	prompt := setupPrompt(cwd, target, candidate)
	argv, err := harnessArguments(chosen, prompt)
	if err != nil {
		return err
	}
	cmd := exec.Command(chosen, argv...)
	cmd.Dir = cwd
	cmd.Env = withoutFollowEnvironment(os.Environ())
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, out, stderr
	fmt.Fprintf(out, "Opening %s to configure %s.\n", chosen, target)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("setup agent did not complete; configuration not published: %w", err)
	}
	result, err := configAt(candidate)
	if err != nil {
		return fmt.Errorf("agent output rejected; configuration not published: %w", err)
	}
	// Selecting the harness is a user preference, not an agent inference.
	result.Agent = chosen
	if err := publishSetupConfig(target, before, result); err != nil {
		return err
	}
	fmt.Fprintf(out, "Saved %s. Run follow setup --config %s --check to verify the actual clients. Start a new Follow session to use this configuration.\n", target, shellQuote(target))
	return nil
}

func migrateTransparent(target, name string, out io.Writer) error {
	before, err := fileIdentity(target)
	if err != nil {
		return err
	}
	c, err := configAt(target)
	if err != nil {
		return err
	}
	if name == "" {
		name = c.DefaultNetwork
	}
	if name == "" {
		name = "egress"
	}
	p, ok := c.Network[name]
	if !ok {
		return errors.New("profile missing from target config")
	}
	if p.Capture == transparentMode {
		fmt.Fprintln(out, "Profile already uses transparent capture")
		return nil
	}
	if len(p.CommandPrefix) > 0 {
		return errors.New("profile has command_prefix launch code; use follow setup to review it before migration (transparent profiles do not execute adapters)")
	}
	backup := name + "-explicit"
	if validateAlias(backup) != nil {
		return errors.New("profile name too long for migration backup")
	}
	if _, ok := c.Network[backup]; ok {
		return errors.New("explicit rollback profile already exists; left configuration unchanged")
	}
	original := p
	original.Capture = "explicit"
	c.Network[backup] = original
	p.Capture = transparentMode
	p.Env = map[string]*string{}
	for k, v := range original.Env {
		if !strings.Contains(strings.ToUpper(k), "PROXY") && k != "NODE_USE_ENV_PROXY" {
			p.Env[k] = v
		}
	}
	p.Ports = []int{80, 443}
	c.Network[name] = p
	c.Version = 2
	if err = publishSetupConfig(target, before, c); err != nil {
		return err
	}
	fmt.Fprintf(out, "Migrated %s; kept %s for rollback. Start a new Follow session and use follow run. Recheck actual clients with follow setup --check.\n", name, backup)
	return nil
}

// offerWorkspace asks, during interactive setup, to create an artifact
// workspace when none covers cwd. Declining changes nothing.
func offerWorkspace(cwd string, in io.Reader, out io.Writer) {
	if _, err := currentWorkspace(cwd, ""); !errors.Is(err, errNoWorkspace) {
		return
	}
	fmt.Fprintf(out, "No artifact workspace covers %s. Follow keeps scenario and environment artifacts in a workspace bound to a folder (one repository, or a parent folder of several).\n", cwd)
	fmt.Fprintf(out, "Create one for %s? [y/N, or the folder to bind]: ", cwd)
	answer := strings.TrimSpace(readLine(in, 4096))
	dir := ""
	switch strings.ToLower(answer) {
	case "y", "yes":
		dir = cwd
	case "", "n", "no":
		fmt.Fprintln(out, "Skipped. Create one later with follow artifact workspace init [DIR].")
		return
	default:
		dir = answer
	}
	w, _, err := initWorkspace(dir, "")
	if err != nil {
		fmt.Fprintf(out, "Workspace not created: %v\n", err)
		return
	}
	fmt.Fprintf(out, "Workspace %s serves %s (store %s).\n", w.Key, w.SourcePath, w.Store)
}

// readLine reads one line without buffering past it, so later prompts still
// see their input.
func readLine(in io.Reader, max int) string {
	var b []byte
	one := make([]byte, 1)
	for len(b) < max {
		n, err := in.Read(one)
		if n == 1 {
			if one[0] == '\n' {
				break
			}
			b = append(b, one[0])
		}
		if err != nil {
			break
		}
	}
	return string(b)
}
