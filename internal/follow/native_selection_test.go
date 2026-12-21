package follow

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestNativeSelectionSourceMapping(t *testing.T) {
	raw := []byte("header\r\nsame\r\n\x1b[31msame λ界\x1b[0m\r\ntail\r\n")
	snapshot := []byte("header\nsame\nsame λ界\ntail\n\n\n")
	r, err := mapNativeSelection(raw, snapshot, []byte("same λ界"), 80, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	start := bytes.LastIndex(raw, []byte("same"))
	if r.Start != int64(start) || string(raw[r.Start:r.End]) != "same λ界" {
		t.Fatalf("wrong source %+v", r)
	}
	// The native snapshot is frozen; later output cannot shift this occurrence.
	raw = append(raw, []byte("same λ界\r\n")...)
	again, err := mapNativeSelection(raw, snapshot, []byte("same λ界"), 80, 0, 2)
	if err != nil || *again != *r {
		t.Fatalf("later output shifted range %+v %v", again, err)
	}
	wrapped := []byte("0123456789ABCDEFGHIJ\r\n")
	r, err = mapNativeSelection(wrapped, []byte("0123456789ABCDEFGHIJ\n"), []byte("CDE"), 10, 2, 1)
	if err != nil || string(wrapped[r.Start:r.End]) != "CDE" {
		t.Fatalf("soft wrap %+v %v", r, err)
	}
	if _, err := mapNativeSelection([]byte("same\r\nsame\r\n"), []byte("same\n"), []byte("same"), 80, 0, 0); err == nil {
		t.Fatal("ambiguous snapshot guessed")
	}
	if _, err := mapNativeSelection([]byte("\x1b[2Jhello"), []byte("hello"), []byte("hello"), 80, 0, 0); err == nil {
		t.Fatal("unsupported screen guessed")
	}
	if _, err := mapNativeSelection([]byte("abc\rX"), []byte("Xbc"), []byte("Xbc"), 80, 0, 0); err == nil {
		t.Fatal("rewritten noncontiguous cells guessed")
	}
}

func selectNativeText(t *testing.T, s Session, row, start, end int) {
	t.Helper()
	commands := []string{"copy-mode", "-t", s.Pane, ";", "send-keys", "-t", s.Pane, "-X", "history-top", ";", "send-keys", "-t", s.Pane, "-X", "start-of-line"}
	if row > 0 {
		commands = append(commands, ";", "send-keys", "-t", s.Pane, "-N", strconv.Itoa(row), "-X", "cursor-down")
	}
	if start > 0 {
		commands = append(commands, ";", "send-keys", "-t", s.Pane, "-N", strconv.Itoa(start), "-X", "cursor-right")
	}
	commands = append(commands, ";", "send-keys", "-t", s.Pane, "-X", "begin-selection", ";", "send-keys", "-t", s.Pane, "-N", strconv.Itoa(end-start), "-X", "cursor-right")
	if _, err := tmux(s, commands...); err != nil {
		t.Fatal(err)
	}
}

func TestNativeSelectionPrefillsPopupFromCopyMode(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	input := filepath.Join(t.TempDir(), "input")
	s, dir, root := fixture(t, "1048576", "bash", "-c", `stty -echo; printf 'header\nsame\nsame λ\n'; while IFS= read -r line; do printf '%s\n' "$line" >> "$1"; done`, "fixture", input)
	if _, err := tmux(s, "set-window-option", "-t", s.Pane, "mode-keys", "emacs"); err != nil {
		t.Fatal(err)
	}
	client := terminalCLI(t, root, "attach", s.ID)
	eventually(t, func() bool { c, e := terminalClients(s); return e == nil && len(c) == 1 })
	eventually(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
		return bytes.Contains(b, []byte("λ"))
	})
	selectNativeText(t, s, 2, 0, 4)
	_, _ = client.master.WriteString("\x02m")
	eventually(t, func() bool { return popupRunning(s) })
	_, _ = client.master.WriteString("\t\t\r")
	eventually(t, func() bool { m, e := readMarks(dir, s); return e == nil && len(m) == 1 })
	marks, _ := readMarks(dir, s)
	output, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
	start := bytes.LastIndex(output, []byte("same"))
	if marks[0].Kind != "expectation" || marks[0].Selection == nil || marks[0].Selection.Start != int64(start) || marks[0].Selection.End != int64(start+4) {
		t.Fatalf("wrong prefill %+v range=%+v start=%d", marks, marks[0].Selection, start)
	}
	_, _ = client.master.WriteString("\r")
	eventually(t, func() bool { return !popupRunning(s) })
	eventually(t, func() bool {
		paths, _ := filepath.Glob(filepath.Join(captureRuntime(s), "mark-*"))
		return len(paths) == 0
	})
	_, _ = tmux(s, "send-keys", "-t", s.Pane, "-X", "cancel")
	_, _ = client.master.WriteString("ordinary\n")
	eventually(t, func() bool { b, _ := os.ReadFile(input); return string(b) == "ordinary\n" })
}

