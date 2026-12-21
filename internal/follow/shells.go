package follow

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"syscall"
	"time"
)

type ShellRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type Members struct {
	Schema    int        `json:"schema"`
	SessionID string     `json:"session_id"`
	Shells    []ShellRef `json:"shells"`
}
type MemberFinal struct {
	ShellRef
	MetadataSHA256 string `json:"metadata_sha256"`
	FinalSHA256    string `json:"final_sha256"`
}
type RecordingFinal struct {
	Networks            []networkMemberFinal `json:"networks,omitempty"`
	NetworkRegistryHash string               `json:"network_registry_sha256,omitempty"`
	Schema              int                  `json:"schema"`
	SessionID           string               `json:"session_id"`
	State               string               `json:"state"`
	Ended               time.Time            `json:"ended"`
	Shells              []MemberFinal        `json:"shells"`
}

func fileLock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }, nil
}

func members(dir string, s Session) (Members, error) {
	m := Members{Schema: schemaVersion, SessionID: s.ID, Shells: []ShellRef{{ID: s.ID, Name: "main"}}}
	if !s.MultiShell {
		return m, nil
	}
	if err := readJSON(filepath.Join(dir, "shells.json"), &m); err != nil {
		return m, err
	}
	if m.Schema != schemaVersion || m.SessionID != s.ID || len(m.Shells) == 0 || m.Shells[0] != (ShellRef{ID: s.ID, Name: "main"}) {
		return m, errors.New("invalid shell membership")
	}
	ids, names := map[string]bool{}, map[string]bool{}
	for _, ref := range m.Shells {
		if !idPattern.MatchString(ref.ID) || validateAlias(ref.Name) != nil || ids[ref.ID] || names[ref.Name] {
			return m, errors.New("invalid or duplicate shell identity")
		}
		ids[ref.ID], names[ref.Name] = true, true
	}
	return m, nil
}

func memberDir(dir string, ref ShellRef) string {
	if ref.ID == filepath.Base(dir) {
		return dir
	}
	return filepath.Join(dir, "shells", ref.ID)
}

func loadMember(dir string, parent Session, ref ShellRef) (Session, error) {
	s, err := loadSession(memberDir(dir, ref))
	if err != nil {
		return s, err
	}
	if ref.ID != parent.ID && (s.ParentID != parent.ID || s.ShellName != ref.Name || s.Runtime != parent.Runtime) {
		return s, errors.New("shell metadata does not match membership")
	}
	return s, nil
}

func findShell(dir, name string) (Session, string, error) {
	parent, err := loadSession(dir)
	if err != nil {
		return parent, "", err
	}
	m, err := members(dir, parent)
	if err != nil {
		return parent, "", err
	}
	if name == "" {
		name = "main"
	}
	for _, ref := range m.Shells {
		if ref.Name == name || ref.ID == name {
			s, err := loadMember(dir, parent, ref)
			return s, memberDir(dir, ref), err
		}
	}
	return Session{}, "", fmt.Errorf("unknown shell %q", name)
}

