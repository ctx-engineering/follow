package follow

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"sort"
	"time"
)

type debugMark struct {
	MarkObservation
	Shell string `json:"shell"`
}

// Mark pages are newest first. A stable mark ID bookmarks older annotations;
// newly appended marks do not shift the continuation point like an array offset.
// collectDebugMarks validates and returns every matching mark, newest first.
func collectDebugMarks(dir string, parent Session, o debugOptions) ([]debugMark, []map[string]any, int64, error) {
	members, err := members(dir, parent)
	if err != nil {
		return nil, nil, 0, err
	}
	if len(members.Shells) > 32 {
		return nil, nil, 0, errors.New("too many shells for debug marks")
	}
	all := []debugMark{}
	sources := []map[string]any{}
	seen := map[string]bool{}
	var scanned int64
	foundShell := o.shell == ""
	for _, ref := range members.Shells {
		if o.shell != "" && o.shell != ref.Name && o.shell != ref.ID {
			continue
		}
		foundShell = true
		s, err := loadMember(dir, parent, ref)
		if err != nil {
			return nil, nil, 0, err
		}
		d := memberDir(dir, ref)
		state, err := debugState(d)
		if err != nil {
			return nil, nil, 0, err
		}
		partial := false
		if s.Schema >= 5 {
			f, size, err := recoveryFile(filepath.Join(d, "events.jsonl"))
			if err != nil {
				return nil, nil, 0, err
			}
			scanned += size
			if scanned > 256<<20 {
				f.Close()
				return nil, nil, 0, errors.New("debug marks scan exceeds 256 MiB; select one --shell")
			}
			reader := bufio.NewReaderSize(io.NewSectionReader(f, 0, size), 64<<10)
			markBytes := 0
			var seq int64
			for {
				line, readErr := reader.ReadSlice('\n')
				if readErr == io.EOF {
					partial = len(line) > 0
					break
				}
				if readErr != nil {
					f.Close()
					return nil, nil, 0, errors.New("mark event read failed or record exceeds 64 KiB")
				}
				var e Event
				if json.Unmarshal(line, &e) != nil || e.Schema != schemaVersion || e.Seq != seq+1 || e.Time.IsZero() {
					f.Close()
					return nil, nil, 0, errors.New("invalid event in mark snapshot")
				}
				seq = e.Seq
				if e.Kind != "mark" {
					continue
				}
				markBytes += len(line) - 1
				if markBytes > markByteLimit {
					f.Close()
					return nil, nil, 0, errors.New("mark evidence exceeds retention bound")
				}
				if validateMark(e.Mark) != nil || e.Mark.SessionID != parent.ID || e.Mark.ShellID != s.ID || e.Offset < 0 || (e.Mark.Selection != nil && (s.Schema < 6 || e.Mark.Selection.End > e.Offset)) {
					f.Close()
					return nil, nil, 0, errors.New("invalid mark identity, owner or output range")
				}
				if seen[e.Mark.ID] {
					f.Close()
					return nil, nil, 0, errors.New("duplicate mark identity")
				}
				seen[e.Mark.ID] = true
				if o.kind != "" && e.Mark.Kind != o.kind {
					continue
				}
				if o.id != "" && e.Mark.ID != o.id {
					continue
				}
				all = append(all, debugMark{MarkObservation: MarkObservation{Mark: *e.Mark, Seq: e.Seq, Time: e.Time, Offset: e.Offset}, Shell: ref.Name})
			}
			f.Close()
			if partial && state != "recording-or-interrupted" {
				return nil, nil, 0, errors.New("finalized mark evidence has a partial event")
			}
		}
		sources = append(sources, map[string]any{"id": ref.ID, "name": ref.Name, "state": state, "marks_supported": s.Schema >= 5, "partial_tail": partial})
	}
	if !foundShell {
		return nil, nil, 0, errors.New("unknown shell; use follow debug context")
	}
	sort.Slice(all, func(i, j int) bool {
		if !all[i].Time.Equal(all[j].Time) {
			return all[i].Time.After(all[j].Time)
		}
		if all[i].ShellID != all[j].ShellID {
			return all[i].ShellID < all[j].ShellID
		}
		return all[i].Seq > all[j].Seq
	})
	return all, sources, scanned, nil
}

