package follow

import (
	"bytes"
	"errors"
)

// Screen boundaries are handled separately from ordinary line projection. We
// keep byte positions unchanged by masking completed alternate-screen intervals,
// rather than deleting bytes or guessing offsets from selected text.
type nativeSegment struct {
	start, end int
	cleared    bool
}
type nativePrimary struct {
	data     []byte
	segments []nativeSegment
	excluded []OutputRange
}

// Return one complete escape token. Strings must be consumed as a unit: a fake
// screen-switch token embedded in OSC/DCS data is not a terminal operation.
func nativeEscapeEnd(data []byte, at int) (int, bool) {
	if at+1 >= len(data) {
		return len(data), false
	}
	switch data[at+1] {
	case '[':
		for i := at + 2; i < len(data); i++ {
			if data[i] >= 0x40 && data[i] <= 0x7e {
				return i + 1, true
			}
		}
	case ']', 'P', '_', '^', 'X':
		for i := at + 2; i < len(data); i++ {
			if data[at+1] == ']' && data[i] == 7 {
				return i + 1, true
			}
			if data[i] == 27 && i+1 < len(data) && data[i+1] == '\\' {
				return i + 2, true
			}
		}
	default:
		// ESC intermediate bytes (character-set designations, etc.).
		i := at + 1
		for i < len(data) && data[i] >= 0x20 && data[i] <= 0x2f {
			i++
		}
		if i < len(data) {
			return i + 1, true
		}
	}
	return len(data), false
}

func primaryNativeOutput(raw []byte) (nativePrimary, error) {
	p := nativePrimary{data: bytes.Clone(raw)}
	start, alternate := 0, -1
	cleared := false
	for at := 0; at < len(raw); {
		if raw[at] != 27 {
			at++
			continue
		}
		end, complete := nativeEscapeEnd(raw, at)
		if !complete {
			break
		}
		token := string(raw[at:end])
		switch token {
		case "\x1b[?1049h":
			if alternate < 0 {
				alternate = at
			}
		case "\x1b[?1049l":
			if alternate < 0 {
				return p, errors.New("alternate-screen restore has no recorded entry")
			}
			clear(p.data[alternate:end])
			p.excluded = append(p.excluded, OutputRange{int64(alternate), int64(end)})
			if len(p.excluded) > 256 {
				return p, errors.New("selection mapping exceeds the screen-transition limit")
			}
			alternate = -1
		default:
			if alternate >= 0 {
				// These can reset/switch the primary buffer too; don't assume restoration.
				switch token {
				case "\x1bc", "\x1b[!p", "\x1b[?47l", "\x1b[?1047l":
					return p, errors.New("alternate screen contains an unsupported terminal reset")
				}
			} else if token == "\x1b[H" || token == "\x1b[1;1H" || token == "\x1b[f" || token == "\x1b[1;1f" {
				// A home+erase pair establishes an empty primary screen at (0,0).
				// Scrollback may remain in tmux, so post-clear mapping uses a suffix anchor.
				if end < len(raw) && raw[end] == 27 {
					next, ok := nativeEscapeEnd(raw, end)
					if ok && (string(raw[end:next]) == "\x1b[J" || string(raw[end:next]) == "\x1b[0J" || string(raw[end:next]) == "\x1b[2J") {
						p.segments = append(p.segments, nativeSegment{start, at, cleared})
						if len(p.segments) > 256 {
							return p, errors.New("selection mapping exceeds the screen-transition limit")
						}
						start, cleared = next, true
						end = next
					}
				}
			}
		}
		at = end
	}
	if alternate >= 0 {
		return p, errors.New("selection inside an active alternate-screen application is not supported; return to the shell to mark its output")
	}
	p.segments = append(p.segments, nativeSegment{start, len(raw), cleared})
	return p, nil
}

