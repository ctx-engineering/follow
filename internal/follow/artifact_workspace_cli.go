package follow

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
)

func artifactWorkspaceCommand(args []string, out, stderr io.Writer) error {
	sub := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	switch sub {
	case "", "show":
		return workspaceShowCommand(args, out, stderr)
	case "init":
		return workspaceInitCommand(args, out, stderr)
	case "list":
		return workspaceListCommand(args, out, stderr)
	case "import":
		return workspaceImportCommand(args, out, stderr)
	}
	return fmt.Errorf("unknown workspace command %q; use show, init, list or import", sub)
}

func workspaceShowCommand(args []string, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("artifact workspace", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print JSON")
	ws := fs.String("workspace", "", "workspace key or name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: follow artifact workspace [--json] [--workspace W]")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	w, err := currentWorkspace(cwd, *ws)
	if err != nil {
		if *asJSON && errors.Is(err, errNoWorkspace) {
			_ = printJSON(out, map[string]any{"workspace": nil, "cwd": cwd, "error": err.Error()})
		}
		return err
	}
	if *asJSON {
		return printJSON(out, w)
	}
	fmt.Fprintf(out, "workspace %s (%s)\n  store   %s\n  serves  %s\n", w.Key, w.Name, w.Store, w.SourcePath)
	switch w.Origin {
	case "pointer":
		fmt.Fprintf(out, "  chosen  by %s\n", w.Pointer)
	case "flag":
		fmt.Fprintln(out, "  chosen  by --workspace")
	case "env":
		fmt.Fprintln(out, "  chosen  by FOLLOW_WORKSPACE")
	}
	return nil
}

func workspaceInitCommand(args []string, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("artifact workspace init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print JSON")
	name := fs.String("name", "", "workspace name (default: the folder's name)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return errors.New("usage: follow artifact workspace init [--json] [--name NAME] [DIR]")
	}
	dir := "."
	if fs.NArg() == 1 {
		dir = fs.Arg(0)
	}
	w, created, err := initWorkspace(dir, *name)
	if err != nil {
		return err
	}
	if *asJSON {
		return printJSON(out, map[string]any{"created": created, "workspace": w})
	}
	if !created {
		fmt.Fprintf(out, "%s already serves workspace %s (store %s); left unchanged.\n", w.SourcePath, w.Key, w.Store)
		return nil
	}
	fmt.Fprintf(out, "Created workspace %s for %s.\n  store    %s\n  pointer  %s\nEvery folder below %s now uses it. Add artifacts with the follow-artifact-create skill, or bring an existing folder in with follow artifact workspace import DIR.\n", w.Key, w.SourcePath, w.Store, w.Pointer, w.SourcePath)
	return nil
}

func workspaceListCommand(args []string, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("artifact workspace list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	all, err := listWorkspaces()
	if err != nil {
		return err
	}
	if *asJSON {
		if all == nil {
			all = []workspace{}
		}
		return printJSON(out, all)
	}
	if len(all) == 0 {
		root, _ := workspacesRoot()
		fmt.Fprintf(out, "No workspaces in %s. Run follow artifact workspace init [DIR].\n", root)
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "KEY\tNAME\tSERVES\tARTIFACTS")
	for _, w := range all {
		entries, _ := indexWorkspace(w)
		src := w.SourcePath
		if w.SourceMissing {
			src += " (missing)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\n", w.Key, w.Name, src, len(entries))
	}
	return tw.Flush()
}

func workspaceImportCommand(args []string, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("artifact workspace import", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print JSON")
	dry := fs.Bool("dry-run", false, "show what would be imported")
	ws := fs.String("workspace", "", "target workspace key or name (default: the current one)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: follow artifact workspace import [--json] [--dry-run] [--workspace W] DIR")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	w, err := currentWorkspace(cwd, *ws)
	if err != nil {
		return err
	}
	items, err := importWorkspace(w, fs.Arg(0), *dry)
	if *asJSON {
		_ = printJSON(out, map[string]any{"workspace": w.Key, "dry_run": *dry, "items": items})
		return err
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ACTION\tID\tFROM\tTO\tNOTE")
	for _, it := range items {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", it.Action, it.ID, it.From, it.To, it.Note)
	}
	_ = tw.Flush()
	if err != nil {
		return err
	}
	if *dry {
		fmt.Fprintf(out, "Dry run: nothing written to %s.\n", w.Store)
	} else {
		fmt.Fprintf(out, "Imported into %s. %s was not changed.\n", w.Key, fs.Arg(0))
	}
	return nil
}

func artifactListCommand(args []string, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("artifact list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print JSON (adds title and path)")
	ws := fs.String("workspace", "", "workspace key or name (default: the current one)")
	all := fs.Bool("all", false, "list every workspace")
	kind := fs.String("kind", "", "only scenario or environment")
	drafts := fs.Bool("drafts", false, "only drafts")
	validate := fs.Bool("validate", false, "validate each manifest (slower)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || (*all && *ws != "") {
		return errors.New("usage: follow artifact list [--json] [--all | --workspace W] [--kind scenario|environment] [--drafts] [--validate]")
	}
	if *kind != "" && *kind != "scenario" && *kind != "environment" {
		return errors.New("--kind is scenario or environment")
	}
	var spaces []workspace
	if *all {
		var err error
		if spaces, err = listWorkspaces(); err != nil {
			return err
		}
	} else {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		w, err := currentWorkspace(cwd, *ws)
		if err != nil {
			return err
		}
		spaces = []workspace{w}
	}
	runs := latestRuns()
	entries := []artifactEntry{}
	for _, w := range spaces {
		list, err := indexWorkspace(w)
		if err != nil {
			return err
		}
		for _, e := range list {
			if (*kind != "" && e.Kind != *kind) || (*drafts && e.State != "draft") {
				continue
			}
			if *validate && e.Error == "" {
				if _, err := validateArtifactFile(e.Path); err != nil {
					e.State, e.Error = "invalid", err.Error()
				}
			}
			e.LastRun = lastRunFor(runs, e)
			entries = append(entries, e)
		}
	}
	if *asJSON {
		return printJSON(out, entries)
	}
	if len(entries) == 0 {
		fmt.Fprintf(out, "No artifacts in %s.\n", spaceKeys(spaces))
		return nil
	}
	tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	head := "ID\tKIND\tFMT\tSTATE\tENVIRONMENT\tLAST RUN"
	if *all {
		head = "WORKSPACE\t" + head
	}
	fmt.Fprintln(tw, head)
	for _, e := range entries {
		env, last := dash(e.Environment), "-"
		if e.LastRun != nil {
			v := e.LastRun.Verdict
			if v == "" {
				v = e.LastRun.Execution
			}
			last = v + " " + e.LastRun.StartedAt.Local().Format("2006-01-02 15:04")
		}
		state := e.State
		if e.Error != "" {
			state += " (" + e.Error + ")"
		}
		row := fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s", dash(e.ID), e.Kind, e.Format, state, env, last)
		if *all {
			row = e.Workspace + "\t" + row
		}
		fmt.Fprintln(tw, row)
	}
	return tw.Flush()
}

func artifactCopyCommand(args []string, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("artifact copy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print JSON")
	to := fs.String("to", "", "target workspace key or name")
	ws := fs.String("workspace", "", "source workspace key or name (default: the current one)")
	if err := fs.Parse(reorderFlags(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 || *to == "" {
		return errors.New("usage: follow artifact copy [--json] [--workspace W] ID --to WORKSPACE")
	}
	id := fs.Arg(0)
	var from workspace
	var err error
	if i := strings.Index(id, ":"); i > 0 && *ws == "" {
		if w, ferr := findWorkspace(id[:i]); ferr == nil {
			from, id = w, id[i+1:]
		}
	}
	if from.Key == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		if from, err = currentWorkspace(cwd, *ws); err != nil {
			return err
		}
	}
	target, err := findWorkspace(*to)
	if err != nil {
		return err
	}
	items, err := copyArtifact(from, target, id)
	if *asJSON {
		_ = printJSON(out, map[string]any{"from": from.Key, "to": target.Key, "items": items})
		return err
	}
	for _, it := range items {
		fmt.Fprintf(out, "%s %s %s %s\n", it.Action, it.ID, filepath.Join(target.Store, it.To), it.Note)
	}
	return err
}

// reorderFlags lets flags follow the positional argument (ID --to W).
func reorderFlags(args []string) []string {
	var flags, rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			flags = append(flags, a)
			if !strings.Contains(a, "=") && a != "--json" && a != "-json" && i+1 < len(args) {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		rest = append(rest, a)
	}
	return append(flags, rest...)
}

func spaceKeys(spaces []workspace) string {
	keys := make([]string, len(spaces))
	for i, w := range spaces {
		keys[i] = w.Key
	}
	if len(keys) == 0 {
		return "any workspace"
	}
	return strings.Join(keys, ", ")
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