func TestNativeMouseSelectionRemainsHighlighted(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "bash", "-c", `printf 'mouse selection\n'; sleep 60`)
	if _, err := tmux(s, "set-window-option", "-t", s.Pane, "mode-keys", "emacs"); err != nil {
		t.Fatal(err)
	}
	client := terminalCLI(t, root, "attach", s.ID)
	eventually(t, func() bool { c, e := terminalClients(s); return e == nil && len(c) == 1 })
	eventually(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
		return bytes.Contains(b, []byte("mouse selection"))
	})
	// SGR mouse drag over the first five cells, followed by release.
	_, _ = client.master.WriteString("\x1b[<0;1;1M\x1b[<32;6;1M\x1b[<0;6;1m")
	eventually(t, func() bool {
		v, e := tmux(s, "display-message", "-p", "-t", s.Pane, "#{selection_present}")
		return e == nil && v == "1"
	})
	_, _ = client.master.WriteString("\x02m")
	eventually(t, func() bool { return popupRunning(s) })
	_, _ = client.master.WriteString("\t\r")
	eventually(t, func() bool { m, e := readMarks(dir, s); return e == nil && len(m) == 1 })
	marks, _ := readMarks(dir, s)
	if marks[0].Kind != "action" || marks[0].Selection == nil || marks[0].Selection.Start != 0 || marks[0].Selection.End != 5 {
		t.Fatalf("mouse selection %+v range=%+v", marks, marks[0].Selection)
	}
	_, _ = client.master.WriteString("\r")
	eventually(t, func() bool { return !popupRunning(s) })
	// Ensure copied text was never placed into the global paste buffer.
	buffers, _ := tmux(s, "list-buffers")
	if strings.Contains(buffers, "mouse") {
		t.Fatal("selection leaked to clipboard buffer")
	}
	time.Sleep(20 * time.Millisecond)
}

func TestNativeSelectionChildCancellationAndStop(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	parent, dir, root := fixture(t, "1048576", "sleep", "60")
	child := addFixtureShell(t, root, parent.ID, "worker", t.TempDir(), "bash", "-c", `printf 'child log\n'; sleep 60`)
	childDir := filepath.Join(dir, "shells", child.ID)
	_, _ = tmux(child, "set-window-option", "-t", child.Pane, "mode-keys", "vi")
	client := terminalCLI(t, root, "attach", "--shell", "worker", parent.ID)
	eventually(t, func() bool { c, e := terminalClients(parent); return e == nil && len(c) == 1 })
	eventually(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(childDir, "output.bin"))
		return bytes.Contains(b, []byte("child log"))
	})
	selectNativeText(t, child, 0, 0, 4) // vi includes the final cell.
	_, _ = client.master.WriteString("\x02m")
	eventually(t, func() bool { return popupRunning(child) })
	_, _ = client.master.WriteString("\x03")
	eventually(t, func() bool { return !popupRunning(child) })
	eventually(t, func() bool {
		paths, _ := filepath.Glob(filepath.Join(captureRuntime(child), "mark-*"))
		return len(paths) == 0
	})
	if m, _ := readMarks(childDir, child); len(m) != 0 {
		t.Fatal("cancel saved a selection")
	}
	// The same highlight remains available; no second selection step.
	_, _ = client.master.WriteString("\x02m")
	eventually(t, func() bool { return popupRunning(child) })
	_, _ = client.master.WriteString("\r")
	eventually(t, func() bool {
		m, e := readMarks(childDir, child)
		return e == nil && len(m) == 1 && m[0].Selection != nil && m[0].Selection.Start == 0 && m[0].Selection.End == 5
	})
	_, _ = client.master.WriteString("\r")
	eventually(t, func() bool { return !popupRunning(child) })
	_, _ = client.master.WriteString("\x02m")
	eventually(t, func() bool { return popupRunning(child) })
	if _, err := cli(root, "stop", parent.ID); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(childDir, "events.jsonl"))
	_, _ = client.master.WriteString("late comment\r")
	time.Sleep(100 * time.Millisecond)
	_, _ = client.master.WriteString("\r")
	eventually(t, func() bool { return !popupRunning(child) })
	after, _ := os.ReadFile(filepath.Join(childDir, "events.jsonl"))
	if !bytes.Equal(before, after) {
		t.Fatal("native selection appended after stop")
	}
	if m, _ := readMarks(dir, parent); len(m) != 0 {
		t.Fatal("child selection marked main")
	}
}

