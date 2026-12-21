package follow

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
)

// The plan is a read-only preview of a run: it validates the manifest, binds
// inputs exactly as run does, and lists what the runner would start, execute,
// judge and clean up. It creates no session, snapshot or attempt directory.

type planStep struct {
	ID       string   `json:"id"`
	Phase    string   `json:"phase"`
	Kind     string   `json:"kind"`
	Shell    string   `json:"shell,omitempty"`
	Intent   string   `json:"intent,omitempty"`
	Command  string   `json:"command,omitempty"`
	Argv     []string `json:"argv,omitempty"`
	Waits    string   `json:"waits_for,omitempty"`
	Expect   *int     `json:"expect_exit,omitempty"`
	Timeout  int      `json:"timeout_seconds,omitempty"`
	Pauses   bool     `json:"pauses_for_human,omitempty"`
	Describe string   `json:"instructions,omitempty"`
}

type planExpectation struct {
	ID         string `json:"id"`
	Asserts    string `json:"asserts"`
	Check      string `json:"check,omitempty"`
	NeedsAgent bool   `json:"needs_agent,omitempty"`
}

type planInputBinding struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Value  any    `json:"value"`
	Source string `json:"source"`
}

type planUnit struct {
	Scope        string            `json:"scope"`
	ID           string            `json:"id"`
	Title        string            `json:"title"`
	Shells       []string          `json:"shells,omitempty"`
	Network      []string          `json:"network_sources,omitempty"`
	Procedure    []planStep        `json:"procedure"`
	Expectations []planExpectation `json:"expectations"`
	Provides     []string          `json:"provides,omitempty"`
	Cleanup      []planStep        `json:"cleanup"`
	Limits       []string          `json:"limits,omitempty"`
}

type artifactPlan struct {
	Manifest      string             `json:"manifest"`
	Format        string             `json:"format"`
	Kind          string             `json:"kind"`
	ID            string             `json:"id"`
	Title         string             `json:"title"`
	Purpose       string             `json:"purpose"`
	Files         int                `json:"declared_files"`
	Inputs        []planInputBinding `json:"inputs"`
	Prerequisites []string           `json:"prerequisites"`
	Network       string             `json:"network_capture"`
	Units         []planUnit         `json:"units"`
	MaxSeconds    int                `json:"max_seconds"`
	Start         bool               `json:"start"`
	Outlook       []string           `json:"outlook"`
	Warnings      []string           `json:"warnings,omitempty"`
}

func artifactPlanCommand(args []string, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("artifact plan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print the plan as JSON")
	start := fs.Bool("start", false, "preview a start (foundation) run that hands the session over")
	ws := fs.String("workspace", "", "workspace key or name to look an artifact id up in")
	var inputs multiFlag
	fs.Var(&inputs, "input", "bind a declared input as NAME=VALUE (repeatable)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: follow artifact plan [--json] [--start] [--workspace W] [--input NAME=VALUE]... MANIFEST|ID")
	}
	manifest, err := resolveArtifactArg(fs.Arg(0), *ws)
	if err != nil {
		return err
	}
	validation, err := validateArtifactFile(manifest)
	if err != nil {
		fmt.Fprintf(stderr, "Invalid artifact: %v\n", err)
		return commandExit(exitBlocked)
	}
	if !validation.Runnable {
		fmt.Fprintf(stderr, "%s is %s and agent-run; the runner has nothing to plan. Use follow-artifact-run, or convert it to %s.\n", manifest, validation.Format, artifactFormatV1)
		return commandExit(exitBlocked)
	}
	_, art, _, err := loadArtifact(manifest)
	if err != nil {
		return err
	}
	bound, err := bindInputs(art, inputs)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return commandExit(exitBlocked)
	}
	plan, err := buildArtifactPlan(manifest, art, bound, inputs, *start)
	if err != nil {
		fmt.Fprintf(stderr, "Cannot plan: %v\n", err)
		return commandExit(exitBlocked)
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(plan)
	}
	printArtifactPlan(out, plan)
	return nil
}

