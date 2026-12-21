package follow

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

const nativeSelectionLimit = 1 << 20
const nativeSourceLimit = 32 << 20
const nativeCellLimit = 1 << 20 // cells in one terminal line

// nativeProjectedLimit bounds the projected text kept for one mapping, across
// all screen segments. Completed lines are immutable, so only the current line
// is held as cells; history costs one byte plus one compact span per byte.
const nativeProjectedLimit = nativeSourceLimit

type nativeMarkDraft struct {
	Selection *OutputRange `json:"selection,omitempty"`
	Error     string       `json:"error,omitempty"`
}

// nativeSpan is a source byte range within one segment (segments are at most
// nativeSourceLimit bytes, so int32 offsets suffice and keep spans compact).
type nativeSpan struct{ start, end int32 }

type nativeCell struct {
	text string
	span nativeSpan
}
type nativeProjection struct {
	text  []byte
	spans []nativeSpan
}

// Project ordinary shell output with source provenance. Deliberately refuse
// unsupported screen operations: a guessed reference is worse than no reference.
func projectNativeOutput(data []byte, budget *int) (nativeProjection, error) {
	if len(data) > nativeSourceLimit {
		return nativeProjection{}, errors.New("selection mapping exceeds its source/snapshot limit")
	}
	var result nativeProjection
	line := []nativeCell{}
	col := 0
	errCells := errors.New("selection mapping exceeds the terminal-cell limit for one line")
	// The cursor never leaves the current line (no supported vertical motion),
	// so a line is final once its newline is written.
	flush := func(newline *nativeSpan) error {
		// tmux's copy-mode text omits trailing blank cells of each logical line,
		// including explicitly written spaces such as a prompt's "$ ".
		cells := line
		for len(cells) > 0 && cells[len(cells)-1].text == " " {
			cells = cells[:len(cells)-1]
		}
		size := 0
		for _, cell := range cells {
			size += len(cell.text)
		}
		if newline != nil {
			size++
		}
		if *budget -= size; *budget < 0 {
			return errors.New("selection mapping exceeds the projected-output limit")
		}
		for _, cell := range cells {
			result.text = append(result.text, cell.text...)
			for range len(cell.text) {
				result.spans = append(result.spans, cell.span)
			}
		}
		if newline != nil {
			result.text = append(result.text, '\n')
			result.spans = append(result.spans, *newline)
		}
		line = line[:0]
		return nil
	}
	unsupported := func() (nativeProjection, error) {
		return nativeProjection{}, errors.New("selection cannot be mapped through unsupported terminal screen operations")
	}
	insert := false
	errSplitCell := errors.New("selection cannot be mapped through an edit that splits a wide character")
	put := func(text string, width int, span nativeSpan) error {
		if col+width > nativeCellLimit || insert && len(line)+width > nativeCellLimit {
			return errCells
		}
		if insert && col < len(line) {
			// Insert mode (IRM) shifts the rest of the line right before writing.
			if line[col].text == "" {
				return errSplitCell
			}
			line = append(line[:col], append(make([]nativeCell, width), line[col:]...)...)
		}
		for len(line) < col+width {
			line = append(line, nativeCell{" ", nativeSpan{}})
		}
		line[col] = nativeCell{text, span}
		for n := 1; n < width; n++ {
			line[col+n] = nativeCell{"", span}
		}
		col += width
		return nil
	}
	for at := 0; at < len(data); {
		switch data[at] {
		case '\x1b':
			if at+1 >= len(data) {
				break
			}
			if data[at+1] == '[' {
				end := at + 2
				for end < len(data) && !(data[end] >= 0x40 && data[end] <= 0x7e) {
					end++
				}
				if end == len(data) {
					at = len(data)
					continue
				}
				arg := string(data[at+2 : end])
				final := data[end]
				switch final {
				case 'm': // SGR changes attributes, not cells.
				case 'h', 'l':
					if arg == "4" { // insert/replace mode, used by line editors
						insert = final == 'h'
						break
					}
					if arg != "?1" && arg != "34" && arg != "?2004" && arg != "?25" && arg != "?12" && arg != "?1000" && arg != "?1002" && arg != "?1003" && arg != "?1004" && arg != "?1006" {
						return unsupported()
					}
				case 'c': // Device-attributes queries do not alter cells.
					if arg != "" && arg != "0" && arg != ">" && arg != ">0" {
						return unsupported()
					}
				case 'n': // Status/cursor reports.
					if arg != "5" && arg != "6" && arg != "?6" {
						return unsupported()
					}
				case 'q': // DECSCUSR cursor shape (intermediate space).
					if len(arg) != 2 || arg[0] < '0' || arg[0] > '6' || arg[1] != ' ' {
						return unsupported()
					}
				case 'J':
					if arg != "3" {
						return unsupported()
					} // Erase saved history, not cells.
				case 'P', '@': // delete/insert characters at the cursor (line editing)
					n := 1
					if arg != "" {
						var err error
						n, err = strconv.Atoi(arg)
						if err != nil || n < 0 || n > nativeCellLimit {
							return unsupported()
						}
					}
					n = max(1, n)
					if col >= len(line) {
						break
					}
					if line[col].text == "" {
						return nativeProjection{}, errSplitCell
					}
					if final == 'P' {
						end := min(len(line), col+n)
						if end < len(line) && line[end].text == "" {
							return nativeProjection{}, errSplitCell
						}
						line = append(line[:col], line[end:]...)
					} else {
						if len(line)+n > nativeCellLimit {
							return nativeProjection{}, errCells
						}
						blank := make([]nativeCell, n)
						for i := range blank {
							blank[i] = nativeCell{" ", nativeSpan{}}
						}
						line = append(line[:col], append(blank, line[col:]...)...)
					}
				case 'C', 'D', 'G', 'K':
					n := 1
					if arg != "" {
						var err error
						n, err = strconv.Atoi(arg)
						if err != nil || n < 0 || n > nativeCellLimit {
							return unsupported()
						}
					}
					if final == 'C' {
						col += max(1, n)
					}
					if final == 'D' {
						col = max(0, col-max(1, n))
					}
					if final == 'G' {
						col = max(0, n-1)
					}
					if final == 'K' {
						if arg == "" || arg == "0" {
							line = line[:min(col, len(line))]
						} else if arg == "2" {
							line = line[:0]
						} else {
							return unsupported()
						}
					}
				default:
					return unsupported()
				}
				at = end + 1
				continue
			}
			if data[at+1] == '=' || data[at+1] == '>' { // Keypad input mode.
				at += 2
				continue
			}
			if data[at+1] == ']' {
				end := at + 2
				for end < len(data) && data[end] != 7 && !(data[end] == 27 && end+1 < len(data) && data[end+1] == '\\') {
					end++
				}
				if end == len(data) {
					at = end
					continue
				}
				if data[end] == 27 {
					end++
				}
				at = end + 1
				continue
			}
			return unsupported()
		case '\r':
			col = 0
			at++
			continue
		case '\n':
			start := at
			if at > 0 && data[at-1] == '\r' {
				start--
			}
			if err := flush(&nativeSpan{int32(start), int32(at + 1)}); err != nil {
				return nativeProjection{}, err
			}
			at++
			continue
		case '\b':
			col = max(0, col-1)
			at++
			continue
		case '\t':
			n := 8 - col%8
			span := nativeSpan{int32(at), int32(at + 1)}
			for i := 0; i < n; i++ {
				if err := put(" ", 1, span); err != nil {
					return nativeProjection{}, err
				}
			}
			at++
			continue
		case 0, 7:
			at++
			continue
		}
		if data[at] < 32 || data[at] == 127 {
			return unsupported()
		}
		if !utf8.FullRune(data[at:]) {
			break
		}
		if r, n := utf8.DecodeRune(data[at:]); r == utf8.RuneError && n == 1 {
			return unsupported()
		}
		cluster, _, width, _ := uniseg.FirstGraphemeCluster(data[at:], -1)
		if width == 0 {
			return unsupported()
		}
		if err := put(string(cluster), width, nativeSpan{int32(at), int32(at + len(cluster))}); err != nil {
			return nativeProjection{}, err
		}
		at += len(cluster)
	}
	if err := flush(nil); err != nil {
		return nativeProjection{}, err
	}
	return result, nil
}