func TestNativeSelectionBlocksUnmappedUntilExplicitRemoval(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "bash", "-c", `printf '\033[2J\033[Hunsupported screen\n'; sleep 60`)
	_, _ = tmux(s, "set-window-option", "-t", s.Pane, "mode-keys", "emacs")
	client := terminalCLI(t, root, "attach", s.ID)
	eventually(t, func() bool { c, e := terminalClients(s); return e == nil && len(c) == 1 })
	eventually(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
		return bytes.Contains(b, []byte("unsupported"))
	})
	selectNativeText(t, s, 0, 0, 11)
	_, _ = client.master.WriteString("\x02m")
	eventually(t, func() bool { return popupRunning(s) })
	_, _ = client.master.WriteString("comment must not replace selection\r")
	time.Sleep(100 * time.Millisecond)
	if m, _ := readMarks(dir, s); len(m) != 0 {
		t.Fatal("unmapped selection silently discarded")
	}
	if !popupRunning(s) {
		t.Fatal("unmapped popup closed without feedback")
	}
	_, _ = client.master.WriteString("\x12\r")
	eventually(t, func() bool {
		m, e := readMarks(dir, s)
		return e == nil && len(m) == 1 && m[0].Selection == nil && m[0].Text == "comment must not replace selection"
	})
	_, _ = client.master.WriteString("\r")
	eventually(t, func() bool { return !popupRunning(s) })
}

func TestNativeSelectionInteractiveBash(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	_, _ = tmux(s, "set-window-option", "-t", s.Pane, "mode-keys", "emacs")
	client := terminalCLI(t, root, "attach", s.ID)
	eventually(t, func() bool { c, e := terminalClients(s); return e == nil && len(c) == 1 })
	_, _ = client.master.WriteString("printf 'native-shell-log\\n'\n")
	row := -1
	eventually(t, func() bool {
		text, e := tmux(s, "capture-pane", "-p", "-S", "-", "-t", s.Pane)
		if e != nil {
			return false
		}
		for index, line := range strings.Split(text, "\n") {
			if line == "native-shell-log" {
				row = index
				return true
			}
		}
		return false
	})
	selectNativeText(t, s, row, 0, len("native-shell-log"))
	_, _ = client.master.WriteString("\x02m")
	eventually(t, func() bool { return popupRunning(s) })
	_, _ = client.master.WriteString("\r")
	eventually(t, func() bool { m, e := readMarks(dir, s); return e == nil && len(m) == 1 })
	m, _ := readMarks(dir, s)
	raw, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
	if m[0].Selection == nil || string(raw[m[0].Selection.Start:m[0].Selection.End]) != "native-shell-log" {
		t.Fatal("interactive command output mapped incorrectly")
	}
	_, _ = client.master.WriteString("\r")
	eventually(t, func() bool { return !popupRunning(s) })
}

