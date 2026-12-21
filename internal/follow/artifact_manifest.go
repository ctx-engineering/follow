package follow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Artifact manifests are external, language-neutral files. v0 manifests are
// agent-only; v1 adds machine-executable steps and checks. Nothing here is
// product specific.

const (
	artifactFormatV0 = "follow-agent-artifact/v0"
	artifactFormatV1 = "follow-agent-artifact/v1"
	maxManifestBytes = 1 << 20
	maxArtifactFiles = 256
)

var (
	artifactNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	placeholderPattern  = regexp.MustCompile(`\{\{([^{}]*)\}\}`)
)

type artifactProvenance struct {
	Kind    string   `json:"kind"`
	Sources []string `json:"sources"`
}

type artifactInput struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Default     any    `json:"default"`
	Description string `json:"description"`
}

type artifactRepository struct {
	ID      string `json:"id"`
	Purpose string `json:"purpose"`
}

type artifactSession struct {
	AutoNetwork bool `json:"auto_network"`
}

type artifactShell struct {
	Name string `json:"name"`
	Cwd  string `json:"cwd,omitempty"`
}

type artifactNetworkSource struct {
	ID        string `json:"id"`
	Capture   string `json:"capture"`
	MaxBytes  int64  `json:"max_bytes,omitempty"`
	BodyBytes int64  `json:"body_bytes,omitempty"`
}

// artifactArgvIf appends arguments when a declared input equals a value, so a
// boolean input can switch a flag without shell text substitution.
type artifactArgvIf struct {
	Input  string   `json:"input"`
	Equals any      `json:"equals"`
	Argv   []string `json:"argv"`
}

type artifactStep struct {
	ID             string           `json:"id"`
	Intent         string           `json:"intent"`
	Instructions   string           `json:"instructions,omitempty"`
	Kind           string           `json:"kind"`
	Shell          string           `json:"shell,omitempty"`
	Argv           []string         `json:"argv,omitempty"`
	ArgvIf         []artifactArgvIf `json:"argv_if,omitempty"`
	Step           string           `json:"step,omitempty"`
	ExpectExit     *int             `json:"expect_exit,omitempty"`
	TimeoutSeconds int              `json:"timeout_seconds"`
}

// artifactAssert checks one value inside bounded JSON output.
type artifactAssert struct {
	Path     string `json:"path"`
	Equals   any    `json:"equals,omitempty"`
	Contains string `json:"contains,omitempty"`
	Exists   *bool  `json:"exists,omitempty"`
}

type artifactCheck struct {
	Type     string           `json:"type"`
	Step     string           `json:"step,omitempty"`
	Equals   *int             `json:"equals,omitempty"`
	Contains string           `json:"contains,omitempty"`
	Regex    string           `json:"regex,omitempty"`
	JSON     []artifactAssert `json:"json,omitempty"`
	Source   string           `json:"source,omitempty"`
	Method   string           `json:"method,omitempty"`
	Path     string           `json:"path,omitempty"`
	Status   *int             `json:"status,omitempty"`
	Count    *int             `json:"count,omitempty"`
	Request  []artifactAssert `json:"request_json,omitempty"`
	Response []artifactAssert `json:"response_json,omitempty"`
	Artifact string           `json:"artifact,omitempty"`
	Checks   []artifactCheck  `json:"checks,omitempty"`
}

type artifactExpectation struct {
	ID        string         `json:"id"`
	Asserts   string         `json:"asserts"`
	Expect    string         `json:"expect"`
	Evidence  []string       `json:"evidence"`
	OnFailure string         `json:"on_failure"`
	Check     *artifactCheck `json:"check,omitempty"`
}

type artifactCleanup struct {
	Scope          string         `json:"scope"`
	Instructions   string         `json:"instructions,omitempty"`
	TimeoutSeconds int            `json:"timeout_seconds"`
	Steps          []artifactStep `json:"steps,omitempty"`
}

// artifactProvide is one service an environment hands over: the managed shell
// running it and the readiness expectation that proves it is usable.
type artifactProvide struct {
	ID          string `json:"id"`
	Shell       string `json:"shell"`
	Description string `json:"description"`
	Endpoint    string `json:"endpoint,omitempty"`
	Ready       string `json:"ready"`
}

// artifactEnvRef names the environment a scenario runs in: by id in the
// scenario's workspace, or (older manifests) by relative path.
type artifactEnvRef struct {
	ID     string         `json:"id,omitempty"`
	Path   string         `json:"path,omitempty"`
	Inputs map[string]any `json:"inputs"`
}

