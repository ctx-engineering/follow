package follow

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Artifact workspaces live in a Follow-managed store, one folder per
// workspace, and are bound to the folder they serve (one repository or a parent
// of several) by a small pointer file. Users never place artifact files by
// hand: Follow and the skills choose the folder, the manifest id is the
// identity.

const (
	workspacePointerName = ".follow-workspace.json"
	workspaceMetaName    = "workspace.json"
	workspaceSchema      = 1
	manifestName         = "artifact.json"
	draftManifestName    = "artifact.draft.json"
)

// Kind folders inside a workspace. Discovery does not depend on them; they
// are where Follow writes.
var workspaceKindDirs = []string{"scenarios", "envs", "examples"}

type workspacePointer struct {
	SchemaVersion int    `json:"schemaVersion"`
	WorkspaceKey  string `json:"workspaceKey"`
	Store         string `json:"store"`
}

type workspaceMeta struct {
	SchemaVersion int       `json:"schemaVersion"`
	Key           string    `json:"key"`
	Name          string    `json:"name"`
	SourcePath    string    `json:"sourcePath"`
	CreatedAt     time.Time `json:"createdAt"`
}

type workspace struct {
	Key        string `json:"key"`
	Name       string `json:"name"`
	Store      string `json:"store"`
	SourcePath string `json:"source_path"`
	Pointer    string `json:"pointer,omitempty"`
	// Origin says how the workspace was chosen: flag, env, pointer or store.
	Origin string `json:"origin,omitempty"`
	// SourceMissing reports a bound folder that no longer exists.
	SourceMissing bool `json:"source_missing,omitempty"`
}

var errNoWorkspace = errors.New("no artifact workspace covers this folder; run follow artifact workspace init [DIR] in the folder (one repository or a parent of several) the artifacts belong to")

func followHome() (string, error) {
	if v := os.Getenv("FOLLOW_HOME"); v != "" {
		return filepath.Abs(v)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".follow"), nil
}

func workspacesRoot() (string, error) {
	home, err := followHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "workspaces"), nil
}

var workspaceNameChars = regexp.MustCompile(`[^a-z0-9]+`)

func workspaceName(s string) string {
	s = strings.Trim(workspaceNameChars.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > 40 {
		s = strings.Trim(s[:40], "-")
	}
	if s == "" {
		s = "workspace"
	}
	return s
}

func workspaceKey(name, source string) string {
	sum := sha256.Sum256([]byte(source))
	return name + "-" + hex.EncodeToString(sum[:])[:8]
}

func loadWorkspace(store string) (workspace, error) {
	var m workspaceMeta
	data, err := os.ReadFile(filepath.Join(store, workspaceMetaName))
	if err != nil {
		return workspace{}, err
	}
	if err := json.Unmarshal(data, &m); err != nil || m.Key == "" || m.SchemaVersion != workspaceSchema {
		return workspace{}, fmt.Errorf("%s: not a workspace (bad %s)", store, workspaceMetaName)
	}
	w := workspace{Key: m.Key, Name: m.Name, Store: store, SourcePath: m.SourcePath}
	if _, err := os.Stat(m.SourcePath); err != nil {
		w.SourceMissing = true
	}
	return w, nil
}

func listWorkspaces() ([]workspace, error) {
	root, err := workspacesRoot()
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []workspace
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if w, err := loadWorkspace(filepath.Join(root, e.Name())); err == nil {
			w.Origin = "store"
			out = append(out, w)
		}
	}
	return out, nil
}

// findWorkspace selects a workspace in the store by exact key, else by a
// unique name.
func findWorkspace(keyOrName string) (workspace, error) {
	all, err := listWorkspaces()
	if err != nil {
		return workspace{}, err
	}
	var named []workspace
	for _, w := range all {
		if w.Key == keyOrName {
			return w, nil
		}
		if w.Name == keyOrName {
			named = append(named, w)
		}
	}
	switch len(named) {
	case 1:
		return named[0], nil
	case 0:
		return workspace{}, fmt.Errorf("no artifact workspace %q; see follow artifact workspace list", keyOrName)
	}
	keys := make([]string, len(named))
	for i, w := range named {
		keys[i] = w.Key
	}
	return workspace{}, fmt.Errorf("workspace name %q is ambiguous; use one of the keys %s", keyOrName, strings.Join(keys, ", "))
}

