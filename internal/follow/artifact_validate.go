package follow

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const artifactUsage = `follow artifact — deterministic execution of external artifacts

  follow artifact list [--json] [--all | --workspace W] [--kind scenario|environment] [--drafts] [--validate]
  follow artifact validate [--json] [--workspace W] MANIFEST|ID
  follow artifact plan [--json] [--start] [--workspace W] [--input NAME=VALUE]... MANIFEST|ID
  follow artifact start [--json] [--watch] [--workspace W] [--input NAME=VALUE]... [--attempt-dir DIR] MANIFEST|ID
  follow artifact run [--json] [--watch] [--workspace W] [--input NAME=VALUE]... [--attempt-dir DIR] [--keep-session] MANIFEST|ID
  follow artifact eval [--json] ATTEMPT_DIR
  follow artifact resume [--json] [--watch] [--keep-session] ATTEMPT_DIR
  follow artifact teardown [--json] [--keep-session] ATTEMPT_DIR
  follow artifact copy [--json] [--workspace W] ID --to WORKSPACE
  follow artifact workspace [--json] [--workspace W]
  follow artifact workspace init [--json] [--name NAME] [DIR]
  follow artifact workspace list [--json]
  follow artifact workspace import [--json] [--dry-run] [--workspace W] DIR

Workspaces: artifacts are stored by Follow in $FOLLOW_HOME/workspaces/<name>-<hash>
(default ~/.follow), one workspace per bound folder: a repository or a parent
folder of several. init writes .follow-workspace.json in that folder; every
folder below it uses the workspace. --workspace, then FOLLOW_WORKSPACE, override
the pointer. Scenarios live in scenarios/, environments in envs/; a draft is
artifact.draft.json, a reviewed artifact artifact.json, and ids are unique per
workspace. A command given an ID (or WORKSPACE:ID) instead of a path looks it up.
A scenario names its environment by id ({"id": ..., "inputs": ...}) or, in older
manifests, by relative path. copy brings the environment along; import copies a
legacy folder in (drafts/ folded, environment paths turned into ids) and leaves
it unchanged.

Manifests are external files. follow-agent-artifact/v1 declares automated steps
and checks that the runner executes without an agent; expectations without a
check, or whose evidence cannot decide them, are reported unknown with needs:
agent. v0 manifests are validated structurally and stay agent-run.
start runs the same procedure but, instead of cleaning up, hands over the live
recording session (any artifact kind) with cleanup deferred to teardown. A
scenario is handed over whenever its procedure completed, whatever its checks
say; the live verdict is reported. A failed setup or procedure step is not
handed over.
--watch shows every shell of the attempt side by side in this terminal,
read-only and at its recorded size, highlights the shell the current step acts
in and explains the step on a bottom ribbon. A settled shell shows only the
lines its checks read (previewed after each step, never in the report), or one
line when its checks pass. Ctrl-b l flips a selected tile between live and
evidence, Ctrl-b n brings the next shell up live, Ctrl-b d stops watching and
the run continues; it detaches before the report is printed. Watching never changes a step, a verdict or
evidence.
Exit codes: 0 passed (or handed over), 1 failed, 2 invalid or blocked, 3 unknown (needs agent
judgment or more evidence), 4 interrupted or awaiting a human checkpoint.
`

func artifactCommand(args []string, out, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		_, err := fmt.Fprint(out, artifactUsage)
		return err
	}
	var err error
	switch args[0] {
	case "validate":
		err = artifactValidateCommand(args[1:], out, stderr)
	case "plan":
		err = artifactPlanCommand(args[1:], out, stderr)
	case "start":
		err = artifactStartCommand(args[1:], out, stderr)
	case "run":
		err = artifactRunCommand(args[1:], out, stderr)
	case "eval":
		err = artifactEvalCommand(args[1:], out, stderr)
	case "resume":
		err = artifactResumeCommand(args[1:], out, stderr)
	case "teardown":
		err = artifactTeardownCommand(args[1:], out, stderr)
	case "workspace":
		err = artifactWorkspaceCommand(args[1:], out, stderr)
	case "list":
		err = artifactListCommand(args[1:], out, stderr)
	case "copy":
		err = artifactCopyCommand(args[1:], out, stderr)
	default:
		return fmt.Errorf("unknown artifact command %q; run follow artifact help", args[0])
	}
	return err
}