func TestNativeSelectionWrappedUnicodeWithContinuedOutput(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	trigger := filepath.Join(t.TempDir(), "continue")
	line := strings.Repeat("x", 130) + " λ界 literal $(not-executed)"
	s, dir, root := fixture(t, "1048576", "bash", "-c", `printf 'header\n\033[32m%s\033[0m\n' "$1"; while ! test -e "$2"; do sleep .02; done; printf 'output after selection\n'; sleep 60`, "fixture", line, trigger)
	_, _ = tmux(s, "set-window-option", "-t", s.Pane, "mode-keys", "emacs")
	client := terminalCLI(t, root, "attach", s.ID)
	eventually(t, func() bool { c, e := terminalClients(s); return e == nil && len(c) == 1 })
	eventually(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
		return bytes.Contains(b, []byte("λ界"))
	})
	widthText, err := tmux(s, "display-message", "-p", "-t", s.Pane, "#{pane_width}")
	if err != nil {
		t.Fatal(err)
	}
	width, err := strconv.Atoi(widthText)
	if err != nil {
		t.Fatal(err)
	}
	x, y := 131%width, 1+131/width
	selectNativeText(t, s, y, x, x+3) // Three cursor steps: λ, 界, space.
	geometry := "#{selection_start_x}:#{selection_start_y}:#{selection_end_x}:#{selection_end_y}"
	beforeGeometry, _ := tmux(s, "display-message", "-p", "-t", s.Pane, geometry)
	if err := os.WriteFile(trigger, []byte("go"), 0600); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
		return bytes.Contains(b, []byte("output after selection"))
	})
	_, _ = client.master.WriteString("\x02m")
	eventually(t, func() bool { return popupRunning(s) })
	_, _ = client.master.WriteString("\r")
	eventually(t, func() bool { m, e := readMarks(dir, s); return e == nil && len(m) == 1 })
	m, _ := readMarks(dir, s)
	raw, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
	if m[0].Selection == nil || string(raw[m[0].Selection.Start:m[0].Selection.End]) != "λ界 " {
		t.Fatalf("wrapped Unicode mapped incorrectly: range=%+v raw=%q", m[0].Selection, raw[m[0].Selection.Start:m[0].Selection.End])
	}
	_, _ = client.master.WriteString("\r")
	eventually(t, func() bool { return !popupRunning(s) })
	afterGeometry, _ := tmux(s, "display-message", "-p", "-t", s.Pane, geometry)
	if afterGeometry != beforeGeometry {
		t.Fatalf("Unicode highlight changed: %s -> %s", beforeGeometry, afterGeometry)
	}
}

func TestNativeSelectionReadOnlyViewerCannotOpenPopup(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "bash", "-c", `printf 'readonly log\n'; sleep 60`)
	viewer := terminalCLI(t, root, "attach", "--read-only", s.ID)
	eventually(t, func() bool { c, e := terminalClients(s); return e == nil && len(c) == 1 && c[0].ReadOnly })
	eventually(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
		return bytes.Contains(b, []byte("readonly log"))
	})
	selectNativeText(t, s, 0, 0, 4)
	_, _ = viewer.master.WriteString("\x02m")
	time.Sleep(200 * time.Millisecond)
	if popupRunning(s) {
		t.Fatal("readonly viewer opened native selection popup")
	}
	paths, _ := filepath.Glob(filepath.Join(captureRuntime(s), "mark-*"))
	if len(paths) != 0 {
		t.Fatal("readonly viewer launched selection helper")
	}
	if m, _ := readMarks(dir, s); len(m) != 0 {
		t.Fatal("readonly viewer saved a selection")
	}
}

func TestNativeSelectionAfterAlternateScreenAndClear(t *testing.T) {
	before := []byte("history\r\nprompt> ")
	alternate := []byte("\x1b[?1049h\x1b[?1h\x1b=\x1b[H\x1b[Jeditor\x1b[20;5Hdraw\x1b[3M\x1b[?1049l\x1b[34h\x1b[?25h")
	raw := append(append(append([]byte{}, before...), alternate...), []byte("done\r\nservice log\r\nprompt> ")...)
	snapshot := []byte("history\nprompt> done\nservice log\nprompt> ")
	r, err := mapNativeSelection(raw, snapshot, []byte("service log"), 80, 0, 2)
	if err != nil || string(raw[r.Start:r.End]) != "service log" {
		t.Fatalf("post-alternate selection: %v", err)
	}
	r, err = mapNativeSelection(raw, snapshot, []byte("history"), 80, 0, 0)
	if err != nil || r.Start != 0 || r.End != 7 {
		t.Fatalf("restored primary history: %v", err)
	}
	if _, err = mapNativeSelection(raw, snapshot, []byte("prompt> done"), 80, 0, 1); err == nil {
		t.Fatal("range crossed discarded alternate output")
	}
	// A shell clear may preserve scrollback. Only the post-clear snapshot suffix
	// must match, and frozen copy-mode data remains valid as later output arrives.
	raw = append(raw, []byte("\x1b[H\x1b[Jnew log\r\nnext> ")...)
	snapshot = []byte("older scrollback\nnew log\nnext> ")
	r, err = mapNativeSelection(raw, snapshot, []byte("new log"), 80, 0, 1)
	if err != nil || string(raw[r.Start:r.End]) != "new log" {
		t.Fatalf("clear with history: %v", err)
	}
	original := *r
	raw = append(raw, []byte(strings.Repeat("future output\r\n", 30))...)
	r, err = mapNativeSelection(raw, snapshot, []byte("new log"), 80, 0, 1)
	if err != nil || *r != original {
		t.Fatalf("frozen clear snapshot moved: %v", err)
	}
}