// findPointer walks up from dir to the filesystem root. Unlike .follow.json it
// does not stop at a repository, so every repository under a bound parent
// folder shares its workspace. The nearest pointer wins.
func findPointer(dir string) (string, bool) {
	for d := dir; ; d = filepath.Dir(d) {
		p := filepath.Join(d, workspacePointerName)
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
			return p, true
		}
		if filepath.Dir(d) == d {
			return "", false
		}
	}
}

func workspaceFromPointer(path string) (workspace, error) {
	var p workspacePointer
	data, err := os.ReadFile(path)
	if err != nil {
		return workspace{}, err
	}
	if err := json.Unmarshal(data, &p); err != nil || p.SchemaVersion != workspaceSchema || p.WorkspaceKey == "" || p.Store == "" {
		return workspace{}, fmt.Errorf("%s is not a valid workspace pointer", path)
	}
	w, err := loadWorkspace(p.Store)
	if err != nil {
		return workspace{}, fmt.Errorf("%s points to %s, which is missing or not a workspace: %v", path, p.Store, err)
	}
	if w.Key != p.WorkspaceKey {
		return workspace{}, fmt.Errorf("%s names workspace %s but %s holds %s", path, p.WorkspaceKey, p.Store, w.Key)
	}
	w.Pointer, w.Origin = path, "pointer"
	return w, nil
}

// currentWorkspace resolves the workspace for cwd: --workspace, then
// FOLLOW_WORKSPACE, then the nearest pointer.
func currentWorkspace(cwd, flagValue string) (workspace, error) {
	if flagValue != "" {
		w, err := findWorkspace(flagValue)
		w.Origin = "flag"
		return w, err
	}
	if v := os.Getenv("FOLLOW_WORKSPACE"); v != "" {
		w, err := findWorkspace(v)
		w.Origin = "env"
		return w, err
	}
	if p, ok := findPointer(cwd); ok {
		return workspaceFromPointer(p)
	}
	return workspace{}, errNoWorkspace
}

// workspaceOfManifest finds the store folder that contains a manifest.
func workspaceOfManifest(manifest string) (workspace, bool) {
	for d := filepath.Dir(manifest); ; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, workspaceMetaName)); err == nil {
			if w, err := loadWorkspace(d); err == nil {
				return w, true
			}
		}
		if filepath.Dir(d) == d {
			return workspace{}, false
		}
	}
}

func initWorkspace(dir, name string) (workspace, bool, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return workspace{}, false, err
	}
	if abs, err = filepath.EvalSymlinks(abs); err != nil {
		return workspace{}, false, err
	}
	if info, err := os.Stat(abs); err != nil || !info.IsDir() {
		return workspace{}, false, fmt.Errorf("%s is not a folder", abs)
	}
	pointer := filepath.Join(abs, workspacePointerName)
	if _, err := os.Lstat(pointer); err == nil {
		w, err := workspaceFromPointer(pointer)
		if err != nil {
			return workspace{}, false, err
		}
		return w, false, nil
	}
	if name == "" {
		name = filepath.Base(abs)
	}
	name = workspaceName(name)
	root, err := workspacesRoot()
	if err != nil {
		return workspace{}, false, err
	}
	key := workspaceKey(name, abs)
	store := filepath.Join(root, key)
	if err := os.MkdirAll(store, 0o700); err != nil {
		return workspace{}, false, err
	}
	for _, k := range workspaceKindDirs {
		if err := os.MkdirAll(filepath.Join(store, k), 0o700); err != nil {
			return workspace{}, false, err
		}
	}
	// A store left behind by a removed pointer is reused, not replaced.
	if _, err := loadWorkspace(store); err != nil {
		meta := workspaceMeta{SchemaVersion: workspaceSchema, Key: key, Name: name, SourcePath: abs, CreatedAt: time.Now().UTC()}
		if err := atomicJSON(filepath.Join(store, workspaceMetaName), meta); err != nil {
			return workspace{}, false, err
		}
	}
	if err := atomicJSON(pointer, workspacePointer{SchemaVersion: workspaceSchema, WorkspaceKey: key, Store: store}); err != nil {
		return workspace{}, false, err
	}
	w, err := workspaceFromPointer(pointer)
	return w, true, err
}

// artifactEntry is one manifest found in a workspace.
type artifactEntry struct {
	ID          string          `json:"id"`
	Kind        string          `json:"kind"`
	Format      string          `json:"format"`
	State       string          `json:"state"`
	Title       string          `json:"title,omitempty"`
	Environment string          `json:"environment,omitempty"`
	Workspace   string          `json:"workspace"`
	Path        string          `json:"path"`
	Error       string          `json:"error,omitempty"`
	LastRun     *artifactRunRef `json:"last_run,omitempty"`
}