type artifactV1 struct {
	Format        string                  `json:"format"`
	ID            string                  `json:"id"`
	Title         string                  `json:"title"`
	Purpose       string                  `json:"purpose"`
	Kind          string                  `json:"kind,omitempty"`
	Provenance    artifactProvenance      `json:"provenance"`
	Files         []string                `json:"files"`
	Repositories  []artifactRepository    `json:"repositories"`
	Inputs        []artifactInput         `json:"inputs"`
	Prerequisites []string                `json:"prerequisites"`
	Session       *artifactSession        `json:"session,omitempty"`
	Shells        []artifactShell         `json:"shells"`
	Network       []artifactNetworkSource `json:"network,omitempty"`
	Procedure     []artifactStep          `json:"procedure"`
	Expectations  []artifactExpectation   `json:"expectations"`
	Cleanup       artifactCleanup         `json:"cleanup"`
	Limits        []string                `json:"limits"`
	Provides      []artifactProvide       `json:"provides,omitempty"`
	Environment   *artifactEnvRef         `json:"environment,omitempty"`
}

// artifactV0 is the agent-only convention. The runner validates it structurally
// but never executes it.
type artifactV0 struct {
	Format        string               `json:"format"`
	ID            string               `json:"id"`
	Title         string               `json:"title"`
	Purpose       string               `json:"purpose"`
	Kind          string               `json:"kind,omitempty"`
	Provenance    artifactProvenance   `json:"provenance"`
	Files         []string             `json:"files"`
	Repositories  []artifactRepository `json:"repositories"`
	Inputs        []artifactInput      `json:"inputs"`
	Prerequisites []string             `json:"prerequisites"`
	Procedure     []struct {
		ID             string `json:"id"`
		Intent         string `json:"intent"`
		Instructions   string `json:"instructions"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	} `json:"procedure"`
	Expectations []struct {
		ID        string   `json:"id"`
		Asserts   string   `json:"asserts"`
		Expect    string   `json:"expect"`
		Evidence  []string `json:"evidence"`
		OnFailure string   `json:"on_failure"`
	} `json:"expectations"`
	Cleanup struct {
		Scope          string `json:"scope"`
		Instructions   string `json:"instructions"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	} `json:"cleanup"`
	Limits   []string `json:"limits"`
	Provides []struct {
		ID          string `json:"id"`
		Shell       string `json:"shell"`
		Description string `json:"description"`
		Endpoint    string `json:"endpoint,omitempty"`
		Ready       string `json:"ready"`
	} `json:"provides,omitempty"`
	Environment *artifactEnvRef `json:"environment,omitempty"`
}

// ArtifactValidation is the machine-readable result of `artifact validate`.
type artifactValidation struct {
	Valid        bool     `json:"valid"`
	Manifest     string   `json:"manifest"`
	Format       string   `json:"format"`
	Kind         string   `json:"kind"`
	Runnable     bool     `json:"runnable"`
	DeclaredFile int      `json:"declared_files"`
	Steps        int      `json:"automated_steps,omitempty"`
	Checked      []string `json:"checked_expectations,omitempty"`
	NeedsAgent   []string `json:"needs_agent,omitempty"`
	Notes        []string `json:"notes,omitempty"`
}

func readManifestBytes(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("manifest must be a regular file, not a symlink or device")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) > maxManifestBytes {
		return nil, errors.New("manifest exceeds 1 MiB")
	}
	return data, nil
}

// strictDecode rejects unknown fields, trailing data and duplicate object keys.
func strictDecode(data []byte, value any) error {
	if err := rejectDuplicateKeys(data); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(value); err != nil {
		return err
	}
	if _, err := dec.Token(); err == nil {
		return errors.New("trailing data after manifest")
	}
	return nil
}

func rejectDuplicateKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var walk func() error
	walk = func() error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for dec.More() {
				key, err := dec.Token()
				if err != nil {
					return err
				}
				name := key.(string)
				if seen[name] {
					return fmt.Errorf("duplicate JSON object key %q", name)
				}
				seen[name] = true
				if err := walk(); err != nil {
					return err
				}
			}
		case '[':
			for dec.More() {
				if err := walk(); err != nil {
					return err
				}
			}
		}
		_, err = dec.Token()
		return err
	}
	return walk()
}

