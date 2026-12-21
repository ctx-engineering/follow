package follow

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"
	"unsafe"
)

// This terminal belongs to the popup, never to the recorded workload.
type markTerminal struct {
	file   *os.File
	reader *bufio.Reader
	out    io.Writer
}

func openMarkTerminal(file *os.File, out io.Writer) (*markTerminal, func(), error) {
	var saved syscall.Termios
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, file.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&saved))); e != 0 {
		return nil, nil, e
	}
	raw := saved
	raw.Iflag &^= syscall.IXON | syscall.ICRNL | syscall.INLCR | syscall.IGNCR
	raw.Lflag &^= syscall.ECHO | syscall.ICANON | syscall.ISIG | syscall.IEXTEN
	raw.Cc[syscall.VMIN], raw.Cc[syscall.VTIME] = 1, 0
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, file.Fd(), syscall.TCSETS, uintptr(unsafe.Pointer(&raw))); e != 0 {
		return nil, nil, e
	}
	fmt.Fprint(out, "\x1b[?2004h\x1b[?25l")
	restore := func() {
		fmt.Fprint(out, "\x1b[0m\x1b[?2004l\x1b[?25h")
		_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, file.Fd(), syscall.TCSETS, uintptr(unsafe.Pointer(&saved)))
	}
	return &markTerminal{file, bufio.NewReader(file), out}, restore, nil
}

func (t *markTerminal) size() (int, int) {
	size := [4]uint16{}
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, t.file.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&size)))
	return max(20, int(size[1])), max(8, int(size[0]))
}

func (t *markTerminal) key() (string, error) {
	r, _, err := t.reader.ReadRune()
	if err != nil {
		return "", err
	}
	if r != 27 {
		return string(r), nil
	}
	// A bare Escape cancels; do not block waiting for a CSI suffix forever.
	suffix := ""
	for len(suffix) < 16 {
		if t.reader.Buffered() == 0 {
			fd := int(t.file.Fd())
			var set syscall.FdSet
			if fd >= len(set.Bits)*64 {
				return "\x1b", nil
			}
			set.Bits[fd/64] |= 1 << uint(fd%64)
			timeout := syscall.Timeval{Usec: 100000}
			n, e := syscall.Select(fd+1, &set, nil, nil, &timeout)
			if e != nil || n == 0 {
				break
			}
		}
		b, e := t.reader.ReadByte()
		if e != nil {
			return "", e
		}
		suffix += string(b)
		if len(suffix) == 1 && b != '[' && b != 'O' {
			break
		}
		if len(suffix) > 1 && ((b >= 'A' && b <= 'Z') || b == '~') {
			break
		}
	}
	if suffix == "" {
		return "\x1b", nil
	}
	return "\x1b" + suffix, nil
}

// Bracketed paste is text, never popup shortcuts or an implicit save.
func (t *markTerminal) paste() (string, bool, error) {
	var data []byte
	tail := ""
	over := false
	for {
		b, err := t.reader.ReadByte()
		if err != nil {
			return "", false, err
		}
		tail += string(b)
		if strings.HasSuffix(tail, "\x1b[201~") {
			break
		}
		if len(tail) > 6 {
			if len(data) < popupMarkLimit+1 {
				data = append(data, tail[0])
			} else {
				over = true
			}
			tail = tail[1:]
		}
	}
	tail = strings.TrimSuffix(tail, "\x1b[201~")
	data = append(data, tail...)
	return string(data), over || len(data) > popupMarkLimit, nil
}

func (t *markTerminal) screen(lines []string) {
	width, height := t.size()
	var b strings.Builder
	// Overwrite in place (erase each line's tail, then below) so periodic
	// redraws such as the live shell view do not flicker.
	b.WriteString("\x1b[H")
	for i, line := range lines {
		if i >= height-1 {
			break
		}
		// Callers provide only escaped text (selection rendering has its own path).
		b.WriteString(viewLine(line, width-1))
		b.WriteString("\x1b[K\r\n")
	}
	b.WriteString("\x1b[J")
	fmt.Fprint(t.out, b.String())
}