func artifactValidateCommand(args []string, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("artifact validate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print structured result")
	ws := fs.String("workspace", "", "workspace key or name to look an artifact id up in")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: follow artifact validate [--json] [--workspace W] MANIFEST|ID")
	}
	path, err := resolveArtifactArg(fs.Arg(0), *ws)
	if err != nil {
		return err
	}
	result, err := validateArtifactFile(path)
	if err != nil {
		if *asJSON {
			enc := json.NewEncoder(out)
			_ = enc.Encode(map[string]any{"valid": false, "manifest": path, "error": err.Error()})
			return commandExit(2)
		}
		fmt.Fprintf(stderr, "Invalid artifact: %v\n", err)
		return commandExit(2)
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(result)
	}
	fmt.Fprintf(out, "Valid %s (%s), %d declared files.\n", result.Kind, result.Format, result.DeclaredFile)
	if result.Runnable {
		fmt.Fprintf(out, "Runnable: %d automated steps; %d expectations with checks", result.Steps, len(result.Checked))
		if len(result.NeedsAgent) > 0 {
			fmt.Fprintf(out, "; %d need agent judgment (%s)", len(result.NeedsAgent), strings.Join(result.NeedsAgent, ", "))
		}
		fmt.Fprintln(out)
	}
	for _, n := range result.Notes {
		fmt.Fprintln(out, "Note:", n)
	}
	return nil
}

func validateArtifactFile(path string) (artifactValidation, error) {
	format, v1, v0, err := loadArtifact(path)
	if err != nil {
		return artifactValidation{}, err
	}
	if v1 != nil {
		return validateArtifactV1(path, v1)
	}
	if v0 != nil {
		return validateArtifactV0(path, v0, format)
	}
	return artifactValidation{}, errors.New("unreachable manifest state")
}

func validateArtifactV0(path string, a *artifactV0, format string) (artifactValidation, error) {
	if err := validateArtifactCommon(path, format, a.ID, a.Title, a.Purpose, a.Provenance, a.Files, a.Repositories, a.Inputs, a.Prerequisites, a.Limits); err != nil {
		return artifactValidation{}, err
	}
	if len(a.Procedure) == 0 || len(a.Expectations) == 0 {
		return artifactValidation{}, errors.New("procedure and expectations need at least one entry")
	}
	var ids []string
	for _, p := range a.Procedure {
		ids = append(ids, p.ID)
		if p.TimeoutSeconds < 1 || p.TimeoutSeconds > 3600 {
			return artifactValidation{}, fmt.Errorf("procedure %q timeout_seconds must be 1-3600", p.ID)
		}
	}
	if err := uniqueIDs("procedure", ids); err != nil {
		return artifactValidation{}, err
	}
	exp := map[string]bool{}
	ids = nil
	for _, e := range a.Expectations {
		ids = append(ids, e.ID)
		exp[e.ID] = true
	}
	if err := uniqueIDs("expectations", ids); err != nil {
		return artifactValidation{}, err
	}
	kind := a.Kind
	if kind == "" {
		kind = "scenario"
	}
	if kind != "scenario" && kind != "environment" {
		return artifactValidation{}, errors.New("kind must be scenario or environment")
	}
	if (kind == "environment") != (len(a.Provides) > 0) {
		return artifactValidation{}, errors.New("provides is required for, and only allowed on, environments")
	}
	if kind == "environment" && a.Environment != nil {
		return artifactValidation{}, errors.New("environments cannot reference environments")
	}
	for i, p := range a.Provides {
		if !exp[p.Ready] {
			return artifactValidation{}, fmt.Errorf("provides/%d/ready must name an expectation ID", i)
		}
	}
	if a.Cleanup.Scope == "" || a.Cleanup.TimeoutSeconds < 1 || a.Cleanup.TimeoutSeconds > 3600 {
		return artifactValidation{}, errors.New("cleanup needs scope and timeout_seconds 1-3600")
	}
	if kind == "scenario" && a.Environment != nil {
		if err := validateEnvironmentReference(path, a); err != nil {
			return artifactValidation{}, err
		}
	}
	return artifactValidation{
		Valid: true, Manifest: path, Format: format, Kind: kind, Runnable: false,
		DeclaredFile: len(a.Files),
		Notes:        []string{"v0 manifests are agent-run; use follow-artifact-run. Add automation with format " + artifactFormatV1 + " to run without an agent."},
	}, nil
}