func newShell(dir, name, cwd string, command []string) (s Session, err error) {
	return newShellMode(dir, name, cwd, command, false)
}
func newShellMode(dir, name, cwd string, command []string, managed bool) (s Session, err error) {
	if err = validateAlias(name); err != nil {
		return
	}
	parent, err := loadSession(dir)
	if err != nil {
		return s, err
	}
	if !parent.MultiShell {
		return s, errors.New("this recording predates multiple-shell support; start a new Follow session")
	}
	unlock, err := fileLock(filepath.Join(dir, ".session.lock"))
	if err != nil {
		return s, err
	}
	defer unlock()
	if _, err = os.Stat(filepath.Join(dir, "recording-stop.json")); !errors.Is(err, os.ErrNotExist) {
		return s, errors.New("recording is stopping or stopped; new shells cannot join")
	}
	m, err := members(dir, parent)
	if err != nil {
		return s, err
	}
	for _, ref := range m.Shells {
		if ref.Name == name {
			return s, fmt.Errorf("shell name %q is already in use", name)
		}
	}
	if _, err = tmux(parent, "list-sessions"); err != nil {
		return s, errors.New("session runtime is unavailable")
	}
	cwd, err = filepath.Abs(cwd)
	if err != nil {
		return s, err
	}
	info, err := os.Stat(cwd)
	if err != nil {
		return s, err
	}
	if !info.IsDir() {
		return s, errors.New("cwd must be a directory")
	}
	id, err := newID()
	if err != nil {
		return s, err
	}
	s = Session{Schema: sessionSchemaVersion, ID: id, ParentID: parent.ID, ShellName: name, Created: now(), Cwd: cwd, Command: command, Runtime: parent.Runtime, Tmux: parent.Tmux, MaxBytes: parent.MaxBytes, CaptureProtocol: captureProtocol}
	s.MarkKey = parent.MarkKey
	s.Managed = managed
	if managed {
		for _, ignored := range parent.IgnoreCommands {
			if ignored == "bash" {
				return s, errors.New("managed Bash worker is excluded by this session's .followignore")
			}
		}
	}
	s.AutoNetwork, s.NetworkStartup = parent.AutoNetwork, parent.NetworkStartup
	s.IgnoreFile, s.IgnoreCommands = parent.IgnoreFile, parent.IgnoreCommands
	if s.MarkKey == "" {
		s.MarkKey = "m"
	}
	child := filepath.Join(dir, "shells", id)
	if err = privateDir(child); err != nil {
		return
	}
	if err = privateDir(captureRuntime(s)); err != nil {
		return
	}
	launchCommand, err := prepareBash(&s)
	if err != nil {
		return s, err
	}
	launchCommand = append([]string{filepath.Join(captureRuntime(s), "recorder"), "_session-shell", child}, launchCommand...)
	released := false
	defer func() {
		if err != nil && !released && s.Pane != "" {
			_, _ = tmux(s, "kill-session", "-t", tmuxSession(s))
		}
	}()
	gate := filepath.Join(captureRuntime(s), "gate")
	if err = syscall.Mkfifo(gate, 0600); err != nil {
		return
	}
	root := filepath.Dir(filepath.Dir(dir))
	args := []string{"new-session", "-d", "-s", tmuxSession(s), "-n", name, "-P", "-F", "#{pane_id}", "-c", cwd,
		"-e", "FOLLOW_SESSION=" + parent.ID, "-e", "FOLLOW_SHELL=" + id, "-e", "FOLLOW_DATA_DIR=" + root,
		"bash", "--noprofile", "--norc", "-c", `IFS= read -r ready < "$1" || exit; shift; exec "$@"`, "follow-gate", gate}
	s.Pane, err = tmux(s, append(args, launchCommand...)...)
	if err != nil {
		return
	}
	if _, err = tmux(s, "set-option", "-w", "-t", s.Pane, "@follow_shell", name); err != nil {
		return
	}
	// The agent commands a managed shell through the private socket; no
	// terminal input is ever needed, so humans can watch it natively.
	if err = disableManagedInput(s); err != nil {
		return
	}
	if err = atomicJSON(filepath.Join(child, "session.json"), s); err != nil {
		return
	}
	if err = startRecorder(s, child); err != nil {
		return
	}
	m.Shells = append(m.Shells, ShellRef{ID: s.ID, Name: name})
	if err = atomicJSON(filepath.Join(dir, "shells.json"), m); err != nil {
		return
	}
	err = releaseGate(gate)
	released = err == nil
	if err == nil && managed {
		deadline := time.Now().Add(8 * time.Second)
		for {
			if r, e := managedRPC(s, "managed-result", nil, time.Second); e == nil && r.ManagedReady {
				break
			}
			if time.Now().After(deadline) {
				err = errors.New("managed shell created but worker readiness is unconfirmed; inspect before retrying")
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	return
}

// Inspect keeps the original single-shell fields for compatibility and adds
// member detail plus a verified recording-wide manifest for new sessions.
func Inspect(dir string, output bool) (Inspection, error) {
	i, err := inspectSingle(dir, output)
	if err != nil {
		return i, err
	}
	if !i.Session.MultiShell {
		return i, nil
	}
	m, err := members(dir, i.Session)
	if err != nil {
		i.State, i.Integrity, i.Completeness, i.Reason = "corrupt", "failed", "failed", "invalid shell membership: "+err.Error()
		return i, nil
	}
	main := i
	main.Shells = nil
	i.Shells = []Inspection{main}
	for _, ref := range m.Shells[1:] {
		s, e := loadMember(dir, i.Session, ref)
		var child Inspection
		if e == nil {
			child, e = inspectSingle(memberDir(dir, ref), output)
		}
		if e != nil {
			child = Inspection{Session: s, State: "corrupt", Integrity: "failed", Completeness: "failed", Reason: e.Error()}
			child.Session.ID, child.Session.ShellName = ref.ID, ref.Name
		}
		i.Shells = append(i.Shells, child)
	}
	i.Bytes, i.IndexedBytes, i.Events = 0, 0, 0
	i.MarkCount = 0
	allDone, allVerified, allIntegrity := true, true, true
	anyStopped, anyRecording, anyStopping, anyIncomplete, anyCorrupt := false, false, false, false, false
	for _, child := range i.Shells {
		i.MarkCount += child.MarkCount
		i.Bytes += child.Bytes
		i.IndexedBytes += child.IndexedBytes
		i.Events += child.Events
		allDone = allDone && (child.State == "stopped" || child.State == "exited")
		allVerified = allVerified && child.Completeness == "verified"
		allIntegrity = allIntegrity && child.Integrity == "verified"
		anyStopped = anyStopped || child.State == "stopped"
		anyRecording = anyRecording || child.State == "recording"
		anyStopping = anyStopping || child.State == "stopping"
		anyCorrupt = anyCorrupt || child.State == "corrupt"
		anyIncomplete = anyIncomplete || child.State == "incomplete" || child.State == "interrupted"
	}
	if len(i.Shells) > 1 {
		i.CommandMetadata = CommandSummary{Coverage: i.Shells[0].CommandMetadata.Coverage, Reason: "per-shell command observations; inspect member coverage and unresolved outcomes"}
		for _, shell := range i.Shells {
			m := shell.CommandMetadata
			if m.Coverage != i.CommandMetadata.Coverage {
				i.CommandMetadata.Coverage = "mixed"
			}
			i.CommandMetadata.Started += m.Started
			i.CommandMetadata.Returned += m.Returned
			i.CommandMetadata.Unresolved += m.Unresolved
			i.CommandMetadata.TextUnavailable += m.TextUnavailable
			i.CommandMetadata.Gaps += m.Gaps
		}
		i.Reason = "per-shell terminal streams; no cross-shell execution order is inferred"
		i.Integrity, i.Completeness = "unfinalized", "unverified"
		if allIntegrity {
			i.Integrity = "verified"
		}
		if allVerified {
			i.Completeness = "verified"
		}
		switch {
		case anyCorrupt:
			i.State, i.Integrity, i.Completeness = "corrupt", "failed", "failed"
		case anyIncomplete:
			i.State, i.Completeness = "incomplete", "incomplete"
		case anyStopping:
			i.State = "stopping"
		case anyRecording:
			i.State = "recording"
		case allDone && anyStopped:
			i.State = "stopped"
		case allDone:
			i.State = "exited"
		}
	}
	netDone, netErr := inspectManagedSources(&i, dir)
	if netErr != nil {
		i.State, i.Integrity, i.Completeness, i.Reason = "corrupt", "failed", "failed", "invalid network membership: "+netErr.Error()
		return i, nil
	}
	allDone = allDone && netDone
	var frozen Members
	freezeErr := readJSON(filepath.Join(dir, "recording-stop.json"), &frozen)
	if freezeErr == nil && !reflect.DeepEqual(frozen, m) {
		i.State, i.Integrity, i.Completeness, i.Reason = "corrupt", "failed", "failed", "shell membership differs from stop boundary"
		return i, nil
	}
	if freezeErr != nil && !errors.Is(freezeErr, os.ErrNotExist) {
		i.State, i.Integrity, i.Completeness, i.Reason = "corrupt", "failed", "failed", "invalid recording stop boundary"
		return i, nil
	}
	var final RecordingFinal
	err = readJSON(filepath.Join(dir, "recording-final.json"), &final)
	if err == nil {
		i.RecordingFinal = &final
		valid := freezeErr == nil && final.Schema == schemaVersion && final.SessionID == i.Session.ID && len(final.Shells) == len(m.Shells) && (final.State == "stopped" || final.State == "incomplete")
		if valid {
			for index, ref := range m.Shells {
				meta, _, e1 := digest(filepath.Join(memberDir(dir, ref), "session.json"))
				hash, _, e2 := digest(filepath.Join(memberDir(dir, ref), "final.json"))
				f := final.Shells[index]
				if e1 != nil || e2 != nil || f.ShellRef != ref || f.MetadataSHA256 != meta || f.FinalSHA256 != hash {
					valid = false
					break
				}
			}
		}
		if !valid || !verifyManagedFinal(dir, i.Session, final) || ((final.State == "stopped") != allDone) {
			i.State, i.Integrity, i.Completeness, i.Reason = "corrupt", "failed", "failed", "recording manifest does not match source evidence"
		} else if i.State != "corrupt" {
			i.State = final.State
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		i.State, i.Integrity, i.Completeness, i.Reason = "corrupt", "failed", "failed", "invalid recording manifest"
	} else if freezeErr == nil && allDone {
		i.State, i.Completeness, i.Reason = "stopping", "unverified", "shells finalized; recording manifest is pending"
	}
	return i, nil
}

func stop(dir string) (Inspection, error) {
	s, err := loadSession(dir)
	if err != nil {
		return Inspection{}, err
	}
	if !s.MultiShell {
		return stopSingle(dir)
	}
	unlock, err := fileLock(filepath.Join(dir, ".session.lock"))
	if err != nil {
		return Inspection{}, err
	}
	defer unlock()
	m, err := members(dir, s)
	if err != nil {
		return Inspection{}, err
	}
	i, err := Inspect(dir, false)
	if err != nil {
		return i, err
	}
	if i.RecordingFinal != nil {
		if i.State != "stopped" {
			return i, fmt.Errorf("recording is %s: %s", i.State, i.Reason)
		}
		return i, nil
	}
	// A malformed final manifest is still finalized evidence. Never replace it
	// on retry and thereby turn corruption into an apparently successful stop.
	if _, err := os.Lstat(filepath.Join(dir, "recording-final.json")); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return i, err
		}
		return i, errors.New("recording manifest is corrupt; evidence left unchanged")
	}
	var frozen Members
	if err = readJSON(filepath.Join(dir, "recording-stop.json"), &frozen); errors.Is(err, os.ErrNotExist) {
		err = atomicJSON(filepath.Join(dir, "recording-stop.json"), m)
	} else if err == nil && !reflect.DeepEqual(frozen, m) {
		err = errors.New("shell membership differs from stop boundary")
	}
	if err != nil {
		return i, err
	}
	var wg sync.WaitGroup
	errs := make([]error, len(m.Shells))
	for index, ref := range m.Shells {
		wg.Add(1)
		go func(index int, ref ShellRef) {
			defer wg.Done()
			if _, err := loadMember(dir, s, ref); err != nil {
				errs[index] = err
				return
			}
			_, errs[index] = stopSingle(memberDir(dir, ref))
		}(index, ref)
	}
	networkFinals, registryHash, networkErr := freezeManagedSources(dir, s)
	wg.Wait()
	final := RecordingFinal{Schema: schemaVersion, SessionID: s.ID, State: "stopped", Ended: now(), Shells: []MemberFinal{}}
	final.Networks, final.NetworkRegistryHash = networkFinals, registryHash
	if networkErr != nil {
		final.State = "incomplete"
	}
	if s.Schema >= 8 && registryHash == "" {
		i, _ = Inspect(dir, false)
		return i, fmt.Errorf("network membership could not finalize: %w", networkErr)
	}
	for _, ref := range networkFinals {
		if ref.FinalSHA256 == "" {
			i, _ = Inspect(dir, false)
			return i, fmt.Errorf("network source %s could not finalize capture: %w", ref.Name, networkErr)
		}
	}
	for index, ref := range m.Shells {
		if errs[index] != nil {
			final.State = "incomplete"
		}
		meta, _, e1 := digest(filepath.Join(memberDir(dir, ref), "session.json"))
		hash, _, e2 := digest(filepath.Join(memberDir(dir, ref), "final.json"))
		if e1 != nil || e2 != nil {
			i, _ = Inspect(dir, false)
			return i, fmt.Errorf("shell %s could not finalize capture", ref.Name)
		}
		final.Shells = append(final.Shells, MemberFinal{ShellRef: ref, MetadataSHA256: meta, FinalSHA256: hash})
	}
	if err = atomicJSON(filepath.Join(dir, "recording-final.json"), final); err != nil {
		return i, err
	}
	i, err = Inspect(dir, false)
	if err == nil && i.State != "stopped" {
		err = fmt.Errorf("recording is %s; inspect individual sources", i.State)
	}
	return i, err
}