type artifactRunRef struct {
	AttemptID string    `json:"attempt_id"`
	Verdict   string    `json:"verdict,omitempty"`
	Execution string    `json:"execution,omitempty"`
	StartedAt time.Time `json:"started_at"`
	Dir       string    `json:"dir"`
}

type manifestHead struct {
	Format      string `json:"format"`
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Title       string `json:"title"`
	Environment *struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	} `json:"environment"`
}

func isManifestName(name string) bool { return name == manifestName || name == draftManifestName }

func formatShort(format string) string {
	switch format {
	case artifactFormatV1:
		return "v1"
	case artifactFormatV0:
		return "v0"
	}
	return format
}

// readManifestHead reads only the identifying fields of a manifest.
func readManifestHead(path string) (manifestHead, error) {
	var h manifestHead
	data, err := readManifestBytes(path)
	if err != nil {
		return h, err
	}
	if err := json.Unmarshal(data, &h); err != nil {
		return h, fmt.Errorf("manifest is not valid JSON: %w", err)
	}
	if h.Kind == "" {
		h.Kind = "scenario"
	}
	return h, nil
}

// walkManifests finds artifact manifests below root, skipping hidden folders
// and node_modules.
func walkManifests(root string, skip func(rel string) bool) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules") {
				return filepath.SkipDir
			}
			if skip != nil && p != root {
				rel, _ := filepath.Rel(root, p)
				if skip(filepath.ToSlash(rel)) {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if d.Type().IsRegular() && isManifestName(d.Name()) {
			out = append(out, p)
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

// indexWorkspace lists every manifest of a workspace. Ids must be unique
// across the workspace, drafts included; duplicates are marked invalid.
func indexWorkspace(w workspace) ([]artifactEntry, error) {
	paths, err := walkManifests(w.Store, nil)
	if err != nil {
		return nil, err
	}
	var out []artifactEntry
	byID := map[string][]int{}
	for _, p := range paths {
		e := artifactEntry{Workspace: w.Key, Path: p, State: "ready"}
		if filepath.Base(p) == draftManifestName {
			e.State = "draft"
		}
		h, err := readManifestHead(p)
		if err != nil {
			e.State, e.Error = "invalid", err.Error()
		}
		e.ID, e.Kind, e.Format, e.Title = h.ID, h.Kind, formatShort(h.Format), h.Title
		if h.Environment != nil {
			e.Environment = h.Environment.ID
			if e.Environment == "" && h.Environment.Path != "" {
				if t, err := resolveEnvironmentPath(p, h.Environment.Path); err == nil {
					if th, err := readManifestHead(t); err == nil {
						e.Environment = th.ID
					}
				}
			}
		}
		if e.ID == "" && e.Error == "" {
			e.State, e.Error = "invalid", "manifest has no id"
		}
		byID[e.ID] = append(byID[e.ID], len(out))
		out = append(out, e)
	}
	for id, idx := range byID {
		if id == "" || len(idx) < 2 {
			continue
		}
		for _, i := range idx {
			var others []string
			for _, j := range idx {
				if j != i {
					rel, _ := filepath.Rel(w.Store, out[j].Path)
					others = append(others, rel)
				}
			}
			out[i].State, out[i].Error = "invalid", "duplicate id, also in "+strings.Join(others, ", ")
		}
	}
	return out, nil
}

// findArtifact looks an id up in a workspace.
func findArtifact(w workspace, id string) (artifactEntry, error) {
	entries, err := indexWorkspace(w)
	if err != nil {
		return artifactEntry{}, err
	}
	for _, e := range entries {
		if e.ID != id {
			continue
		}
		if strings.HasPrefix(e.Error, "duplicate id") {
			return artifactEntry{}, fmt.Errorf("artifact %s in workspace %s: %s", id, w.Key, e.Error)
		}
		return e, nil
	}
	return artifactEntry{}, fmt.Errorf("no artifact %q in workspace %s; see follow artifact list", id, w.Key)
}

// resolveArtifactArg turns a MANIFEST argument into a manifest path. An
// existing path, or anything that looks like one, is a path; otherwise it is
// an artifact id (or WORKSPACE:ID) looked up in the current workspace.
func resolveArtifactArg(arg, workspaceFlag string) (string, error) {
	if strings.ContainsRune(arg, os.PathSeparator) || strings.HasSuffix(arg, ".json") {
		return filepath.Abs(arg)
	}
	if _, err := os.Lstat(arg); err == nil {
		return filepath.Abs(arg)
	}
	if i := strings.Index(arg, ":"); i > 0 && workspaceFlag == "" {
		if w, err := findWorkspace(arg[:i]); err == nil {
			e, err := findArtifact(w, arg[i+1:])
			return e.Path, err
		}
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	w, err := currentWorkspace(cwd, workspaceFlag)
	if err != nil {
		return "", fmt.Errorf("%q is not a file, and as an artifact id: %w", arg, err)
	}
	e, err := findArtifact(w, arg)
	return e.Path, err
}

// resolveEnvironmentRef finds the environment manifest a scenario references,
// by relative path or by id in the scenario's own workspace.
func resolveEnvironmentRef(manifest, path, id string) (string, error) {
	switch {
	case path != "" && id != "":
		return "", errors.New("environment needs exactly one of id and path")
	case path != "":
		return resolveEnvironmentPath(manifest, path)
	case id == "":
		return "", errors.New("environment needs exactly one of id and path")
	}
	w, ok := workspaceOfManifest(manifest)
	if !ok {
		return "", fmt.Errorf("environment/id %q needs the scenario to live in an artifact workspace; this manifest is outside any (see follow artifact workspace)", id)
	}
	e, err := findArtifact(w, id)
	if err != nil {
		return "", fmt.Errorf("environment/id: %w", err)
	}
	if e.Kind != "environment" {
		return "", fmt.Errorf("environment/id %q is a %s, not an environment", id, e.Kind)
	}
	if same, _ := sameFile(e.Path, manifest); same {
		return "", errors.New("environment/id must not reference the manifest itself")
	}
	return e.Path, nil
}

// latestRuns maps workspace key + artifact id to the newest attempt in the
// runs root. Runs from before workspaces were recorded match by id alone.
func latestRuns() map[string]*artifactRunRef {
	out := map[string]*artifactRunRef{}
	root, err := artifactRunsRoot()
	if err != nil {
		return out
	}
	dirs, err := os.ReadDir(root)
	if err != nil {
		return out
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		dir := filepath.Join(root, d.Name())
		data, err := os.ReadFile(filepath.Join(dir, "report.json"))
		if err != nil {
			continue
		}
		var r struct {
			AttemptID string `json:"attempt_id"`
			Artifact  struct {
				ID        string `json:"id"`
				Workspace string `json:"workspace"`
			} `json:"artifact"`
			Verdict   string    `json:"verdict"`
			Execution string    `json:"execution"`
			StartedAt time.Time `json:"started_at"`
		}
		if json.Unmarshal(data, &r) != nil || r.Artifact.ID == "" {
			continue
		}
		if r.StartedAt.IsZero() {
			// Agent-written (v0) reports carry no start time.
			if info, err := os.Stat(filepath.Join(dir, "report.json")); err == nil {
				r.StartedAt = info.ModTime().UTC()
			}
		}
		ref := &artifactRunRef{AttemptID: r.AttemptID, Verdict: r.Verdict, Execution: r.Execution, StartedAt: r.StartedAt, Dir: dir}
		k := r.Artifact.Workspace + "\x00" + r.Artifact.ID
		if old := out[k]; old == nil || old.StartedAt.Before(ref.StartedAt) {
			out[k] = ref
		}
	}
	return out
}

func lastRunFor(runs map[string]*artifactRunRef, e artifactEntry) *artifactRunRef {
	a, b := runs[e.Workspace+"\x00"+e.ID], runs["\x00"+e.ID]
	if a == nil || (b != nil && b.StartedAt.After(a.StartedAt)) {
		return b
	}
	return a
}

// copyTree copies a folder, skipping hidden entries and any nested folder that
// holds its own manifest (that is a separate artifact).
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if p != src && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			if p != src {
				for _, n := range []string{manifestName, draftManifestName} {
					if _, err := os.Lstat(filepath.Join(p, n)); err == nil {
						return filepath.SkipDir
					}
				}
			}
			return os.MkdirAll(target, 0o700)
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file; artifacts hold regular files only", p)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm()|0o600)
	})
}

var environmentPathField = regexp.MustCompile(`"path"\s*:\s*"((?:[^"\\]|\\.)*)"`)

// rewriteEnvironmentRef replaces a manifest's environment "path" with an "id",
// keeping the rest of the file byte for byte.
func rewriteEnvironmentRef(manifest, path, id string) error {
	data, err := os.ReadFile(manifest)
	if err != nil {
		return err
	}
	var matches [][]int
	for _, m := range environmentPathField.FindAllSubmatchIndex(data, -1) {
		var v string
		if json.Unmarshal([]byte(`"`+string(data[m[2]:m[3]])+`"`), &v) == nil && v == path {
			matches = append(matches, m)
		}
	}
	if len(matches) != 1 {
		return fmt.Errorf("%s: cannot find a unique environment path %q to rewrite", manifest, path)
	}
	idJSON, _ := json.Marshal(id)
	m := matches[0]
	out := append(append(append([]byte{}, data[:m[0]]...), []byte(`"id": `+string(idJSON))...), data[m[1]:]...)
	info, err := os.Stat(manifest)
	if err != nil {
		return err
	}
	return os.WriteFile(manifest, out, info.Mode().Perm())
}

// kindDir is the folder Follow writes an artifact of this kind into.
func kindDir(kind, legacyTop string) string {
	if kind == "environment" {
		return "envs"
	}
	if legacyTop == "examples" {
		return "examples"
	}
	return "scenarios"
}

// freeSlug returns dir/slug, or dir/slug-2, -3... when that folder exists or
// is already planned.
func freeSlug(dir, slug string, planned map[string]bool) string {
	p := filepath.Join(dir, slug)
	for n := 2; ; n++ {
		if _, err := os.Lstat(p); os.IsNotExist(err) && !planned[p] {
			return p
		}
		p = filepath.Join(dir, fmt.Sprintf("%s-%d", slug, n))
	}
}

type importItem struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	From   string `json:"from"`
	To     string `json:"to,omitempty"`
	Action string `json:"action"`
	Note   string `json:"note,omitempty"`
}