// artifactScope is what placeholders may reference in one manifest.
type artifactScope struct {
	inputs  map[string]string
	network map[string]bool
}

func (s artifactScope) allowed(name string) bool {
	switch {
	case name == "attempt.dir", name == "attempt.id", name == "snapshot", name == "session":
		return true
	case strings.HasPrefix(name, "input."):
		_, ok := s.inputs[strings.TrimPrefix(name, "input.")]
		return ok
	case strings.HasPrefix(name, "network.") && strings.HasSuffix(name, ".ready"):
		return s.network[strings.TrimSuffix(strings.TrimPrefix(name, "network."), ".ready")]
	}
	return false
}

func (s artifactScope) checkString(where, value string) error {
	for _, m := range placeholderPattern.FindAllStringSubmatch(value, -1) {
		if !s.allowed(strings.TrimSpace(m[1])) {
			return fmt.Errorf("%s: unknown placeholder {{%s}}", where, m[1])
		}
	}
	rest := placeholderPattern.ReplaceAllString(value, "")
	if strings.Contains(rest, "{{") || strings.Contains(rest, "}}") {
		return fmt.Errorf("%s: malformed placeholder", where)
	}
	return nil
}

// artifactExtra is what an environment contributes to a scenario's scope.
type artifactExtra struct {
	shells  map[string]bool
	network map[string]bool
}

func validateArtifactV1(path string, a *artifactV1) (artifactValidation, error) {
	kind := a.Kind
	if kind == "" {
		kind = "scenario"
	}
	if kind != "scenario" && kind != "environment" {
		return artifactValidation{}, errors.New("kind must be scenario or environment")
	}
	var extra artifactExtra
	if kind == "environment" {
		if a.Environment != nil {
			return artifactValidation{}, errors.New("environments cannot reference environments")
		}
		if len(a.Provides) == 0 {
			return artifactValidation{}, errors.New("an environment needs provides")
		}
	} else if len(a.Provides) > 0 {
		return artifactValidation{}, errors.New("provides is only allowed on environments")
	}
	if a.Environment != nil {
		env, envPath, err := loadEnvironmentV1(path, a)
		if err != nil {
			return artifactValidation{}, err
		}
		if _, err := validateArtifactV1(envPath, env); err != nil {
			return artifactValidation{}, fmt.Errorf("environment manifest: %w", err)
		}
		extra.shells, extra.network = map[string]bool{}, map[string]bool{}
		for _, sh := range env.Shells {
			extra.shells[sh.Name] = true
		}
		for _, n := range env.Network {
			extra.network[n.ID] = true
		}
		if err := checkEnvironmentBindings(a, env); err != nil {
			return artifactValidation{}, err
		}
	}
	return validateArtifactV1Body(path, a, kind, extra)
}

// loadEnvironmentV1 resolves and loads a scenario's referenced v1 environment.
func loadEnvironmentV1(manifest string, a *artifactV1) (*artifactV1, string, error) {
	target, err := resolveEnvironmentRef(manifest, a.Environment.Path, a.Environment.ID)
	if err != nil {
		return nil, "", err
	}
	_, env, _, err := loadArtifact(target)
	if err != nil {
		return nil, "", fmt.Errorf("environment manifest: %w", err)
	}
	if env == nil {
		return nil, "", errors.New("environment must reference a v1 manifest")
	}
	if env.Kind != "environment" {
		return nil, "", errors.New("environment must reference an artifact with kind environment")
	}
	return env, target, nil
}