func TestNativeSelectionScreenTransitionsRejectUnsafeRanges(t *testing.T) {
	cases := []struct {
		raw, snapshot, selection string
		x, y                     int
	}{
		{"shell\r\n\x1b[?1049hinside", "inside", "inside", 0, 0},
		{"\x1b[?1049ltext", "text", "text", 0, 0},
		{"\x1b[?1049h\x1bc\x1b[?1049ltext", "text", "text", 0, 0},
		{"same\r\n\x1b[H\x1b[2Jsame\r\n", "same\n", "same", 0, 0},
		{"\x1b[H\x1b[Jabc\rX", "history\nXbc", "Xbc", 0, 1},
		{"\x1b[12;7Htext", "text", "text", 0, 0},
	}
	for i, c := range cases {
		if _, err := mapNativeSelection([]byte(c.raw), []byte(c.snapshot), []byte(c.selection), 80, c.x, c.y); err == nil {
			t.Fatalf("unsafe case %d guessed", i)
		}
	}
	// Escape markers inside control strings must not restore the primary screen.
	raw := []byte("shell\r\n\x1b[?1049h\x1b]0;fake \x1b[?1049l\a\x1bPfake \x1b[?1049l\x1b\\draw\x1b[?1049lready\r\n")
	r, err := mapNativeSelection(raw, []byte("shell\nready\n"), []byte("ready"), 80, 0, 1)
	if err != nil || string(raw[r.Start:r.End]) != "ready" {
		t.Fatalf("string token parsing: %v", err)
	}
}

func TestNativeSelectionNonCellControlsAndTransitionBounds(t *testing.T) {
	raw := []byte("\x1b[?1h\x1b=\x1b[34h\x1b[5n\x1b[c\x1b[2 qhello\x1b>\x1b[?1l\r\n")
	r, err := mapNativeSelection(raw, []byte("hello\n"), []byte("hello"), 80, 0, 0)
	if err != nil || string(raw[r.Start:r.End]) != "hello" {
		t.Fatalf("non-cell controls: %v", err)
	}
	for _, raw := range []string{strings.Repeat("\x1b[H\x1b[J", 258) + "text", strings.Repeat("\x1b[?1049h\x1b[?1049l", 257) + "text"} {
		if _, err := mapNativeSelection([]byte(raw), []byte("text"), []byte("text"), 80, 0, 0); err == nil {
			t.Fatal("unbounded transitions")
		}
	}
}

func TestNativeSelectionPopupAfterScreenTransitions(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "bash", "-c", `printf 'before\n\033[?1049h\033[H\033[Jtemporary editor\033[12;7Hredraw\033[?1049l\033[34h\033[H\033[Jheader\nmark after editor\n'; sleep 60`)
	_, _ = tmux(s, "set-window-option", "-t", s.Pane, "mode-keys", "emacs")
	client := terminalCLI(t, root, "attach", s.ID)
	eventually(t, func() bool { c, e := terminalClients(s); return e == nil && len(c) == 1 })
	row := -1
	eventually(t, func() bool {
		data, e := tmux(s, "capture-pane", "-p", "-S", "-", "-t", s.Pane)
		if e != nil {
			return false
		}
		for i, line := range strings.Split(data, "\n") {
			if line == "mark after editor" {
				row = i
				return true
			}
		}
		return false
	})
	selectNativeText(t, s, row, 0, len("mark after editor"))
	_, _ = client.master.WriteString("\x02m")
	eventually(t, func() bool { return popupRunning(s) })
	_, _ = client.master.WriteString("\t\t\r")
	eventually(t, func() bool { m, e := readMarks(dir, s); return e == nil && len(m) == 1 })
	marks, _ := readMarks(dir, s)
	raw, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
	if marks[0].Kind != "expectation" || marks[0].Selection == nil || string(raw[marks[0].Selection.Start:marks[0].Selection.End]) != "mark after editor" {
		t.Fatal("post-TUI popup selected wrong source range")
	}
	_, _ = client.master.WriteString("\r")
	eventually(t, func() bool { return !popupRunning(s) })
}

