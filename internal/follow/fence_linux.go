package follow

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"syscall"
	"time"
)

const captureProtocol = "pty-fence-v1"

// Unknown OSC, with no newline or lowercase characters subject to OPOST mapping.
// This goes to terminal OUTPUT, never to shell input.
func fenceBytes(token string) []byte { return []byte("\x1b]999;FOLLOW;" + token + "\x07") }

type fenceFilter struct {
	marker, pending []byte
}

// Keep only a possible marker prefix between reads. Bytes after the marker are
// outside the recording interval. Call flush on exit/failure to retain a prefix.
func (f *fenceFilter) push(data []byte) ([]byte, bool) {
	data = append(f.pending, data...)
	if index := bytes.Index(data, f.marker); index >= 0 {
		f.pending = nil
		return data[:index], true
	}
	keep := min(len(data), len(f.marker)-1)
	for keep > 0 && !bytes.Equal(data[len(data)-keep:], f.marker[:keep]) {
		keep--
	}
	end := len(data) - keep
	f.pending = bytes.Clone(data[end:])
	return data[:end], false
}

var ttyPath = regexp.MustCompile(`^/dev/pts/[0-9]+$`)
var fenceToken = regexp.MustCompile(`^[0-9A-F]{24}$`)

func writeFence(s Session, marker []byte) error {
	status, err := tmux(s, "display-message", "-p", "-t", s.Pane, "#{pane_dead} #{pane_tty}")
	if err != nil {
		return err
	}
	fields := strings.Fields(status)
	if len(fields) != 2 || fields[0] != "0" || !ttyPath.MatchString(fields[1]) {
		return errors.New("pane has no live PTY for capture boundary")
	}
	fd, err := syscall.Open(fields[1], syscall.O_WRONLY|syscall.O_NOCTTY|syscall.O_NONBLOCK|syscall.O_CLOEXEC|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer syscall.Close(fd)
	// An open slave keeps this PTY allocated. Recheck before writing so an exit
	// and reused device path cannot send a marker to an unrelated terminal.
	check, err := tmux(s, "display-message", "-p", "-t", s.Pane, "#{pane_dead} #{pane_tty}")
	if err != nil {
		return err
	}
	if check != status {
		return errors.New("pane changed while opening capture boundary")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		n, err := syscall.Write(fd, marker)
		if n > 0 {
			if n != len(marker) {
				return fmt.Errorf("capture boundary: %w", io.ErrShortWrite)
			}
			return err
		}
		if err != syscall.EAGAIN && err != syscall.EINTR {
			return fmt.Errorf("write capture boundary: %w", err)
		}
		if time.Now().After(deadline) {
			return errors.New("capture boundary write timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