func checkEnvironmentBindings(a, env *artifactV1) error {
	declared := map[string]string{}
	for _, in := range env.Inputs {
		declared[in.ID] = in.Type
	}
	own := map[string]string{}
	for _, in := range a.Inputs {
		own[in.ID] = in.Type
	}
	for name, value := range a.Environment.Inputs {
		kind, ok := declared[name]
		if !ok {
			return fmt.Errorf("environment/inputs/%s is not an environment input", name)
		}
		if ref, isRef := value.(map[string]any); isRef {
			from, _ := ref["from_input"].(string)
			if len(ref) != 1 || own[from] != kind {
				return fmt.Errorf("environment/inputs/%s must reference a scenario input of type %s", name, kind)
			}
		} else if !inputTypeMatches(kind, value) {
			return fmt.Errorf("environment/inputs/%s does not match declared type %s", name, kind)
		}
	}
	return nil
}

func validateArtifactV1Body(path string, a *artifactV1, kind string, extra artifactExtra) (artifactValidation, error) {
	if err := validateArtifactCommon(path, a.Format, a.ID, a.Title, a.Purpose, a.Provenance, a.Files, a.Repositories, a.Inputs, a.Prerequisites, a.Limits); err != nil {
		return artifactValidation{}, err
	}
	scope := artifactScope{inputs: map[string]string{}, network: map[string]bool{}}
	for _, in := range a.Inputs {
		scope.inputs[in.ID] = in.Type
	}
	files := map[string]bool{}
	for _, f := range a.Files {
		files[f] = true
	}
	shells := map[string]bool{}
	for i, sh := range a.Shells {
		if !artifactNamePattern.MatchString(sh.Name) {
			return artifactValidation{}, fmt.Errorf("shells/%d name must match %s", i, artifactNamePattern)
		}
		if sh.Name == "main" {
			return artifactValidation{}, fmt.Errorf("shells/%d: \"main\" is the session's own shell; choose another name", i)
		}
		if shells[sh.Name] {
			return artifactValidation{}, fmt.Errorf("duplicate IDs in shells: %q", sh.Name)
		}
		shells[sh.Name] = true
		if err := scope.checkString(fmt.Sprintf("shells/%d/cwd", i), sh.Cwd); err != nil {
			return artifactValidation{}, err
		}
	}
	if len(shells) == 0 && kind == "environment" || len(shells) == 0 && len(extra.shells) == 0 {
		return artifactValidation{}, errors.New("shells needs at least one entry")
	}
	for name := range shells {
		if extra.shells[name] {
			return artifactValidation{}, fmt.Errorf("shell %q is also declared by the environment", name)
		}
	}
	shellScope := map[string]bool{}
	for name := range shells {
		shellScope[name] = true
	}
	for name := range extra.shells {
		shellScope[name] = true
	}
	for i, n := range a.Network {
		if !artifactNamePattern.MatchString(n.ID) {
			return artifactValidation{}, fmt.Errorf("network/%d id must match %s", i, artifactNamePattern)
		}
		if scope.network[n.ID] {
			return artifactValidation{}, fmt.Errorf("duplicate IDs in network: %q", n.ID)
		}
		scope.network[n.ID] = true
		if n.Capture != "explicit" {
			return artifactValidation{}, fmt.Errorf("network/%d capture must be explicit", i)
		}
		if n.MaxBytes < 0 || n.BodyBytes < 0 {
			return artifactValidation{}, fmt.Errorf("network/%d byte limits must be positive", i)
		}
	}
	for id := range extra.network {
		if scope.network[id] {
			return artifactValidation{}, fmt.Errorf("network source %q is also declared by the environment", id)
		}
		scope.network[id] = true
	}
	if len(a.Procedure) == 0 {
		return artifactValidation{}, errors.New("procedure needs at least one step")
	}
	steps := map[string]*artifactStep{}
	var all []string
	if err := validateSteps("procedure", a.Procedure, shellScope, scope, steps, true); err != nil {
		return artifactValidation{}, err
	}
	for _, s := range a.Procedure {
		all = append(all, s.ID)
	}
	if a.Cleanup.Scope == "" || a.Cleanup.TimeoutSeconds < 1 || a.Cleanup.TimeoutSeconds > 3600 {
		return artifactValidation{}, errors.New("cleanup needs scope and timeout_seconds 1-3600")
	}
	if err := validateSteps("cleanup/steps", a.Cleanup.Steps, shellScope, scope, steps, false); err != nil {
		return artifactValidation{}, err
	}
	for _, s := range a.Cleanup.Steps {
		all = append(all, s.ID)
	}
	if err := uniqueIDs("steps", all); err != nil {
		return artifactValidation{}, err
	}
	if len(a.Expectations) == 0 {
		return artifactValidation{}, errors.New("expectations needs at least one entry")
	}
	var expIDs []string
	result := artifactValidation{Valid: true, Manifest: path, Format: a.Format, Kind: kind, Runnable: true, DeclaredFile: len(a.Files), Steps: len(all)}
	for i := range a.Expectations {
		e := &a.Expectations[i]
		expIDs = append(expIDs, e.ID)
		if e.Asserts == "" || e.Expect == "" || e.OnFailure == "" || len(e.Evidence) == 0 {
			return artifactValidation{}, fmt.Errorf("expectations/%d needs asserts, expect, evidence and on_failure", i)
		}
		if e.Check == nil {
			result.NeedsAgent = append(result.NeedsAgent, e.ID)
			continue
		}
		if err := validateCheck(fmt.Sprintf("expectations/%d/check", i), e.Check, steps, scope, files); err != nil {
			return artifactValidation{}, err
		}
		result.Checked = append(result.Checked, e.ID)
	}
	if err := uniqueIDs("expectations", expIDs); err != nil {
		return artifactValidation{}, err
	}
	if kind == "environment" {
		if err := validateEnvironmentKind(a, shells); err != nil {
			return artifactValidation{}, err
		}
	}
	return result, nil
}