func TestNativeSelectionBeforeClearInScrollback(t *testing.T) {
	raw := []byte("first run\r\ncrash\r\n$ \x1b[H\x1b[Jsecond run\r\n$ ")
	snapshot := []byte("first run\ncrash\n$ \nsecond run\n$ ")
	for _, c := range []struct {
		text string
		y    int
	}{{"first run", 0}, {"crash", 1}, {"second run", 3}} {
		r, err := mapNativeSelection(raw, snapshot, []byte(c.text), 80, 0, c.y)
		if err != nil || string(raw[r.Start:r.End]) != c.text {
			t.Fatalf("%q: %v", c.text, err)
		}
	}
	// Real copy-mode text drops trailing spaces, including the prompt's.
	r, err := mapNativeSelection(raw, []byte("first run\ncrash\n$\nsecond run\n$"), []byte("crash"), 80, 0, 1)
	if err != nil || string(raw[r.Start:r.End]) != "crash" {
		t.Fatalf("trimmed prompt: %v", err)
	}
	// tmux's history limit may trim only the oldest rows.
	r, err = mapNativeSelection(raw, []byte("crash\n$ \nsecond run\n$ "), []byte("crash"), 80, 0, 0)
	if err != nil || string(raw[r.Start:r.End]) != "crash" {
		t.Fatalf("trimmed history: %v", err)
	}
	// Identical runs on both sides of a clear resolve by their snapshot rows.
	raw = []byte("same\r\n$ \x1b[H\x1b[Jsame\r\n$ ")
	snapshot = []byte("same\n$ \nsame\n$ ")
	first, err := mapNativeSelection(raw, snapshot, []byte("same"), 80, 0, 0)
	if err != nil || first.Start != 0 {
		t.Fatalf("pre-clear duplicate: %+v %v", first, err)
	}
	second, err := mapNativeSelection(raw, snapshot, []byte("same"), 80, 0, 2)
	if err != nil || second.Start <= first.Start || string(raw[second.Start:second.End]) != "same" {
		t.Fatalf("post-clear duplicate: %+v %v", second, err)
	}
	// History that differs from the recording, or is not directly above the
	// next segment, must not be guessed.
	raw = []byte("first run\r\ncrash\r\n$ \x1b[H\x1b[Jsecond run\r\n$ ")
	for _, c := range []struct {
		snapshot, text string
		y              int
	}{
		{"first run\nCRASH\n$ \nsecond run\n$ ", "first run", 0},
		{"XX\ncrash\n$ \nsecond run\n$ ", "crash", 1},
		{"first run\ncrash\n$ \nextra\nsecond run\n$ ", "crash", 1},
	} {
		if r, err := mapNativeSelection(raw, []byte(c.snapshot), []byte(c.text), 80, 0, c.y); err == nil {
			t.Fatalf("guessed %q in %q: %+v", c.text, c.snapshot, r)
		}
	}
}

func TestNativeSelectionPopupBeforeClear(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "bash", "-c", `printf 'first run\nNode.js crashed here\n$ \033[H\033[Jsecond run\nready\n'; sleep 60`)
	_, _ = tmux(s, "set-window-option", "-t", s.Pane, "mode-keys", "emacs")
	client := terminalCLI(t, root, "attach", s.ID)
	eventually(t, func() bool { c, e := terminalClients(s); return e == nil && len(c) == 1 })
	row := -1
	eventually(t, func() bool {
		data, e := tmux(s, "capture-pane", "-p", "-S", "-", "-t", s.Pane)
		if e != nil {
			return false
		}
		for i, line := range strings.Split(data, "\n") {
			if line == "Node.js crashed here" {
				row = i
				return true
			}
		}
		return false
	})
	selectNativeText(t, s, row, 0, len("Node.js crashed here"))
	_, _ = client.master.WriteString("\x02m")
	eventually(t, func() bool { return popupRunning(s) })
	_, _ = client.master.WriteString("\t\t\r")
	eventually(t, func() bool { m, e := readMarks(dir, s); return e == nil && len(m) == 1 })
	marks, _ := readMarks(dir, s)
	raw, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
	if marks[0].Selection == nil || string(raw[marks[0].Selection.Start:marks[0].Selection.End]) != "Node.js crashed here" {
		t.Fatal("pre-clear popup selected wrong source range")
	}
	_, _ = client.master.WriteString("\r")
	eventually(t, func() bool { return !popupRunning(s) })
}