// The whole frozen snapshot is preferred. After a known screen clear, tmux may
// retain earlier scrollback; match an exact suffix of that snapshot to the start
// of the new primary-screen segment. All possible alignments are checked. A
// short repeated tail must never silently choose the newest source occurrence.
func nativeAlignments(projection, snapshot []byte, cleared bool, budget *int) ([][3]int, error) {
	// Triples are projection offset, snapshot offset, matched byte length.
	result := [][3]int{}
	for from := 0; from <= len(projection)-len(snapshot); {
		match := bytes.Index(projection[from:], snapshot)
		if match < 0 {
			break
		}
		match += from
		*budget--
		if *budget < 0 {
			return nil, errors.New("selection snapshot has too many possible matches")
		}
		result = append(result, [3]int{match, 0, len(snapshot)})
		from = match + 1
	}
	if !cleared || len(projection) == 0 || len(snapshot) == 0 {
		return result, nil
	}
	// KMP prefix lengths find every suffix alignment in linear time, including
	// a short frozen snapshot followed by much more recently recorded output.
	pattern := projection[:min(len(projection), len(snapshot))]
	prefix := make([]int, len(pattern))
	for i, j := 1, 0; i < len(pattern); i++ {
		for j > 0 && pattern[i] != pattern[j] {
			j = prefix[j-1]
		}
		if pattern[i] == pattern[j] {
			j++
		}
		prefix[i] = j
	}
	matched := 0
	for _, b := range snapshot {
		for matched > 0 && (matched == len(pattern) || pattern[matched] != b) {
			matched = prefix[matched-1]
		}
		if matched < len(pattern) && pattern[matched] == b {
			matched++
		}
	}
	for matched > 0 {
		origin := len(snapshot) - matched
		if origin > 0 {
			*budget--
			if *budget < 0 {
				return nil, errors.New("selection snapshot has too many possible matches")
			}
			result = append(result, [3]int{0, origin, matched})
		}
		matched = prefix[matched-1]
	}
	return result, nil
}

// precedingAlignments places a segment that ended at a screen clear. tmux keeps
// the cleared rows as scrollback immediately above the next segment's first
// row, so the earlier projection must end exactly at that verified boundary,
// optionally separated by one row break. Only the oldest history may be trimmed,
// so a partial match is accepted solely when it reaches the snapshot start.
// Every candidate is returned; the caller rejects differing ranges.
func precedingAlignments(projection, snapshot []byte, boundary int, budget *int) ([][3]int, error) {
	result := [][3]int{}
	if len(projection) == 0 || boundary <= 0 || boundary > len(snapshot) {
		return result, nil
	}
	for _, separator := range []int{0, 1} {
		end := boundary - separator
		if end <= 0 || separator == 1 && snapshot[end] != '\n' {
			continue
		}
		length := min(len(projection), end)
		origin := end - length
		if length < len(projection) && origin != 0 {
			continue
		}
		if !bytes.Equal(snapshot[origin:end], projection[len(projection)-length:]) {
			continue
		}
		*budget--
		if *budget < 0 {
			return nil, errors.New("selection snapshot has too many possible matches")
		}
		result = append(result, [3]int{len(projection) - length, origin, length})
	}
	return result, nil
}

// trimSnapshotLines removes trailing spaces from every snapshot line, matching
// the projection's normalization, and translates the selection offsets.
func trimSnapshotLines(snapshot []byte, start, end int) ([]byte, int, int) {
	out := make([]byte, 0, len(snapshot))
	newStart, newEnd := -1, -1
	pending := 0
	for at := 0; at <= len(snapshot); at++ {
		if at == len(snapshot) || snapshot[at] == '\n' {
			pending = 0
		}
		if at == start {
			newStart = len(out) + pending
		}
		if at == end {
			newEnd = len(out) + pending
		}
		if at == len(snapshot) {
			break
		}
		if snapshot[at] == ' ' {
			pending++
			continue
		}
		for ; pending > 0; pending-- {
			out = append(out, ' ')
		}
		out = append(out, snapshot[at])
	}
	return out, min(newStart, len(out)), min(newEnd, len(out))
}