// importWorkspace copies a legacy artifact folder into w. Drafts/ folds into
// the kind folders, environment paths become ids, a reviewed manifest wins
// over a draft with the same id, and the source is never modified.
func importWorkspace(w workspace, src string, dryRun bool) ([]importItem, error) {
	src, err := filepath.Abs(src)
	if err != nil {
		return nil, err
	}
	if rel, err := filepath.Rel(w.Store, src); err == nil && !strings.HasPrefix(rel, "..") {
		return nil, errors.New("the source is inside the workspace store")
	}
	paths, err := walkManifests(src, func(rel string) bool { return rel == "skills" })
	if err != nil {
		return nil, err
	}
	existing, err := indexWorkspace(w)
	if err != nil {
		return nil, err
	}
	have := map[string]bool{}
	for _, e := range existing {
		have[e.ID] = true
	}
	type cand struct {
		path  string
		head  manifestHead
		draft bool
		item  importItem
	}
	var cands []*cand
	byID := map[string][]*cand{}
	var items []importItem
	for _, p := range paths {
		rel, _ := filepath.Rel(src, p)
		h, err := readManifestHead(p)
		if err != nil || h.ID == "" {
			note := "manifest has no id"
			if err != nil {
				note = err.Error()
			}
			items = append(items, importItem{From: rel, Action: "skipped", Note: note})
			continue
		}
		c := &cand{path: p, head: h, draft: filepath.Base(p) == draftManifestName, item: importItem{ID: h.ID, Kind: h.Kind, From: rel}}
		cands = append(cands, c)
		byID[h.ID] = append(byID[h.ID], c)
	}
	// Choose one manifest per id: reviewed over draft, then the first found.
	chosen := map[string]*cand{}
	for id, cs := range byID {
		best := cs[0]
		for _, c := range cs[1:] {
			if best.draft && !c.draft {
				best = c
			}
		}
		chosen[id] = best
		for _, c := range cs {
			if c == best {
				continue
			}
			c.item.Action = "skipped"
			c.item.Note = "duplicate id; kept " + best.item.From
		}
	}
	// Plan destinations; reviewed manifests claim their folder names first.
	planned := map[string]bool{}
	order := append([]*cand(nil), cands...)
	sort.SliceStable(order, func(i, j int) bool { return !order[i].draft && order[j].draft })
	for _, c := range order {
		if chosen[c.head.ID] != c {
			continue
		}
		if have[c.head.ID] {
			c.item.Action, c.item.Note = "skipped", "already in the workspace"
			continue
		}
		top := strings.SplitN(filepath.ToSlash(c.item.From), "/", 2)[0]
		base := filepath.Join(w.Store, kindDir(c.head.Kind, top))
		dest := freeSlug(base, filepath.Base(filepath.Dir(c.path)), planned)
		planned[dest] = true
		rel, _ := filepath.Rel(w.Store, filepath.Join(dest, filepath.Base(c.path)))
		c.item.To, c.item.Action = rel, "imported"
	}
	for _, c := range cands {
		if c.item.Action != "imported" || c.head.Environment == nil || c.head.Environment.Path == "" {
			continue
		}
		target, err := resolveEnvironmentPath(c.path, c.head.Environment.Path)
		if err != nil {
			c.item.Note = "environment path kept: " + err.Error()
			continue
		}
		th, err := readManifestHead(target)
		if err != nil || th.ID == "" {
			c.item.Note = "environment path kept: target unreadable"
			continue
		}
		if chosen[th.ID] == nil && !have[th.ID] {
			c.item.Note = "environment path kept: " + th.ID + " is not imported"
			continue
		}
		c.item.Note = "environment " + th.ID + " referenced by id"
	}
	for _, c := range cands {
		items = append(items, c.item)
	}
	if dryRun {
		return items, nil
	}
	for _, c := range cands {
		if c.item.Action != "imported" {
			continue
		}
		dest := filepath.Dir(filepath.Join(w.Store, c.item.To))
		if err := copyTree(filepath.Dir(c.path), dest); err != nil {
			return items, fmt.Errorf("import %s: %w", c.item.From, err)
		}
		if strings.HasPrefix(c.item.Note, "environment ") && strings.HasSuffix(c.item.Note, " referenced by id") {
			id := strings.TrimSuffix(strings.TrimPrefix(c.item.Note, "environment "), " referenced by id")
			if err := rewriteEnvironmentRef(filepath.Join(w.Store, c.item.To), c.head.Environment.Path, id); err != nil {
				return items, err
			}
		}
	}
	return items, nil
}