func buildArtifactPlan(manifest string, art *artifactV1, bound map[string]any, overrides []string, start bool) (*artifactPlan, error) {
	overridden := map[string]bool{}
	for _, o := range overrides {
		name, _, _ := strings.Cut(o, "=")
		overridden[name] = true
	}
	plan := &artifactPlan{Manifest: manifest, Format: art.Format, Kind: art.Kind, ID: art.ID, Title: art.Title,
		Purpose: art.Purpose, Start: start, Files: len(art.Files), Prerequisites: art.Prerequisites, Network: "none"}
	if plan.Kind == "" {
		plan.Kind = "scenario"
	}
	if art.Session != nil && art.Session.AutoNetwork {
		plan.Network = "automatic (transparent egress capture for every shell)"
	}
	for _, in := range art.Inputs {
		src := "default"
		if overridden[in.ID] {
			src = "override"
		}
		plan.Inputs = append(plan.Inputs, planInputBinding{ID: in.ID, Type: in.Type, Value: bound[in.ID], Source: src})
	}
	if art.Environment != nil {
		env, _, err := loadEnvironmentV1(manifest, art)
		if err != nil {
			return nil, err
		}
		envInputs := bindEnvironmentInputs(env, art, bound)
		plan.Units = append(plan.Units, planUnitFor("environment", env, envInputs))
	}
	plan.Units = append(plan.Units, planUnitFor("artifact", art, bound))

	for _, u := range plan.Units {
		for _, s := range u.Procedure {
			plan.MaxSeconds += s.Timeout
			if s.Pauses {
				plan.Outlook = append(plan.Outlook, fmt.Sprintf("pauses at checkpoint %q and exits 4 until a human runs follow artifact resume", s.ID))
			}
		}
		for _, s := range u.Cleanup {
			plan.MaxSeconds += s.Timeout
		}
		var agent []string
		for _, e := range u.Expectations {
			if e.NeedsAgent {
				agent = append(agent, e.ID)
			}
		}
		if len(agent) > 0 {
			plan.Outlook = append(plan.Outlook, fmt.Sprintf("%d expectation(s) have no check and report unknown for an agent: %s", len(agent), strings.Join(agent, ", ")))
			const w = "the verdict cannot be better than unknown (exit 3) while an expectation needs an agent"
			if len(plan.Warnings) == 0 {
				plan.Warnings = append(plan.Warnings, w)
			}
		}
	}
	if start || plan.Kind == "environment" {
		plan.Outlook = append(plan.Outlook, "if every setup and procedure step passes, the live recording session is handed over and the cleanup steps are deferred to follow artifact teardown; a failed step cleans up and stops instead")
		if plan.Kind != "environment" {
			plan.Outlook = append(plan.Outlook, "the scenario is handed over whatever its checks say; the live verdict is reported")
		}
		plan.MaxSeconds = 0
		for _, u := range plan.Units {
			for _, s := range u.Procedure {
				plan.MaxSeconds += s.Timeout
			}
		}
	} else if len(plan.Outlook) == 0 {
		plan.Outlook = append(plan.Outlook, "every expectation is decided by a check; the run ends with exit 0 (passed) or 1 (failed) unless evidence is missing")
	}
	return plan, nil
}

func planUnitFor(scope string, a *artifactV1, inputs map[string]any) planUnit {
	vars := map[string]any{}
	for k, v := range inputs {
		vars["input."+k] = v
	}
	u := planUnit{Scope: scope, ID: a.ID, Title: a.Title, Limits: a.Limits}
	for _, sh := range a.Shells {
		desc := sh.Name
		if sh.Cwd != "" {
			desc += " (cwd " + planExpand(sh.Cwd, vars) + ")"
		}
		u.Shells = append(u.Shells, desc)
	}
	for _, n := range a.Network {
		u.Network = append(u.Network, fmt.Sprintf("%s (%s capture)", n.ID, n.Capture))
	}
	for _, s := range a.Procedure {
		u.Procedure = append(u.Procedure, planStepFor("procedure", s, inputs, vars))
	}
	for _, s := range a.Cleanup.Steps {
		u.Cleanup = append(u.Cleanup, planStepFor("cleanup", s, inputs, vars))
	}
	for _, e := range a.Expectations {
		pe := planExpectation{ID: e.ID, Asserts: e.Asserts}
		if e.Check == nil {
			pe.NeedsAgent = true
		} else {
			pe.Check = planExpand(describeCheck(e.Check), vars)
		}
		u.Expectations = append(u.Expectations, pe)
	}
	for _, p := range a.Provides {
		desc := fmt.Sprintf("%s on shell %s, ready when %s passes", p.ID, p.Shell, p.Ready)
		if p.Endpoint != "" {
			desc += " (" + planExpand(p.Endpoint, vars) + ")"
		}
		u.Provides = append(u.Provides, desc)
	}
	return u
}

