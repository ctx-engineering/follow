package follow

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// The persistent inode, not the runtime socket or a PID, establishes exclusive
// evidence ownership. Never unlink these locks while a writer could exist.
func nonblockingLock(path string, create bool) (func(), error) {
	flags := os.O_RDWR | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("ownership lock is not a regular file")
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("evidence is busy (recorder or lifecycle operation still active): %w", err)
	}
	if create {
		if err := f.Sync(); err != nil {
			f.Close()
			return nil, err
		}
		if err := syncRecoveryDir(filepath.Dir(path)); err != nil {
			f.Close()
			return nil, err
		}
	}
	return func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN); _ = f.Close() }, nil
}

func recorderLock(dir string, create bool) (func(), error) {
	return nonblockingLock(filepath.Join(dir, ".recorder.lock"), create)
}

// Reject FIFOs/devices/symlinks before reading recovery input. O_NONBLOCK also
// prevents a substituted FIFO from making an ostensibly read-only scan hang.
func recoveryFile(path string) (*os.File, int64, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, 0, fmt.Errorf("recovery input must be a regular file: %s", filepath.Base(path))
	}
	return f, info.Size(), nil
}

func recoveryInputs(dir string) error {
	for _, name := range []string{"session.json", "shells.json", "output.bin", "events.jsonl", "final.json", "recording-stop.json", "recording-final.json"} {
		f, _, err := recoveryFile(filepath.Join(dir, name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		f.Close()
	}
	return nil
}

type RecoveredShell struct {
	ShellRef
	SourceOutputBytes int64  `json:"source_output_bytes"`
	SourceEventBytes  int64  `json:"source_event_bytes"`
	OutputBytes       int64  `json:"retained_output_bytes"`
	EventBytes        int64  `json:"retained_event_bytes"`
	Events            int64  `json:"retained_events"`
	Reason            string `json:"prefix_end_reason"`
}

type RecoveryReport struct {
	Schema    int              `json:"schema"`
	SessionID string           `json:"session_id"`
	Created   time.Time        `json:"created"`
	State     string           `json:"state"`
	Shells    []RecoveredShell `json:"shells"`
}

func recoveryPath(dir string) string { return filepath.Join(dir, "recovered", filepath.Base(dir)) }

// Both scanning and copying are streaming. A valid event is indivisible: if its
// output is missing, keep the previous prefix rather than invent a shorter event.
func scanRecovery(dir string, s Session) (RecoveredShell, error) {
	result := RecoveredShell{ShellRef: ShellRef{ID: s.ID, Name: s.ShellName}, Reason: "event stream ended without a trusted finalization"}
	out, size, err := recoveryFile(filepath.Join(dir, "output.bin"))
	if err != nil {
		return result, err
	}
	out.Close()
	result.SourceOutputBytes = size
	events, eventSize, err := recoveryFile(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		return result, err
	}
	defer events.Close()
	result.SourceEventBytes = eventSize
	r := bufio.NewReaderSize(events, 64<<10)
	v := eventSequence{}
	for {
		line, readErr := r.ReadSlice('\n')
		if readErr == io.EOF && len(line) == 0 {
			break
		}
		if readErr != nil {
			if readErr != io.EOF && readErr != bufio.ErrBufferFull {
				return result, readErr
			}
			result.Reason = "partial or oversized event record"
			break
		}
		var e Event
		if json.Unmarshal(line, &e) != nil {
			result.Reason = "invalid event JSON"
			break
		}
		if e.Kind == "output" && (e.Length <= 0 || e.Offset < 0 || e.Offset > size || int64(e.Length) > size-e.Offset || e.Offset > s.MaxBytes || int64(e.Length) > s.MaxBytes-e.Offset) {
			result.Reason = "output event extends beyond retained output or configured limit"
			break
		}
		if e.Kind == "mark" && (validateMark(e.Mark) != nil || s.Schema < 5 || e.Mark.SessionID != recordingID(s) || e.Mark.ShellID != s.ID || (e.Mark.Selection != nil && s.Schema < 6)) {
			result.Reason = "invalid mark owner or capability"
			break
		}
		if (e.Kind == "command-start" || e.Kind == "command-return") && s.RepositoryProtocol != "" && (e.Command == nil || e.Command.Repository == nil) {
			result.Reason = "missing repository observation"
			break
		}
		if err := v.accept(e); err != nil {
			result.Reason = err.Error()
			break
		}
		if e.Kind == "capture-boundary" || e.Kind == "capture-ended" {
			result.Reason = "original end records excluded; recovery cannot establish complete capture"
			break
		}
		result.OutputBytes, result.Events = v.offset, v.count
		result.EventBytes += int64(len(line))
	}
	if result.Events == 0 {
		return result, errors.New("no recoverable capture-started event")
	}
	return result, nil
}

func copyRecoveryFile(source, destination string, length int64) error {
	in, size, err := recoveryFile(source)
	if err != nil {
		return err
	}
	defer in.Close()
	if length < 0 {
		length = size
	}
	if length > size {
		return errors.New("recovery source became shorter")
	}
	out, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.CopyN(out, in, length); err != nil {
		return err
	}
	return out.Sync()
}

func syncRecoveryDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func writeRecoveredShell(source, destination string, s Session, prefix RecoveredShell) error {
	if err := privateDir(destination); err != nil {
		return err
	}
	for _, file := range []struct {
		name   string
		length int64
	}{{"session.json", -1}, {"output.bin", prefix.OutputBytes}, {"events.jsonl", prefix.EventBytes}} {
		if err := copyRecoveryFile(filepath.Join(source, file.name), filepath.Join(destination, file.name), file.length); err != nil {
			return err
		}
	}
	output, err := os.OpenFile(filepath.Join(destination, "output.bin"), os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer output.Close()
	events, err := os.OpenFile(filepath.Join(destination, "events.jsonl"), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		return err
	}
	defer events.Close()
	w := evidenceWriter{output: output, events: events, seq: prefix.Events, offset: prefix.OutputBytes}
	// Metadata can also have been lost after the retained prefix.
	w.commands.failure = "recovered after interruption; command coverage may be incomplete"
	w.markFailure = "recovered after interruption; later marks may be missing"
	if err := w.finalize(destination, s, "incomplete", "recovered evidence prefix; capture completeness cannot be established", nil); err != nil {
		return err
	}
	return syncRecoveryDir(destination)
}

func inspectRecovered(dir string, output bool) (Inspection, RecoveryReport, error) {
	snapshot := recoveryPath(dir)
	var report RecoveryReport
	for _, path := range []string{filepath.Join(dir, "recovered"), snapshot} {
		info, err := os.Lstat(path)
		if err != nil {
			return Inspection{}, report, err
		}
		if !info.IsDir() {
			return Inspection{}, report, errors.New("recovery snapshot must be a directory")
		}
	}
	if err := recoveryInputs(snapshot); err != nil {
		return Inspection{}, report, err
	}
	f, _, err := recoveryFile(filepath.Join(snapshot, "recovery.json"))
	if err != nil {
		return Inspection{}, report, err
	}
	f.Close()
	parent, err := loadSession(snapshot)
	if err != nil {
		return Inspection{}, report, err
	}
	membership, err := members(snapshot, parent)
	if err != nil {
		return Inspection{}, report, err
	}
	for _, ref := range membership.Shells {
		if err := recoveryInputs(memberDir(snapshot, ref)); err != nil {
			return Inspection{}, report, err
		}
	}
	if err := readJSON(filepath.Join(snapshot, "recovery.json"), &report); err != nil {
		return Inspection{}, report, err
	}
	i, err := Inspect(snapshot, output)
	if err != nil {
		return i, report, err
	}
	if i.State != "incomplete" || i.Integrity != "verified" || i.Completeness != "incomplete" || report.Schema != 1 || report.SessionID != i.Session.ID || report.State != "incomplete" || report.Created.IsZero() || len(report.Shells) != len(i.Shells) {
		return i, report, errors.New("recovery snapshot is invalid or corrupt; left unchanged")
	}
	for index, shell := range i.Shells {
		p := report.Shells[index]
		if shell.State != "incomplete" || shell.Final == nil || shell.Final.Boundary != nil || p.ID != shell.Session.ID || p.Name != shell.Session.ShellName || p.OutputBytes != shell.Bytes || p.Events+1 != shell.Events || p.Events < 1 || p.OutputBytes < 0 || p.EventBytes <= 0 || p.EventBytes > p.SourceEventBytes || p.OutputBytes > p.SourceOutputBytes {
			return i, report, errors.New("recovery report does not match snapshot")
		}
	}
	i.Reason = "recovered evidence snapshot; originals preserved; capture completeness cannot be established"
	i.Alias, _ = aliasFor(filepath.Dir(filepath.Dir(dir)), i.Session.ID)
	return i, report, nil
}

func recoverRecording(dir string, dryRun bool) (RecoveryReport, error) {
	return recoverWithPublisher(dir, dryRun, os.Rename)
}

// The publication callback permits deterministic failure tests without filling
// or disrupting the host filesystem. Production always uses atomic rename.
func recoverWithPublisher(dir string, dryRun bool, publish func(string, string) error) (RecoveryReport, error) {
	var report RecoveryReport
	// Nonblocking: recovery never queues behind a slow stop or new-shell startup.
	unlock, err := nonblockingLock(filepath.Join(dir, ".session.lock"), false)
	if err != nil {
		return report, err
	}
	defer unlock()
	if err := recoveryInputs(dir); err != nil {
		return report, err
	}
	s, err := loadSession(dir)
	if err != nil {
		return report, err
	}
	if s.Schema < 7 {
		return report, errors.New("recovery requires a recording started with recorder lifetime locks (session schema 7); older evidence is left unchanged")
	}
	networks, err := readNetworkMembers(dir, s)
	if err != nil {
		return report, err
	}
	if len(networks.Sources) != 0 {
		return report, errors.New("recovery of sessions with managed HTTP sources is not supported yet; original evidence left unchanged")
	}
	m, err := members(dir, s)
	if err != nil {
		return report, err
	}
	sessions := make([]Session, len(m.Shells))
	for index, ref := range m.Shells {
		if err := recoveryInputs(memberDir(dir, ref)); err != nil {
			return report, err
		}
		member, err := loadMember(dir, s, ref)
		if err != nil {
			return report, err
		}
		if member.Schema < 7 {
			return report, errors.New("a member lacks the recorder lifetime-lock contract")
		}
		release, err := recorderLock(memberDir(dir, ref), false)
		if err != nil {
			return report, fmt.Errorf("shell %s: %w", ref.Name, err)
		}
		defer release()
		sessions[index] = member
	}
	if _, err := os.Lstat(filepath.Join(dir, "recovered")); err == nil {
		_, report, err = inspectRecovered(dir, false)
		return report, err
	} else if !os.IsNotExist(err) {
		return report, err
	}
	if original, err := Inspect(dir, false); err == nil && original.RecordingFinal != nil && original.Integrity == "verified" {
		return report, errors.New("recording is already finalized; recovery is unnecessary")
	}
	report = RecoveryReport{Schema: 1, SessionID: s.ID, Created: now(), State: "incomplete"}
	for index, ref := range m.Shells {
		p, err := scanRecovery(memberDir(dir, ref), sessions[index])
		if err != nil {
			return report, fmt.Errorf("shell %s: %w", ref.Name, err)
		}
		report.Shells = append(report.Shells, p)
	}
	if dryRun {
		return report, nil
	}
	staging, err := os.MkdirTemp(dir, ".recover-")
	if err != nil {
		return report, err
	}
	defer os.RemoveAll(staging)
	snapshot := filepath.Join(staging, s.ID)
	for index, ref := range m.Shells {
		if err := writeRecoveredShell(memberDir(dir, ref), memberDir(snapshot, ref), sessions[index], report.Shells[index]); err != nil {
			return report, err
		}
	}
	if err := atomicJSON(filepath.Join(snapshot, "shells.json"), m); err != nil {
		return report, err
	}
	if err := atomicJSON(filepath.Join(snapshot, "recording-stop.json"), m); err != nil {
		return report, err
	}
	final := RecordingFinal{Schema: schemaVersion, SessionID: s.ID, State: "incomplete", Ended: now()}
	if s.Schema >= 8 {
		if err := atomicJSON(filepath.Join(snapshot, "networks.json"), networks); err != nil {
			return report, err
		}
		if err := atomicJSON(filepath.Join(snapshot, "network-stop.json"), networks); err != nil {
			return report, err
		}
		hash, _, err := digest(filepath.Join(snapshot, "networks.json"))
		if err != nil {
			return report, err
		}
		final.NetworkRegistryHash = hash
	}
	for _, ref := range m.Shells {
		path := memberDir(snapshot, ref)
		metadata, _, e1 := digest(filepath.Join(path, "session.json"))
		hash, _, e2 := digest(filepath.Join(path, "final.json"))
		if e1 != nil {
			return report, e1
		}
		if e2 != nil {
			return report, e2
		}
		final.Shells = append(final.Shells, MemberFinal{ShellRef: ref, MetadataSHA256: metadata, FinalSHA256: hash})
	}
	if err := atomicJSON(filepath.Join(snapshot, "recording-final.json"), final); err != nil {
		return report, err
	}
	if err := atomicJSON(filepath.Join(snapshot, "recovery.json"), report); err != nil {
		return report, err
	}
	if i, err := Inspect(snapshot, false); err != nil || i.Integrity != "verified" || i.State != "incomplete" {
		return report, errors.New("recovered evidence failed validation; no snapshot published")
	}
	if len(m.Shells) > 1 {
		if err := syncRecoveryDir(filepath.Join(snapshot, "shells")); err != nil {
			return report, err
		}
	}
	if err := syncRecoveryDir(snapshot); err != nil {
		return report, err
	}
	if err := syncRecoveryDir(staging); err != nil {
		return report, err
	}
	if err := publish(staging, filepath.Join(dir, "recovered")); err != nil {
		return report, err
	}
	return report, syncRecoveryDir(dir)
}