// validateEnvironmentKind enforces the environment conventions: readiness
// checks only (no log baselines, which a setup recording cannot reproduce), and
// every provided service names a shell and a decided readiness expectation.
func validateEnvironmentKind(a *artifactV1, shells map[string]bool) error {
	checks := map[string]*artifactCheck{}
	for i := range a.Expectations {
		checks[a.Expectations[i].ID] = a.Expectations[i].Check
		if c := a.Expectations[i].Check; c != nil && containsCheckType(c, "logs_same") {
			return fmt.Errorf("expectations/%d: environments carry readiness checks only, not log baselines", i)
		}
	}
	for _, s := range a.Procedure {
		if s.Kind == "checkpoint" {
			return errors.New("environments cannot contain checkpoint steps")
		}
	}
	var ids []string
	for i, p := range a.Provides {
		ids = append(ids, p.ID)
		if !shells[p.Shell] {
			return fmt.Errorf("provides/%d shell %q is not declared", i, p.Shell)
		}
		c, ok := checks[p.Ready]
		if !ok || c == nil {
			return fmt.Errorf("provides/%d/ready must name an expectation with a check", i)
		}
		if strings.TrimSpace(p.Description) == "" {
			return fmt.Errorf("provides/%d needs a description", i)
		}
	}
	return uniqueIDs("provides", ids)
}

func containsCheckType(c *artifactCheck, kind string) bool {
	if c.Type == kind {
		return true
	}
	for i := range c.Checks {
		if containsCheckType(&c.Checks[i], kind) {
			return true
		}
	}
	return false
}