func planStepFor(phase string, s artifactStep, inputs map[string]any, vars map[string]any) planStep {
	ps := planStep{ID: s.ID, Phase: phase, Kind: s.Kind, Shell: s.Shell, Intent: s.Intent, Expect: s.ExpectExit, Timeout: s.TimeoutSeconds}
	switch s.Kind {
	case "command", "service":
		for _, a := range s.Argv {
			ps.Argv = append(ps.Argv, planExpand(a, vars))
		}
		for _, cond := range s.ArgvIf {
			if valuesEqual(inputs[cond.Input], cond.Equals) {
				for _, a := range cond.Argv {
					ps.Argv = append(ps.Argv, planExpand(a, vars))
				}
			}
		}
		ps.Command = planJoin(ps.Argv)
	case "await":
		ps.Waits = s.Step
	case "checkpoint":
		ps.Pauses = true
		ps.Describe = s.Instructions
		ps.Timeout = 0
	}
	return ps
}

var planSafeWord = func(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case strings.ContainsRune("_-./:=@%+,{}", r):
		default:
			return false
		}
	}
	return true
}

func planJoin(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		if planSafeWord(a) {
			parts[i] = a
		} else {
			parts[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
	}
	return strings.Join(parts, " ")
}

// planExpand fills only input placeholders; run-time ones such as
// {{attempt.dir}} are kept so the plan shows where the runner will fill them.
func planExpand(s string, vars map[string]any) string {
	return placeholderPattern.ReplaceAllStringFunc(s, func(m string) string {
		name := strings.TrimSpace(m[2 : len(m)-2])
		if v, ok := vars[name]; ok {
			return valueText(v)
		}
		return m
	})
}

func describeAsserts(list []artifactAssert) string {
	var parts []string
	for _, a := range list {
		switch {
		case a.Exists != nil:
			parts = append(parts, fmt.Sprintf("%s exists=%t", a.Path, *a.Exists))
		case a.Contains != "":
			parts = append(parts, fmt.Sprintf("%s contains %q", a.Path, a.Contains))
		default:
			parts = append(parts, fmt.Sprintf("%s == %v", a.Path, a.Equals))
		}
	}
	return strings.Join(parts, "; ")
}

func describeCheck(c *artifactCheck) string {
	switch c.Type {
	case "exit_status":
		return fmt.Sprintf("step %s exits %d", c.Step, *c.Equals)
	case "output":
		switch {
		case c.Contains != "":
			return fmt.Sprintf("output of %s contains %q", c.Step, c.Contains)
		case c.Regex != "":
			return fmt.Sprintf("output of %s matches /%s/", c.Step, c.Regex)
		default:
			return fmt.Sprintf("JSON output of %s: %s", c.Step, describeAsserts(c.JSON))
		}
	case "network":
		text := fmt.Sprintf("%s %s on source %s", c.Method, c.Path, c.Source)
		if c.Status != nil {
			text += fmt.Sprintf(" returns %d", *c.Status)
		}
		if c.Count != nil {
			text += fmt.Sprintf(", exactly %d time(s)", *c.Count)
		}
		if len(c.Request) > 0 {
			text += "; request " + describeAsserts(c.Request)
		}
		if len(c.Response) > 0 {
			text += "; response " + describeAsserts(c.Response)
		}
		return text
	case "logs_same":
		return fmt.Sprintf("logs match accepted baseline %s", c.Artifact)
	case "all":
		parts := make([]string, len(c.Checks))
		for i := range c.Checks {
			parts[i] = describeCheck(&c.Checks[i])
		}
		return "all of: " + strings.Join(parts, " AND ")
	}
	return c.Type
}

func printArtifactPlan(out io.Writer, p *artifactPlan) {
	mode := "run"
	if p.Start {
		mode = "start"
	}
	fmt.Fprintf(out, "Plan for %s (%s, %s) as %s\n", p.Title, p.ID, p.Kind, mode)
	fmt.Fprintf(out, "  %s\n", p.Purpose)
	fmt.Fprintln(out, "  Nothing was started; this is what `follow artifact "+mode+"` would do.")
	if len(p.Inputs) > 0 {
		fmt.Fprintln(out, "\nInputs")
		for _, in := range p.Inputs {
			fmt.Fprintf(out, "  %s = %v  (%s, %s)\n", in.ID, in.Value, in.Type, in.Source)
		}
	}
	if len(p.Prerequisites) > 0 {
		fmt.Fprintln(out, "\nAssumes (not checked by the runner)")
		for _, s := range p.Prerequisites {
			fmt.Fprintf(out, "  - %s\n", s)
		}
	}
	fmt.Fprintf(out, "\nSetup\n  new Follow session, network capture: %s\n  private snapshot of %d declared file(s); shells run there unless a cwd says otherwise\n", p.Network, p.Files)
	for _, u := range p.Units {
		title := "This artifact"
		if u.Scope == "environment" {
			title = "Environment " + u.ID + " (runs first)"
		}
		fmt.Fprintf(out, "\n%s: %s\n", title, u.Title)
		if len(u.Shells) > 0 {
			fmt.Fprintf(out, "  shells: %s\n", strings.Join(u.Shells, ", "))
		}
		if len(u.Network) > 0 {
			fmt.Fprintf(out, "  network sources: %s\n", strings.Join(u.Network, ", "))
		}
		fmt.Fprintln(out, "  Procedure")
		for i, s := range u.Procedure {
			printPlanStep(out, i+1, s)
		}
		if len(u.Provides) > 0 {
			fmt.Fprintln(out, "  Hands over")
			for _, s := range u.Provides {
				fmt.Fprintf(out, "    - %s\n", s)
			}
		}
		if len(u.Expectations) > 0 {
			fmt.Fprintln(out, "  Expectations")
			for _, e := range u.Expectations {
				if e.NeedsAgent {
					fmt.Fprintf(out, "    ? %s: %s\n        no check; reported unknown for an agent\n", e.ID, e.Asserts)
				} else {
					fmt.Fprintf(out, "    ✓ %s: %s\n        decided by: %s\n", e.ID, e.Asserts, e.Check)
				}
			}
		}
		if len(u.Cleanup) > 0 {
			if p.Start || p.Kind == "environment" {
				fmt.Fprintln(out, "  Cleanup (deferred to teardown)")
			} else {
				fmt.Fprintln(out, "  Cleanup (always runs)")
			}
			for i, s := range u.Cleanup {
				printPlanStep(out, i+1, s)
			}
		}
	}
	excludes := "excludes waiting at checkpoints"
	if p.Start || p.Kind == "environment" {
		excludes = "excludes checkpoints and the deferred cleanup"
	}
	fmt.Fprintf(out, "\nTime ceiling: %ds if every step used its full timeout (%s)\n", p.MaxSeconds, excludes)
	fmt.Fprintln(out, "\nExpected outcome")
	for _, s := range p.Outlook {
		fmt.Fprintf(out, "  - %s\n", s)
	}
	for _, w := range p.Warnings {
		fmt.Fprintf(out, "  - note: %s\n", w)
	}
	for _, u := range p.Units {
		for _, l := range u.Limits {
			fmt.Fprintf(out, "  - limit: %s\n", l)
		}
	}
	fmt.Fprintln(out, "\nPlaceholders such as {{attempt.dir}} are filled by the runner at run time.")
}

func printPlanStep(out io.Writer, n int, s planStep) {
	switch s.Kind {
	case "checkpoint":
		fmt.Fprintf(out, "    %d. [%s] PAUSE for a human: %s\n", n, s.ID, s.Describe)
	case "await":
		fmt.Fprintf(out, "    %d. [%s] wait for %s to finish (timeout %ds)\n", n, s.ID, s.Waits, s.Timeout)
	default:
		label := "run"
		if s.Kind == "service" {
			label = "start service"
		}
		exit := ""
		if s.Expect != nil {
			exit = fmt.Sprintf(", expect exit %d", *s.Expect)
		}
		fmt.Fprintf(out, "    %d. [%s] %s in shell %s (timeout %ds%s)\n", n, s.ID, label, s.Shell, s.Timeout, exit)
		fmt.Fprintf(out, "         $ %s\n", s.Command)
	}
	if s.Intent != "" {
		fmt.Fprintf(out, "         why: %s\n", s.Intent)
	}
}