// tmux's whole-history copy joins soft-wrapped rows. Rewrap that exact snapshot
// to locate a selection's top-left cell without searching for its text.
func snapshotOffset(text []byte, width, x, y int) (int, error) {
	row, col := 0, 0
	for at := 0; at < len(text); {
		if row == y && col == x {
			return at, nil
		}
		if text[at] == '\n' {
			if row == y && x >= col {
				return at, nil
			}
			row++
			col = 0
			at++
			continue
		}
		cluster, _, cw, _ := uniseg.FirstGraphemeCluster(text[at:], -1)
		if cw == 0 {
			return 0, errors.New("unsupported selection cell width")
		}
		if col+cw > width {
			row++
			col = 0
		}
		if row == y && x >= col && x < col+cw {
			return at, nil
		}
		col += cw
		at += len(cluster)
	}
	if row == y && x >= col {
		return len(text), nil
	}
	return 0, errors.New("selection coordinates do not fit the terminal snapshot")
}

func mapNativeSelection(raw, snapshot, selected []byte, width, sx, sy int) (*OutputRange, error) {
	if len(selected) == 0 {
		return nil, errors.New("terminal selection is empty")
	}
	start, err := snapshotOffset(snapshot, width, sx, sy)
	if err != nil {
		return nil, err
	}
	end := start + len(selected)
	if end > len(snapshot) || !bytes.Equal(snapshot[start:end], selected) {
		return nil, errors.New("terminal selection changed or cannot be mapped exactly")
	}
	// tmux includes empty screen rows in the whole-history copy. They have no
	// source bytes. Keep any newline actually included in the selected text.
	snapshot = snapshot[:max(end, len(bytes.TrimRight(snapshot, "\n")))]
	snapshot, start, end = trimSnapshotLines(snapshot, start, end)
	if len(raw) > nativeSourceLimit || len(snapshot) > nativeSelectionLimit {
		return nil, errors.New("selection mapping exceeds its source/snapshot limit")
	}
	primary, err := primaryNativeOutput(raw)
	if err != nil {
		return nil, err
	}
	var result *OutputRange
	budget := 128
	projected := nativeProjectedLimit
	projections := make([]nativeProjection, len(primary.segments))
	aligned := make([][][3]int, len(primary.segments))
	for i, segment := range primary.segments {
		projections[i], err = projectNativeOutput(primary.data[segment.start:segment.end], &projected)
		if err != nil {
			return nil, err
		}
		aligned[i], err = nativeAlignments(projections[i].text, snapshot, segment.cleared, &budget)
		if err != nil {
			return nil, err
		}
	}
	// Output before a clear survives as scrollback directly above the next
	// segment's verified placement. Anchor earlier segments to that boundary.
	for i := len(primary.segments) - 1; i > 0; i-- {
		for _, next := range aligned[i] {
			if next[0] != 0 {
				continue // only a segment whose own start is placed anchors its predecessor
			}
			preceding, err := precedingAlignments(projections[i-1].text, snapshot, next[1], &budget)
			if err != nil {
				return nil, err
			}
			aligned[i-1] = append(aligned[i-1], preceding...)
		}
	}
	for i, segment := range primary.segments {
		projection := projections[i]
		for _, alignment := range aligned[i] {
			pos, origin, length := alignment[0], alignment[1], alignment[2]
			if start < origin || end > origin+length {
				continue
			}
			r, err := nativeRange(projection, pos+start-origin, pos+end-origin)
			if err != nil {
				return nil, err
			}
			r.Start += int64(segment.start)
			r.End += int64(segment.start)
			for _, excluded := range primary.excluded {
				if r.Start < excluded.End && r.End > excluded.Start {
					return nil, errors.New("selection crosses alternate-screen output and cannot be saved as one recording range")
				}
			}
			if result != nil && *result != *r {
				return nil, errors.New("terminal snapshot is ambiguous in retained output")
			}
			result = r
		}
	}
	if result == nil {
		return nil, errors.New("terminal snapshot does not match retained output")
	}
	return result, nil
}