func validateSteps(label string, list []artifactStep, shells map[string]bool, scope artifactScope, seen map[string]*artifactStep, allowService bool) error {
	for i := range list {
		s := &list[i]
		where := fmt.Sprintf("%s/%d", label, i)
		if !artifactNamePattern.MatchString(s.ID) {
			return fmt.Errorf("%s id must match %s", where, artifactNamePattern)
		}
		if _, dup := seen[s.ID]; dup {
			return fmt.Errorf("duplicate IDs in steps: %q", s.ID)
		}
		if strings.TrimSpace(s.Intent) == "" {
			return fmt.Errorf("%s needs an intent", where)
		}
		if s.Kind != "checkpoint" && (s.TimeoutSeconds < 1 || s.TimeoutSeconds > 3600) {
			return fmt.Errorf("%s timeout_seconds must be 1-3600", where)
		}
		if s.Kind != "service" && s.Kind != "checkpoint" && s.TimeoutSeconds > artifactMaxWait {
			return fmt.Errorf("%s timeout_seconds is limited to %d for waited steps", where, artifactMaxWait)
		}
		switch s.Kind {
		case "command", "service":
			if s.Kind == "service" && !allowService {
				return fmt.Errorf("%s: service steps belong in procedure", where)
			}
			if !shells[s.Shell] {
				return fmt.Errorf("%s shell %q is not declared", where, s.Shell)
			}
			if len(s.Argv) == 0 || s.Argv[0] == "" {
				return fmt.Errorf("%s needs a non-empty argv", where)
			}
			for j, arg := range s.Argv {
				if err := scope.checkString(fmt.Sprintf("%s/argv/%d", where, j), arg); err != nil {
					return err
				}
			}
			for j, cond := range s.ArgvIf {
				kind, ok := scope.inputs[cond.Input]
				if !ok || !inputTypeMatches(kind, cond.Equals) || len(cond.Argv) == 0 {
					return fmt.Errorf("%s/argv_if/%d needs a declared input, a value of its type and argv", where, j)
				}
				for k, arg := range cond.Argv {
					if err := scope.checkString(fmt.Sprintf("%s/argv_if/%d/argv/%d", where, j, k), arg); err != nil {
						return err
					}
				}
			}
			if s.Step != "" {
				return fmt.Errorf("%s: step is only valid on await", where)
			}
			if s.Kind == "service" && s.ExpectExit != nil {
				return fmt.Errorf("%s: expect_exit is not valid on service steps", where)
			}
		case "checkpoint":
			if !allowService {
				return fmt.Errorf("%s: checkpoint steps belong in procedure", where)
			}
			if strings.TrimSpace(s.Instructions) == "" {
				return fmt.Errorf("%s: a checkpoint needs instructions telling the human what to do", where)
			}
			if s.Shell != "" || len(s.Argv) > 0 || len(s.ArgvIf) > 0 || s.Step != "" || s.ExpectExit != nil {
				return fmt.Errorf("%s: a checkpoint takes only intent and instructions", where)
			}
		case "await":
			target, ok := seen[s.Step]
			if !ok || target.Kind != "service" {
				return fmt.Errorf("%s await.step must name an earlier service step", where)
			}
			if s.Shell != "" || len(s.Argv) > 0 || len(s.ArgvIf) > 0 {
				return fmt.Errorf("%s: await takes only step, expect_exit and timeout_seconds", where)
			}
		default:
			return fmt.Errorf("%s kind must be command, service, await or checkpoint", where)
		}
		seen[s.ID] = s
	}
	return nil
}

func validateAsserts(where string, asserts []artifactAssert, scope artifactScope) error {
	for i, as := range asserts {
		w := fmt.Sprintf("%s/%d", where, i)
		if as.Path == "" {
			return fmt.Errorf("%s needs a path", w)
		}
		modes := 0
		if as.Equals != nil {
			modes++
		}
		if as.Contains != "" {
			modes++
		}
		if as.Exists != nil {
			modes++
		}
		if modes != 1 {
			return fmt.Errorf("%s needs exactly one of equals, contains, exists", w)
		}
		if s, ok := as.Equals.(string); ok {
			if err := scope.checkString(w+"/equals", s); err != nil {
				return err
			}
		}
		if err := scope.checkString(w+"/contains", as.Contains); err != nil {
			return err
		}
	}
	return nil
}