// copyArtifact copies an artifact, and the environment it references, from
// one workspace to another. It never overwrites an id the target already has.
func copyArtifact(from, to workspace, id string) ([]importItem, error) {
	if from.Key == to.Key {
		return nil, errors.New("source and target workspace are the same")
	}
	e, err := findArtifact(from, id)
	if err != nil {
		return nil, err
	}
	if _, err := findArtifact(to, id); err == nil {
		return nil, fmt.Errorf("workspace %s already has %s", to.Key, id)
	}
	h, err := readManifestHead(e.Path)
	if err != nil {
		return nil, err
	}
	var items []importItem
	var envPath string
	envID := ""
	if h.Environment != nil {
		envPath, err = resolveEnvironmentRef(e.Path, h.Environment.Path, h.Environment.ID)
		if err != nil {
			return nil, err
		}
		eh, err := readManifestHead(envPath)
		if err != nil {
			return nil, err
		}
		envID = eh.ID
	}
	place := func(path, kind string) (string, error) {
		rel, _ := filepath.Rel(from.Store, path)
		top := strings.SplitN(filepath.ToSlash(rel), "/", 2)[0]
		dest := freeSlug(filepath.Join(to.Store, kindDir(kind, top)), filepath.Base(filepath.Dir(path)), nil)
		if err := copyTree(filepath.Dir(path), dest); err != nil {
			return "", err
		}
		out, _ := filepath.Rel(to.Store, filepath.Join(dest, filepath.Base(path)))
		return out, nil
	}
	if envID != "" {
		if _, err := findArtifact(to, envID); err == nil {
			items = append(items, importItem{ID: envID, Kind: "environment", Action: "kept", Note: "target already has this environment"})
		} else {
			rel, err := place(envPath, "environment")
			if err != nil {
				return items, err
			}
			items = append(items, importItem{ID: envID, Kind: "environment", To: rel, Action: "copied", Note: "environment of " + id})
		}
	}
	rel, err := place(e.Path, e.Kind)
	if err != nil {
		return items, err
	}
	item := importItem{ID: id, Kind: e.Kind, To: rel, Action: "copied"}
	if h.Environment != nil && h.Environment.Path != "" {
		if err := rewriteEnvironmentRef(filepath.Join(to.Store, rel), h.Environment.Path, envID); err != nil {
			return items, err
		}
		item.Note = "environment " + envID + " referenced by id"
	}
	return append(items, item), nil
}

func printJSON(out io.Writer, v any) error {
	enc := json.NewEncoder(out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