func nativeRange(projection nativeProjection, start, end int) (*OutputRange, error) {
	spans := projection.spans[start:end]
	result := OutputRange{Start: int64(spans[0].start), End: int64(spans[len(spans)-1].end)}
	previous := spans[0]
	for _, span := range spans {
		if span.end <= span.start || span.start < previous.start {
			return nil, errors.New("selected screen cells do not form a recording range")
		}
		previous = span
	}
	// A partial tab/cluster cannot be represented by a byte subrange.
	first, last := start, end
	if first > 0 && projection.spans[first-1] == spans[0] || last < len(projection.spans) && projection.spans[last] == spans[len(spans)-1] {
		return nil, errors.New("selection cuts through a terminal character")
	}
	return &result, nil
}

func captureMarkContext(path string, stdin io.Reader) error {
	data, err := io.ReadAll(io.LimitReader(stdin, nativeSelectionLimit+1))
	if err != nil {
		return err
	}
	if len(data) > nativeSelectionLimit {
		return atomicJSON(path, struct {
			Text  string
			Error string
		}{Error: "terminal snapshot exceeds 1 MiB"})
	}
	return atomicJSON(path, struct {
		Text  string
		Error string
	}{Text: string(data)})
}

// runNativeMark receives selected text through tmux pipe-no-clear, never shell
// interpolation or a paste buffer. Only endpoints survive in the mark event.
func runNativeMark(args []string, stdin io.Reader) error {
	if len(args) != 8 {
		return errors.New("invalid native mark invocation")
	}
	dir, err := filepath.EvalSymlinks(args[0])
	if err != nil {
		return err
	}
	s, err := loadSession(dir)
	if err != nil {
		return err
	}
	values := make([]int, 6)
	for i := range values {
		values[i], err = strconv.Atoi(args[i+2])
		if err != nil || values[i] < 0 {
			return errors.New("invalid selection geometry")
		}
	}
	width, sx, sy, ex, ey, rectangle := values[0], values[1], values[2], values[3], values[4], values[5]
	if width < 1 || width > 10000 || max(sx, ex) > width || max(sy, ey) > nativeCellLimit {
		return errors.New("invalid selection geometry")
	}
	if ey < sy || ey == sy && ex < sx {
		sx, ex = ex, sx
		sy, ey = ey, sy
	}
	selected, err := io.ReadAll(io.LimitReader(stdin, nativeSelectionLimit+1))
	if err != nil {
		return err
	}
	runtime := captureRuntime(s)
	temp, err := os.MkdirTemp(runtime, "mark-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	draft := nativeMarkDraft{}
	// A single-row rectangle covers the same cells as an ordinary selection.
	if rectangle != 0 && sy != ey {
		draft.Error = "Rectangular selections spanning rows cannot be saved as one recording range. Toggle rectangle mode off (v in vi copy mode, R in emacs) or press q and select again."
	} else if len(selected) > nativeSelectionLimit {
		draft.Error = "Terminal selection exceeds 1 MiB."
	} else {
		var snapshot []byte
		// Remember the user's view so restoring the highlight does not scroll it.
		view, _ := tmux(s, "display", "-p", "-t", s.Pane, "#{selection_active} #{scroll_position} #{copy_cursor_x} #{copy_cursor_y}")
		if rectangle != 0 {
			// tmux can copy an empty rectangle after a mouse drag in rectangle mode.
			// On one row a linear selection covers the same cells; let tmux copy it again.
			var text string
			text, err = pipeMarkContext(s, runtime, filepath.Join(temp, "selected.json"), "send-keys", "-t", s.Pane, "-X", "rectangle-off")
			if err == nil {
				selected = []byte(text)
			}
		}
		if err == nil {
			// Use the frozen copy-mode backing grid, not capture-pane's live screen.
			var text string
			text, err = pipeMarkContext(s, runtime, filepath.Join(temp, "context.json"), "send-keys", "-t", s.Pane, "-X", "history-top", ";", "send-keys", "-t", s.Pane, "-X", "start-of-line", ";", "send-keys", "-t", s.Pane, "-X", "begin-selection", ";", "send-keys", "-t", s.Pane, "-X", "history-bottom", ";", "send-keys", "-t", s.Pane, "-X", "end-of-line")
			if err == nil {
				snapshot = []byte(text)
				var file *os.File
				file, err = os.Open(filepath.Join(dir, "output.bin"))
				if err == nil {
					var raw []byte
					raw, err = io.ReadAll(io.LimitReader(file, nativeSourceLimit+1))
					_ = file.Close()
					if len(raw) > nativeSourceLimit {
						err = errors.New("native selection mapping is limited to recordings up to 32 MiB")
					}
					if err == nil {
						draft.Selection, err = mapNativeSelection(raw, snapshot, selected, width, sx, sy)
					}
				}
			}
		}
		// Restore the original highlight before opening the popup.
		restore := []string{"send-keys", "-t", s.Pane, "-X", "clear-selection", ";", "send-keys", "-t", s.Pane, "-X", "history-top", ";", "send-keys", "-t", s.Pane, "-X", "start-of-line"}
		move := func(n int, key string) {
			if n > 0 {
				restore = append(restore, ";", "send-keys", "-t", s.Pane, "-N", strconv.Itoa(n), "-X", key)
			}
		}
		steps := func(x, y int) int {
			start, e1 := snapshotOffset(snapshot, width, 0, y)
			end, e2 := snapshotOffset(snapshot, width, x, y)
			if e1 == nil && e2 == nil && end >= start {
				return uniseg.GraphemeClusterCount(string(snapshot[start:end]))
			}
			return x
		}
		move(sy, "cursor-down")
		move(steps(sx, sy), "cursor-right")
		restore = append(restore, ";", "send-keys", "-t", s.Pane, "-X", "begin-selection")
		// start-of-line may jump to the first row of a soft-wrapped line.
		// Reset from history-top before moving to the endpoint's physical row.
		restore = append(restore, ";", "send-keys", "-t", s.Pane, "-X", "history-top", ";", "send-keys", "-t", s.Pane, "-X", "start-of-line")
		move(ey, "cursor-down")
		move(steps(ex, ey), "cursor-right")
		_, restoreErr := tmux(s, restore...)
		restoreNativeView(s, view, rectangle != 0)
		if err == nil {
			err = restoreErr
		}
		if err != nil {
			draft.Error = err.Error()
			draft.Selection = nil
		}
	}
	path := filepath.Join(temp, "draft.json")
	if err := atomicJSON(path, draft); err != nil {
		return err
	}
	// The popup can remain open as long as the user needs. The helper cleans its
	// private transient context after the popup exits, including cancellation.
	cmd := tmuxCommand(context.Background(), s, "display-popup", "-c", args[1], "-E", "-d", runtime, "-w", "90%", "-h", "80%", "-T", "Follow mark", "./recorder", "_mark-prompt", "./evidence", path)
	return cmd.Run()
}

// pipeMarkContext runs optional copy-mode commands, then pipes the current
// selection through the private helper and returns its text.
func pipeMarkContext(s Session, runtime, path string, before ...string) (string, error) {
	command := shellQuote(filepath.Join(runtime, "recorder")) + " _mark-context " + shellQuote(path)
	args := append([]string{}, before...)
	if len(args) > 0 {
		args = append(args, ";")
	}
	args = append(args, "send-keys", "-t", s.Pane, "-X", "pipe-no-clear", command)
	if _, err := tmux(s, args...); err != nil {
		return "", err
	}
	var captured struct {
		Text  string
		Error string
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		err := readJSON(path, &captured)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			return "", err
		}
		time.Sleep(10 * time.Millisecond)
	}
	if captured.Error != "" {
		return "", errors.New(captured.Error)
	}
	return captured.Text, nil
}