// loadArtifact reads a manifest and returns its format plus the typed v1
// artifact when the format is v1.
func loadArtifact(path string) (format string, v1 *artifactV1, v0 *artifactV0, err error) {
	data, err := readManifestBytes(path)
	if err != nil {
		return "", nil, nil, err
	}
	var head struct {
		Format string `json:"format"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		return "", nil, nil, fmt.Errorf("manifest is not valid JSON: %w", err)
	}
	switch head.Format {
	case artifactFormatV1:
		var a artifactV1
		if err := strictDecode(data, &a); err != nil {
			return head.Format, nil, nil, fmt.Errorf("schema: %w", err)
		}
		return head.Format, &a, nil, nil
	case artifactFormatV0:
		var a artifactV0
		if err := strictDecode(data, &a); err != nil {
			return head.Format, nil, nil, fmt.Errorf("schema: %w", err)
		}
		return head.Format, nil, &a, nil
	}
	return head.Format, nil, nil, fmt.Errorf("unsupported manifest format %q (want %s or %s)", head.Format, artifactFormatV0, artifactFormatV1)
}

func inputTypeMatches(kind string, value any) bool {
	switch kind {
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "integer":
		n, ok := value.(json.Number)
		if !ok {
			return false
		}
		_, err := n.Int64()
		return err == nil
	case "number":
		n, ok := value.(json.Number)
		if !ok {
			return false
		}
		_, err := n.Float64()
		return err == nil
	}
	return false
}

func checkDeclaredFiles(manifest string, files []string) error {
	if len(files) > maxArtifactFiles {
		return errors.New("declared files exceed 256")
	}
	base := filepath.Dir(manifest)
	seen := map[string]bool{}
	for i, name := range files {
		if err := checkRelativePOSIX(name); err != nil {
			return fmt.Errorf("files/%d: %w", i, err)
		}
		if seen[name] {
			return fmt.Errorf("files/%d duplicates %q", i, name)
		}
		seen[name] = true
		current := base
		parts := strings.Split(name, "/")
		for j, part := range parts {
			current = filepath.Join(current, part)
			info, err := os.Lstat(current)
			if err != nil {
				return fmt.Errorf("files/%d: %w", i, err)
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("files/%d contains a symlink", i)
			}
			if j < len(parts)-1 && !info.IsDir() {
				return fmt.Errorf("files/%d has a non-directory parent", i)
			}
			if j == len(parts)-1 && !info.Mode().IsRegular() {
				return fmt.Errorf("files/%d must be a regular file", i)
			}
		}
		if same, _ := sameFile(current, manifest); same {
			return errors.New("files must not include the manifest itself")
		}
	}
	return nil
}

func sameFile(a, b string) (bool, error) {
	ai, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	return os.SameFile(ai, bi), nil
}

func checkRelativePOSIX(name string) error {
	if name == "" || len(name) > 4096 || strings.ContainsAny(name, "\\:") || strings.HasPrefix(name, "/") {
		return errors.New("must be a normalized relative POSIX path")
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." {
			return errors.New("must be a normalized relative POSIX path")
		}
	}
	return nil
}

func uniqueIDs(label string, ids []string) error {
	seen := map[string]bool{}
	for _, id := range ids {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("empty ID in %s", label)
		}
		if seen[id] {
			return fmt.Errorf("duplicate IDs in %s: %q", label, id)
		}
		seen[id] = true
	}
	return nil
}

func validateArtifactCommon(manifest string, format string, id, title, purpose string, prov artifactProvenance, files []string, repos []artifactRepository, inputs []artifactInput, prerequisites, limits []string) error {
	if format == "" || strings.TrimSpace(id) == "" || strings.TrimSpace(title) == "" || strings.TrimSpace(purpose) == "" {
		return errors.New("id, title and purpose are required")
	}
	switch prov.Kind {
	case "authored", "specified", "observed":
	default:
		return errors.New("provenance/kind must be authored, specified or observed")
	}
	if prov.Sources == nil {
		return errors.New("provenance/sources is required")
	}
	if len(prerequisites) == 0 {
		return errors.New("prerequisites needs at least one entry")
	}
	if len(limits) == 0 {
		return errors.New("limits needs at least one entry")
	}
	repoIDs := make([]string, len(repos))
	for i, r := range repos {
		repoIDs[i] = r.ID
	}
	if err := uniqueIDs("repositories", repoIDs); err != nil {
		return err
	}
	inputIDs := make([]string, len(inputs))
	for i, in := range inputs {
		inputIDs[i] = in.ID
		if !inputTypeMatches(in.Type, in.Default) {
			return fmt.Errorf("input default does not match declared type at inputs/%d", i)
		}
		if strings.TrimSpace(in.Description) == "" {
			return fmt.Errorf("inputs/%d needs a description", i)
		}
	}
	if err := uniqueIDs("inputs", inputIDs); err != nil {
		return err
	}
	return checkDeclaredFiles(manifest, files)
}
