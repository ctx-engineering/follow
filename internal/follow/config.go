package follow

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

type clientSetup struct {
	Check        []string `json:"check,omitempty"`
	Files        []string `json:"files,omitempty"`
	NeedsAdapter string   `json:"needs_adapter,omitempty"`
}
type networkProfile struct {
	Capture       string                 `json:"capture,omitempty"`
	Ports         []int                  `json:"ports,omitempty"`
	Bypass        []string               `json:"bypass,omitempty"`
	Env           map[string]*string     `json:"env,omitempty"`
	CommandPrefix []string               `json:"command_prefix,omitempty"`
	Clients       map[string]clientSetup `json:"clients,omitempty"`
}
type followConfig struct {
	Version        int                       `json:"version"`
	Agent          string                    `json:"agent,omitempty"`
	DefaultNetwork string                    `json:"default_network,omitempty"`
	AutoEnv        *bool                     `json:"auto_env,omitempty"`
	Network        map[string]networkProfile `json:"network,omitempty"`
}
type resolvedConfig struct {
	Config    followConfig `json:"config"`
	Sources   []string     `json:"sources"`
	Directory string       `json:"directory"`
}

var environmentName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func routingVariable(k string) bool {
	switch k {
	case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS", "NODE_USE_ENV_PROXY", "FOLLOW_INGRESS_URL":
		return true
	}
	return environmentName.MatchString(k) && !strings.HasPrefix(k, "FOLLOW_") && (strings.HasSuffix(k, "_PROXY") || strings.HasSuffix(k, "_CA_FILE") || strings.HasSuffix(k, "_CA_BUNDLE"))
}
func knownAgent(a string) bool { return a == "claude" || a == "codex" || a == "opencode" || a == "pi" }
func validateTemplate(v string) error {
	if len(v) > 8192 || strings.ContainsRune(v, 0) {
		return errors.New("configuration value is too long or contains NUL")
	}
	for _, token := range []string{"${proxy.url}", "${proxy.caFile}", "${config.dir}"} {
		v = strings.ReplaceAll(v, token, "")
	}
	if strings.Contains(v, "${") {
		return errors.New("unknown placeholder; use ${proxy.url}, ${proxy.caFile}, or ${config.dir}")
	}
	return nil
}
func validateConfig(c followConfig) error {
	if (c.Version != 1 && c.Version != 2) || (c.Agent != "" && !knownAgent(c.Agent)) || (c.DefaultNetwork != "" && validateAlias(c.DefaultNetwork) != nil) || len(c.Network) > 32 {
		return errors.New("invalid .follow.json version, agent, default network or profile count")
	}
	for name, p := range c.Network {
		if err := validateCapture(p.Capture, p.Ports, p.Bypass); err != nil {
			return err
		}
		if p.Capture == transparentMode && len(p.CommandPrefix) > 0 {
			return errors.New("transparent profiles do not load command_prefix adapters; put ordinary launch arguments after follow run --")
		}
		if validateAlias(name) != nil || len(p.Env) > 32 || len(p.CommandPrefix) > 32 || len(p.Clients) > 16 {
			return fmt.Errorf("invalid network profile %q", name)
		}
		for k, v := range p.Env {
			if !routingVariable(k) {
				return fmt.Errorf("%s is not a routing/trust variable; use command_prefix with follow run for client launch options", k)
			}
			if v != nil {
				if err := validateTemplate(*v); err != nil {
					return err
				}
			}
		}
		for _, v := range p.CommandPrefix {
			if err := validateTemplate(v); err != nil {
				return err
			}
		}
		for name, c := range p.Clients {
			if validateAlias(name) != nil || len(c.Check) > 64 || len(c.Files) > 32 || len(c.NeedsAdapter) > 2048 {
				return errors.New("invalid client setup")
			}
			for _, v := range append(append([]string{}, c.Check...), c.Files...) {
				if err := validateTemplate(v); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
func mergeConfig(base, next followConfig) followConfig {
	if next.Agent != "" {
		base.Agent = next.Agent
	}
	if next.DefaultNetwork != "" {
		base.DefaultNetwork = next.DefaultNetwork
	}
	if next.AutoEnv != nil {
		base.AutoEnv = next.AutoEnv
	}
	if base.Network == nil {
		base.Network = map[string]networkProfile{}
	}
	for name, p := range next.Network {
		old := base.Network[name]
		if p.Capture != "" {
			old.Capture = p.Capture
		}
		if p.Ports != nil {
			old.Ports = p.Ports
		}
		if p.Bypass != nil {
			old.Bypass = p.Bypass
		}
		if old.Env == nil {
			old.Env = map[string]*string{}
		}
		for k, v := range p.Env {
			old.Env[k] = v
		}
		if p.CommandPrefix != nil {
			old.CommandPrefix = p.CommandPrefix
		}
		if old.Clients == nil {
			old.Clients = map[string]clientSetup{}
		}
		for k, v := range p.Clients {
			old.Clients[k] = v
		}
		base.Network[name] = old
	}
	if next.Version == 2 {
		base.Version = 2
	}
	return base
}
func configAt(path string) (followConfig, error) {
	var c followConfig
	if err := strictNetworkJSON(path, &c); err != nil {
		return c, err
	}
	if err := validateConfig(c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}
func resolveConfigPaths(c followConfig, dir string) followConfig {
	for name, p := range c.Network {
		for k, v := range p.Env {
			if v != nil {
				s := strings.ReplaceAll(*v, "${config.dir}", dir)
				p.Env[k] = &s
			}
		}
		for i, v := range p.CommandPrefix {
			p.CommandPrefix[i] = strings.ReplaceAll(v, "${config.dir}", dir)
		}
		for name, client := range p.Clients {
			for i, v := range client.Check {
				client.Check[i] = strings.ReplaceAll(v, "${config.dir}", dir)
			}
			for i, v := range client.Files {
				v = strings.ReplaceAll(v, "${config.dir}", dir)
				if !filepath.IsAbs(v) {
					v = filepath.Join(dir, v)
				}
				client.Files[i] = v
			}
			p.Clients[name] = client
		}
		c.Network[name] = p
	}
	return c
}
func projectConfigPath(cwd, home string) (string, string) {
	// Stop at the closest repository boundary, including worktree .git files.
	for dir := cwd; ; dir = filepath.Dir(dir) {
		p := filepath.Join(dir, ".follow.json")
		if _, err := os.Lstat(p); err == nil {
			return p, dir
		}
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return "", dir
		}
		if dir == home || filepath.Dir(dir) == dir {
			return "", cwd
		}
	}
}
func resolveConfig(cwd, explicit string) (resolvedConfig, error) {
	cwd, err := filepath.Abs(cwd)
	if err != nil {
		return resolvedConfig{}, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return resolvedConfig{}, err
	}
	return resolveConfigHome(cwd, explicit, home)
}
func resolveConfigHome(cwd, explicit, home string) (resolvedConfig, error) {
	var err error
	r := resolvedConfig{Config: followConfig{Version: 1, DefaultNetwork: "egress", Network: map[string]networkProfile{}}, Directory: cwd, Sources: []string{}}
	homePath := filepath.Join(home, ".follow.json")
	paths := []string{}
	if _, err := os.Lstat(homePath); err == nil {
		paths = append(paths, homePath)
	} else if !os.IsNotExist(err) {
		return r, err
	}
	project, _ := projectConfigPath(cwd, home)
	if explicit != "" {
		project, err = filepath.Abs(explicit)
		if err != nil {
			return r, err
		}
	}
	if project != "" && project != homePath {
		paths = append(paths, project)
	}
	for _, path := range paths {
		c, err := configAt(path)
		if err != nil {
			return r, err
		}
		r.Config = mergeConfig(r.Config, resolveConfigPaths(c, filepath.Dir(path)))
		r.Sources = append(r.Sources, path)
	}
	if len(r.Sources) == 0 {
		r.Config = setupDefault()
	}
	return r, nil
}
func sessionSetup(s Session) (resolvedConfig, error) {
	var r resolvedConfig
	err := readJSON(filepath.Join(s.Runtime, "setup.json"), &r)
	if os.IsNotExist(err) && s.Schema < 9 {
		return resolvedConfig{Config: followConfig{Version: 1, DefaultNetwork: "egress"}}, nil
	}
	return r, err
}
func defaultRouting(status managedNetworkStatus, direction string) map[string]*string {
	result := map[string]*string{}
	set := func(k, v string) { result[k] = &v }
	if direction == "inbound" {
		set("FOLLOW_INGRESS_URL", "http://"+status.Listen)
		return result
	}
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		set(k, "http://"+status.Listen)
	}
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		set(k, "")
	}
	for _, k := range []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "NODE_EXTRA_CA_CERTS"} {
		set(k, status.CA)
	}
	return result
}
func profileEnvironment(p networkProfile, status managedNetworkStatus, direction string) map[string]*string {
	env := defaultRouting(status, direction)
	if p.Capture == transparentMode {
		for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy", "NO_PROXY", "no_proxy", "NODE_USE_ENV_PROXY"} {
			env[k] = nil
		}
	}
	for k, v := range p.Env {
		if p.Capture == transparentMode && (strings.Contains(strings.ToUpper(k), "PROXY") || k == "NODE_USE_ENV_PROXY") {
			continue
		}
		if v == nil {
			env[k] = nil
		} else {
			s := expandProxy(*v, status)
			env[k] = &s
		}
	}
	return env
}
func expandProxy(s string, status managedNetworkStatus) string {
	return strings.NewReplacer("${proxy.url}", "http://"+status.Listen, "${proxy.caFile}", status.CA).Replace(s)
}
func mergeEnvironment(base []string, values map[string]*string) []string {
	result := []string{}
	for _, entry := range base {
		k, _, _ := strings.Cut(entry, "=")
		if _, ok := values[k]; !ok {
			result = append(result, entry)
		}
	}
	for k, v := range values {
		if v != nil {
			result = append(result, k+"="+*v)
		}
	}
	return result
}
func configJSON(c followConfig) string { b, _ := json.MarshalIndent(c, "", "  "); return string(b) }