func TestNativeSelectionIgnoresTrailingSpacesLikeTmux(t *testing.T) {
	raw := []byte("{\r\n  key: 1, \r\n  other: 2\t\r\n}\r\n")
	snapshot := []byte("{\n  key: 1,\n  other: 2\n}\n")
	r, err := mapNativeSelection(raw, snapshot, []byte("other: 2"), 80, 2, 2)
	if err != nil || string(raw[r.Start:r.End]) != "other: 2" {
		t.Fatalf("trailing spaces/tab: %v", err)
	}
	r, err = mapNativeSelection(raw, snapshot, []byte("key: 1,\n  other"), 80, 2, 1)
	if err != nil || string(raw[r.Start:r.End]) != "key: 1, \r\n  other" {
		t.Fatalf("multi-line across trimmed spaces: %+v %v", r, err)
	}
}

func TestNativeSelectionSingleRowRectangle(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "bash", "-c", `printf 'alpha line\nserver ready on 3000\nomega\n'; sleep 60`)
	_, _ = tmux(s, "set-window-option", "-t", s.Pane, "mode-keys", "vi")
	client := terminalCLI(t, root, "attach", s.ID)
	eventually(t, func() bool { c, e := terminalClients(s); return e == nil && len(c) == 1 })
	eventually(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
		return bytes.Contains(b, []byte("omega"))
	})
	rectangle := func(row, start, end, rows int) {
		t.Helper()
		selectNativeText(t, s, row, start, end)
		if rows > 0 {
			if _, err := tmux(s, "send-keys", "-t", s.Pane, "-N", strconv.Itoa(rows), "-X", "cursor-down"); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := tmux(s, "send-keys", "-t", s.Pane, "-X", "rectangle-on"); err != nil {
			t.Fatal(err)
		}
		if out, _ := tmux(s, "display", "-p", "-t", s.Pane, "#{rectangle_toggle}"); strings.TrimSpace(out) != "1" {
			t.Fatalf("rectangle mode not enabled: %q", out)
		}
	}
	rectangle(1, 0, len("server ready")-1, 0) // vi selections include the cursor cell
	_, _ = client.master.WriteString("\x02m")
	eventually(t, func() bool { return popupRunning(s) })
	_, _ = client.master.WriteString("\t\t\r")
	eventually(t, func() bool { m, e := readMarks(dir, s); return e == nil && len(m) == 1 })
	marks, _ := readMarks(dir, s)
	raw, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
	if marks[0].Selection == nil || string(raw[marks[0].Selection.Start:marks[0].Selection.End]) != "server ready" {
		t.Fatalf("single-row rectangle saved wrong range: %+v", marks[0].Selection)
	}
	_, _ = client.master.WriteString("\r")
	eventually(t, func() bool { return !popupRunning(s) })
	// Spanning rows remains rejected: the popup must not save a range.
	rectangle(0, 0, 3, 1)
	_, _ = client.master.WriteString("\x02m")
	eventually(t, func() bool { return popupRunning(s) })
	_, _ = client.master.WriteString("must not save\r")
	time.Sleep(100 * time.Millisecond)
	if m, _ := readMarks(dir, s); len(m) != 1 || !popupRunning(s) {
		t.Fatal("multi-row rectangle was saved or popup closed")
	}
	_, _ = client.master.WriteString("\x1b")
	eventually(t, func() bool { return !popupRunning(s) })
}

