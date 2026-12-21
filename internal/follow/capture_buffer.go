package follow

import (
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

const captureQueueBytes = 8 << 20

var errCaptureBacklog = errors.New("capture backlog limit reached; subsequent output was not recorded")

// captureBuffer drains tmux independently of evidence writes. On overflow it
// closes the upstream socket and retains only the contiguous accepted prefix.
type captureBuffer struct {
	mu                sync.Mutex
	data              []byte
	start, used, peak int
	err               error
	idle              bool
	notify            chan struct{}
	conn              net.Conn
	done              chan struct{}
}

func newCaptureBuffer(conn net.Conn, capacity int, marker []byte, overflow func()) *captureBuffer {
	b := &captureBuffer{data: make([]byte, capacity), notify: make(chan struct{}, 1), conn: conn, done: make(chan struct{})}
	go b.pump(marker, overflow)
	return b
}

func (b *captureBuffer) wake() {
	select {
	case b.notify <- struct{}{}:
	default:
	}
}

func (b *captureBuffer) enqueue(p []byte) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.idle = false
	if len(p) > len(b.data)-b.used {
		b.err = errCaptureBacklog
		b.wake()
		return false
	}
	end := (b.start + b.used) % len(b.data)
	n := copy(b.data[end:], p)
	copy(b.data, p[n:])
	b.used += len(p)
	b.peak = max(b.peak, b.used)
	b.wake()
	return true
}

func (b *captureBuffer) pump(marker []byte, overflow func()) {
	defer close(b.done)
	defer b.conn.Close()
	filter := fenceFilter{marker: marker}
	buf := make([]byte, 32<<10)
	for {
		_ = b.conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
		n, err := b.conn.Read(buf)
		if n > 0 {
			pending := len(filter.pending)
			prefix, found := filter.push(buf[:n])
			if found {
				// Queue the fence itself for the consumer, but never bytes after it.
				n = len(prefix) + len(marker) - pending
			}
			if !b.enqueue(buf[:n]) {
				_ = b.conn.Close()
				overflow()
				return
			}
			if found {
				err = io.EOF
			}
		}
		if err != nil {
			b.mu.Lock()
			if timeout, ok := err.(net.Error); ok && timeout.Timeout() {
				b.idle = true
			} else {
				b.err = err
			}
			finished := b.err != nil
			b.wake()
			b.mu.Unlock()
			if finished {
				return
			}
		}
	}
}

func (b *captureBuffer) Read(p []byte) (int, error) {
	for {
		b.mu.Lock()
		if b.used > 0 {
			n := min(len(p), b.used, len(b.data)-b.start)
			copy(p, b.data[b.start:b.start+n])
			b.start = (b.start + n) % len(b.data)
			b.used -= n
			b.mu.Unlock()
			return n, nil
		}
		err := b.err
		if err == nil && b.idle {
			b.idle = false
			err = os.ErrDeadlineExceeded
		}
		b.mu.Unlock()
		if err != nil {
			return 0, err
		}
		<-b.notify
	}
}

// Require a fresh socket timeout after checking pane_dead. A timeout cached
// before that query cannot prove that bytes arriving during the query drained.
func (b *captureBuffer) discardIdle() { b.mu.Lock(); b.idle = false; b.mu.Unlock() }

func (b *captureBuffer) stats() (queued, peak, capacity int, overflow bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.used, b.peak, len(b.data), errors.Is(b.err, errCaptureBacklog)
}

func (b *captureBuffer) Close() { _ = b.conn.Close(); <-b.done }