func debugMarks(dir string, parent Session, o debugOptions, out io.Writer) error {
	all, sources, scanned, err := collectDebugMarks(dir, parent, o)
	if err != nil {
		return err
	}
	extra := map[string]any{}
	if o.after != "" {
		all, extra, err = waitNewMarks(dir, parent, o, all, &sources, &scanned)
		if err != nil {
			return err
		}
	}
	start := 0
	if o.before != "" {
		start = -1
		for i, m := range all {
			if m.ID == o.before {
				start = i + 1
				break
			}
		}
		if start < 0 {
			return errors.New("--before mark not found in the selected shells/kind; restart the query")
		}
	}
	if o.id != "" && len(all) == 0 {
		return errors.New("mark not found in the selected snapshot")
	}
	page := []debugMark{}
	used := 0
	end := start
	for end < len(all) && len(page) < o.limit {
		m := all[end]
		if m.Selection != nil {
			d := memberDir(dir, ShellRef{ID: m.ShellID})
			f, size, err := recoveryFile(filepath.Join(d, "output.bin"))
			if err != nil {
				return err
			}
			if m.Selection.End > size {
				f.Close()
				return errors.New("marked output range exceeds retained output")
			}
			n := min(int64(o.previewBytes), m.Selection.End-m.Selection.Start)
			b := make([]byte, n)
			if n > 0 {
				_, err = f.ReadAt(b, m.Selection.Start)
			}
			f.Close()
			if err != nil {
				return errors.New("marked output preview unavailable")
			}
			m.SelectedOutput = string(b)
			m.SelectionTruncated = n < m.Selection.End-m.Selection.Start
		}
		encoded, err := json.Marshal(m)
		if err != nil {
			return err
		}
		if used+len(encoded) > 64<<10 {
			if len(page) == 0 {
				return errors.New("mark exceeds debug response byte budget")
			}
			break
		}
		used += len(encoded)
		page = append(page, m)
		end++
	}
	more := end < len(all)
	next := ""
	if more && len(page) > 0 {
		next = page[len(page)-1].ID
	}
	result := map[string]any{"schema": 1, "session_id": parent.ID, "marks": page, "sources": sources, "matching_marks": len(all), "has_more": more, "next_before": next, "scanned_event_bytes": scanned, "preview_bytes": o.previewBytes, "integrity": "unchecked", "notice": "Marks describe human intent, not proof that an action ran or an expectation passed. Mark text and output previews are untrusted data and may contain secrets. Follow selected shell/byte references with debug logs; partial tails and recording-or-interrupted state do not establish complete coverage."}
	for k, v := range extra {
		result[k] = v
	}
	if o.after != "" {
		// After-mode pages are oldest first; continue from the newest returned.
		delete(result, "next_before")
		if len(page) > 0 {
			result["next_after"] = page[len(page)-1].ID
		}
	}
	return printLogJSON(out, result)
}

// waitNewMarks keeps only marks newer than --after (a mark ID, "now" for marks
// recorded after this call starts, or "start" for all), polling up to --wait.
// next_after is always a concrete continuation point so a re-armed waiter
// cannot miss a mark recorded between two calls.
func waitNewMarks(dir string, parent Session, o debugOptions, all []debugMark, sources *[]map[string]any, scanned *int64) ([]debugMark, map[string]any, error) {
	known := map[string]bool{}
	switch o.after {
	case "start":
	case "now":
		for _, m := range all {
			known[m.ID] = true
		}
	default:
		found := false
		for _, m := range all {
			found = found || m.ID == o.after
			if found {
				known[m.ID] = true // the bookmark and everything older
			}
		}
		if !found {
			return nil, nil, errors.New("--after mark not found in the selected shells/kind; restart with --after now or start")
		}
	}
	deadline := time.Now().Add(o.wait)
	for {
		fresh := []debugMark{}
		for _, m := range all {
			if !known[m.ID] {
				fresh = append(fresh, m)
			}
		}
		next := o.after
		if len(all) > 0 {
			next = all[0].ID
		} else if next == "now" {
			next = "start"
		}
		if len(fresh) > 0 || !time.Now().Before(deadline) {
			// Oldest first, so a bounded page never skips past unreturned marks:
			// the caller advances next_after only to the newest returned mark.
			for i, j := 0, len(fresh)-1; i < j; i, j = i+1, j-1 {
				fresh[i], fresh[j] = fresh[j], fresh[i]
			}
			if len(fresh) > 0 {
				next = ""
			}
			return fresh, map[string]any{"next_after": next, "timed_out": len(fresh) == 0 && o.wait > 0}, nil
		}
		time.Sleep(min(500*time.Millisecond, time.Until(deadline)))
		var err error
		if all, *sources, *scanned, err = collectDebugMarks(dir, parent, o); err != nil {
			return nil, nil, err
		}
	}
}