func TestNativeSelectionMouseRectangleKeepsView(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "bash", "-c", `for i in $(seq -w 1 80); do printf 'line %s\n' "$i"; done; sleep 60`)
	_, _ = tmux(s, "set-window-option", "-t", s.Pane, "mode-keys", "vi")
	client := terminalCLI(t, root, "attach", s.ID)
	eventually(t, func() bool { c, e := terminalClients(s); return e == nil && len(c) == 1 })
	eventually(t, func() bool {
		b, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
		return bytes.Contains(b, []byte("line 80"))
	})
	if _, err := tmux(s, "copy-mode", "-t", s.Pane, ";", "send-keys", "-t", s.Pane, "-X", "rectangle-on", ";", "send-keys", "-t", s.Pane, "-X", "goto-line", "20"); err != nil {
		t.Fatal(err)
	}
	// A real mouse drag on screen row 10 in rectangle mode. tmux copies an empty
	// rectangle for this selection; Follow must use the equivalent linear text.
	_, _ = client.master.WriteString("\x1b[<0;1;10M")
	for x := 2; x <= 7; x++ {
		_, _ = client.master.WriteString(fmt.Sprintf("\x1b[<32;%d;10M", x))
		time.Sleep(15 * time.Millisecond)
	}
	_, _ = client.master.WriteString("\x1b[<0;7;10m")
	state := "#{selection_active} #{rectangle_toggle} #{selection_start_x},#{selection_start_y} #{selection_end_x},#{selection_end_y} #{scroll_position} #{copy_cursor_x},#{copy_cursor_y}"
	var before string
	eventually(t, func() bool {
		out, _ := tmux(s, "display", "-p", "-t", s.Pane, "#{selection_present} "+state)
		before = strings.TrimPrefix(strings.TrimSpace(out), "1 ")
		return strings.HasPrefix(strings.TrimSpace(out), "1 0 1 ")
	})
	var row int
	if _, err := fmt.Sscanf(strings.Fields(before)[2], "0,%d", &row); err != nil {
		t.Fatalf("selection state %q", before)
	}
	_, _ = client.master.WriteString("\x02m")
	eventually(t, func() bool { return popupRunning(s) })
	if after, _ := tmux(s, "display", "-p", "-t", s.Pane, state); strings.TrimSpace(after) != before {
		t.Fatalf("view or selection changed: before %q after %q", before, strings.TrimSpace(after))
	}
	_, _ = client.master.WriteString("\t\t\r")
	eventually(t, func() bool { m, e := readMarks(dir, s); return e == nil && len(m) == 1 })
	marks, _ := readMarks(dir, s)
	raw, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
	want := fmt.Sprintf("line %02d", row+1)
	if marks[0].Selection == nil || string(raw[marks[0].Selection.Start:marks[0].Selection.End]) != want {
		t.Fatalf("mouse rectangle saved %+v, want %q", marks[0].Selection, want)
	}
	_, _ = client.master.WriteString("\r")
	eventually(t, func() bool { return !popupRunning(s) })
}

func TestNativeSelectionThroughLineEditing(t *testing.T) {
	// Bash readline: delete characters mid-line (DCH), insert characters (ICH)
	// and insert mode (IRM) while editing a command before running it.
	raw := []byte("$ npm run claim:list\b\b\b\b\b\b\b\b\b\b\x1b[2P\x1b[3P\x1b[1@d\r\n" +
		"$ helo\b\x1b[1@l\r\n" +
		"$ wrld\b\b\b\x1b[4ho\x1b[4l\r\n" +
		"No active claims.\r\n")
	snapshot := []byte("$ npm run d:list\n$ hello\n$ world\nNo active claims.\n")
	for _, c := range []struct {
		text string
		y    int
		want string
	}{
		{"No active claims.", 3, "No active claims."},
		{"$ npm run", 0, "$ npm run"},
		{"$ he", 1, "$ he"},
		{"$ w", 2, "$ w"},
	} {
		r, err := mapNativeSelection(raw, snapshot, []byte(c.text), 80, 0, c.y)
		if err != nil || string(raw[r.Start:r.End]) != c.want {
			t.Fatalf("%q: %+v %v", c.text, r, err)
		}
	}
	// Edited cells that no longer form one ordered byte range stay refused.
	if _, err := mapNativeSelection(raw, snapshot, []byte("d:list"), 80, 10, 0); err == nil {
		t.Fatal("rewritten edit mapped to a guessed range")
	}
	// Deleting through half of a wide character cannot be represented.
	budget := 1024
	if _, err := projectNativeOutput([]byte("界x\b\b\b\x1b[1P"), &budget); err == nil {
		t.Fatal("split wide character accepted")
	}
}

// Long-running workers produce far more output than one screen line can hold.
// Only the current line is a cell buffer; history must not count against it.
func TestNativeSelectionLongLogOutput(t *testing.T) {
	var raw bytes.Buffer
	for i := range 20000 {
		fmt.Fprintf(&raw, "\x1b[32minfo\x1b[0m worker job %06d processed batch with a reasonably long log message\r\n", i)
	}
	raw.WriteString("Redis Client Connected\r\n")
	if raw.Len() <= nativeCellLimit {
		t.Fatalf("fixture too small: %d", raw.Len())
	}
	// tmux keeps only its history limit: the snapshot is the tail.
	lines := strings.Split(strings.TrimSuffix(strings.ReplaceAll(raw.String(), "\x1b[32m", ""), "\r\n"), "\r\n")
	tail := lines[len(lines)-50:]
	snapshot := strings.ReplaceAll(strings.Join(tail, "\n"), "\x1b[0m", "") + "\n"
	r, err := mapNativeSelection(raw.Bytes(), []byte(snapshot), []byte("Redis Client Connected"), 120, 0, len(tail)-1)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(raw.Bytes()[r.Start:r.End]); got != "Redis Client Connected" {
		t.Fatalf("mapped %q", got)
	}
}