// restoreNativeView returns copy mode to the user's scroll position, cursor
// cell and selection state after the highlight was rebuilt from history-top.
// It is cosmetic: failures leave the restored selection as it is.
func restoreNativeView(s Session, view string, rectangle bool) {
	var active, scroll, cx, cy int
	if _, err := fmt.Sscanf(strings.TrimSpace(view), "%d %d %d %d", &active, &scroll, &cx, &cy); err == nil && active == 0 {
		// A stopped (mouse) selection does not follow the cursor, so the view and
		// cursor can move back without changing the selected cells.
		if _, err := tmux(s, "send-keys", "-t", s.Pane, "-X", "stop-selection", ";", "send-keys", "-t", s.Pane, "-X", "goto-line", strconv.Itoa(scroll)); err == nil {
			var nx, ny int
			if now, err := tmux(s, "display", "-p", "-t", s.Pane, "#{copy_cursor_x} #{copy_cursor_y}"); err == nil {
				if _, err := fmt.Sscanf(strings.TrimSpace(now), "%d %d", &nx, &ny); err == nil {
					moves := []string{}
					step := func(n int, less, more string) {
						key := more
						if n < 0 {
							key, n = less, -n
						}
						if n > 0 {
							if len(moves) > 0 {
								moves = append(moves, ";")
							}
							moves = append(moves, "send-keys", "-t", s.Pane, "-N", strconv.Itoa(n), "-X", key)
						}
					}
					step(cy-ny, "cursor-up", "cursor-down")
					step(cx-nx, "cursor-left", "cursor-right")
					if len(moves) > 0 {
						_, _ = tmux(s, moves...)
					}
				}
			}
		}
	}
	if rectangle {
		_, _ = tmux(s, "send-keys", "-t", s.Pane, "-X", "rectangle-on")
	}
}