func validateCheck(where string, c *artifactCheck, steps map[string]*artifactStep, scope artifactScope, files map[string]bool) error {
	needStep := func(kinds ...string) (*artifactStep, error) {
		s, ok := steps[c.Step]
		if !ok {
			return nil, fmt.Errorf("%s step %q is not declared", where, c.Step)
		}
		for _, k := range kinds {
			if s.Kind == k {
				return s, nil
			}
		}
		return nil, fmt.Errorf("%s step %q must be a %s step", where, c.Step, strings.Join(kinds, " or "))
	}
	switch c.Type {
	case "exit_status":
		if _, err := needStep("command", "await"); err != nil {
			return err
		}
		if c.Equals == nil {
			return fmt.Errorf("%s needs equals", where)
		}
	case "output":
		if _, err := needStep("command"); err != nil {
			return err
		}
		modes := 0
		if c.Contains != "" {
			modes++
		}
		if c.Regex != "" {
			modes++
			if _, err := regexp.Compile(c.Regex); err != nil {
				return fmt.Errorf("%s regex: %w", where, err)
			}
		}
		if len(c.JSON) > 0 {
			modes++
			if err := validateAsserts(where+"/json", c.JSON, scope); err != nil {
				return err
			}
		}
		if modes != 1 {
			return fmt.Errorf("%s needs exactly one of contains, regex, json", where)
		}
		if err := scope.checkString(where+"/contains", c.Contains); err != nil {
			return err
		}
	case "network":
		if !scope.network[c.Source] {
			return fmt.Errorf("%s source %q is not a declared network source", where, c.Source)
		}
		if c.Method == "" || c.Method != strings.ToUpper(c.Method) || c.Path == "" || !strings.HasPrefix(c.Path, "/") {
			return fmt.Errorf("%s needs an uppercase method and a path beginning with /", where)
		}
		if c.Status == nil && len(c.Request) == 0 && len(c.Response) == 0 {
			return fmt.Errorf("%s needs a status or request_json/response_json asserts", where)
		}
		if c.Count != nil && *c.Count < 0 {
			return fmt.Errorf("%s count must not be negative", where)
		}
		if err := validateAsserts(where+"/request_json", c.Request, scope); err != nil {
			return err
		}
		if err := validateAsserts(where+"/response_json", c.Response, scope); err != nil {
			return err
		}
	case "logs_same":
		if !files[c.Artifact] {
			return fmt.Errorf("%s artifact %q must be a declared file", where, c.Artifact)
		}
	case "all":
		if len(c.Checks) == 0 {
			return fmt.Errorf("%s needs checks", where)
		}
		for i := range c.Checks {
			if err := validateCheck(fmt.Sprintf("%s/checks/%d", where, i), &c.Checks[i], steps, scope, files); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("%s type %q is not one of exit_status, output, network, logs_same, all", where, c.Type)
	}
	return nil
}

func resolveEnvironmentPath(manifest, reference string) (string, error) {
	parts := strings.Split(reference, "/")
	if len(reference) > 4096 || strings.ContainsAny(reference, "\\:") || strings.HasPrefix(reference, "/") || !strings.HasSuffix(reference, ".json") {
		return "", errors.New("environment/path must be a normalized relative POSIX path to a .json manifest")
	}
	target := filepath.Dir(manifest)
	for _, part := range parts {
		if part == "" || part == "." {
			return "", errors.New("environment/path must be a normalized relative POSIX path to a .json manifest")
		}
		if part == ".." {
			target = filepath.Dir(target)
			continue
		}
		target = filepath.Join(target, part)
		info, err := os.Lstat(target)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("environment/path contains a symlink")
		}
	}
	if same, _ := sameFile(target, manifest); same {
		return "", errors.New("environment/path must not reference the manifest itself")
	}
	return target, nil
}

func validateEnvironmentReference(manifest string, a *artifactV0) error {
	target, err := resolveEnvironmentRef(manifest, a.Environment.Path, a.Environment.ID)
	if err != nil {
		return err
	}
	format, _, env, err := loadArtifact(target)
	if err != nil {
		return fmt.Errorf("environment manifest: %w", err)
	}
	if env == nil {
		return errors.New("environment must reference a v0 environment manifest")
	}
	if _, err := validateArtifactV0(target, env, format); err != nil {
		return fmt.Errorf("environment manifest: %w", err)
	}
	if env.Kind != "environment" {
		return errors.New("environment must reference an artifact with kind environment")
	}
	declared := map[string]string{}
	for _, in := range env.Inputs {
		declared[in.ID] = in.Type
	}
	own := map[string]string{}
	for _, in := range a.Inputs {
		own[in.ID] = in.Type
	}
	for name, value := range a.Environment.Inputs {
		kind, ok := declared[name]
		if !ok {
			return fmt.Errorf("environment/inputs/%s is not an environment input", name)
		}
		if ref, isRef := value.(map[string]any); isRef {
			from, _ := ref["from_input"].(string)
			if len(ref) != 1 || own[from] != kind {
				return fmt.Errorf("environment/inputs/%s must reference a scenario input of type %s", name, kind)
			}
		} else if !inputTypeMatches(kind, value) {
			return fmt.Errorf("environment/inputs/%s does not match declared type %s", name, kind)
		}
	}
	return nil
}