func markPrompt(path, draftPath string, stdin *os.File, stdout io.Writer) error {
	if !isTerminal(stdin) {
		return errors.New("mark popup requires a terminal")
	}
	dir, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	s, err := loadSession(dir)
	if err != nil {
		return err
	}
	term, restore, err := openMarkTerminal(stdin, stdout)
	if err != nil {
		return err
	}
	defer restore()
	kinds := markKinds
	kind := 0
	if s.Managed {
		kind = len(kinds) - 1 // in an agent's shell, a mark is usually a comment to it
	}
	text, status := "", ""
	overflow := false
	var draftState nativeMarkDraft
	if draftPath != "" {
		if err := readJSON(draftPath, &draftState); err != nil {
			return err
		}
	}
	selection := draftState.Selection
	status = strconv.QuoteToASCII(draftState.Error)
	if draftState.Error == "" {
		status = ""
	}
	for {
		selected := "Output: no terminal selection"
		if selection != nil {
			selected = fmt.Sprintf("Output: bytes [%d, %d) (%d bytes)", selection.Start, selection.End, selection.End-selection.Start)
		}
		width, _ := term.size()
		draft := strconv.QuoteToASCII(text)
		if len(draft) > width-1 {
			draft = "..." + draft[len(draft)-(width-4):]
		}
		preview := ""
		if draftState.Error != "" {
			selected = "Output: terminal selection could not be attached"
			preview = strconv.QuoteToASCII(draftState.Error)
		}
		if selection != nil {
			marks := []MarkObservation{{Mark: Mark{Selection: selection}}}
			if err := resolveMarkSelections(marks, dir); err == nil {
				preview = strconv.QuoteToASCII(marks[0].SelectedOutput)
			}
		}
		term.screen([]string{"Follow mark | shell " + strconv.QuoteToASCII(s.ShellName), "Type: " + strings.ToUpper(kinds[kind]) + "   Tab: note / action / expectation / comment (to the agent)", selected, preview, "Ctrl-r: remove attached selection", "Comment (optional with output; max 1024 bytes):", draft, "Enter: save | Esc / Ctrl-c: cancel", status})
		key, e := term.key()
		if e != nil {
			return nil
		}
		switch key {
		case "\x03", "\x1b":
			return nil
		case "\t":
			kind = (kind + 1) % len(kinds)
		case "\x12":
			selection = nil
			draftState.Error = ""
			status = "Output selection removed."
		case "\x7f", "\b":
			if len(text) > 0 {
				_, size := utf8.DecodeLastRuneInString(text)
				text = text[:len(text)-size]
			}
		case "\r", "\n":
			if draftState.Error != "" {
				status = "Cancel or press Ctrl-r to remove the unmapped selection."
				continue
			}
			if !overflow && strings.TrimSpace(text) == "" && selection == nil {
				return nil
			}
			var receipt MarkObservation
			if overflow {
				err = errors.New("popup comment exceeds 1024 bytes; use follow mark for longer comments")
			} else {
				receipt, err = submitSelectedMark(dir, s, kinds[kind], text, "popup", selection)
			}
			result := "Saved " + kinds[kind] + " mark " + receipt.ID + "."
			if err != nil {
				result = "Mark not confirmed: " + strconv.QuoteToASCII(err.Error())
			}
			var lines []string
			width, _ := term.size()
			for len(result) > width-1 {
				lines = append(lines, result[:width-1])
				result = result[width-1:]
			}
			lines = append(lines, result, "Press Enter to close.")
			term.screen(lines)
			for {
				k, e := term.key()
				if e != nil || k == "\r" || k == "\n" || k == "\x03" || k == "\x1b" {
					return nil
				}
			}
		case "\x1b[200~":
			pasted, tooLong, e := term.paste()
			if e != nil {
				return nil
			}
			if tooLong || len(text)+len(pasted) > popupMarkLimit {
				overflow = true
				status = "Comment too long; it will not be saved."
			} else {
				text += pasted
			}
		default:
			if len(key) > 0 && key[0] >= 32 && !strings.HasPrefix(key, "\x1b") {
				if len(text)+len(key) > popupMarkLimit {
					overflow = true
					status = "Comment too long; it will not be saved."
				} else {
					text += key
				}
			}
		}
	}
}
