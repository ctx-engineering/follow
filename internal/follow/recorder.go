package follow

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type controlRequest struct {
	Managed *managedRequest `json:"managed,omitempty"`
	Mark    *Mark           `json:"mark,omitempty"`
	Action  string          `json:"action"`
	Hook    *hookRequest    `json:"hook,omitempty"`
}
type controlResponse struct {
	Execution     *ManagedExecution `json:"execution,omitempty"`
	ManagedReady  bool              `json:"managed_ready,omitempty"`
	ManagedBusy   bool              `json:"managed_busy,omitempty"`
	QueueBytes    int               `json:"queue_bytes,omitempty"`
	QueuePeak     int               `json:"queue_peak,omitempty"`
	QueueCapacity int               `json:"queue_capacity,omitempty"`
	Mark          *MarkObservation  `json:"mark,omitempty"`
	State         string            `json:"state"`
	PID           int               `json:"pid,omitempty"`
	Error         string            `json:"error,omitempty"`
}

func request(s Session, action string, timeout time.Duration) (controlResponse, error) {
	var response controlResponse
	conn, err := net.DialTimeout("unix", filepath.Join(captureRuntime(s), "recorder.sock"), timeout)
	if err != nil {
		return response, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return response, err
	}
	if err := json.NewEncoder(conn).Encode(controlRequest{Action: action}); err != nil {
		return response, err
	}
	err = json.NewDecoder(io.LimitReader(conn, 8192)).Decode(&response)
	return response, err
}

type evidenceWriter struct {
	managed         managedRecorder
	admissionClosed atomic.Bool
	beforeChunk     func() // Internal fault-injection seam; nil in production.
	markBytes       int
	markIDs         map[string]bool
	markFailure     string
	mu              sync.Mutex
	output, events  *os.File
	seq, offset     int64
	commands        commandRecorder
}

func (w *evidenceWriter) event(event Event) error {
	event.Schema, event.Seq = schemaVersion, w.seq+1
	if event.Time.IsZero() {
		event.Time = now()
	}
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	position, err := w.events.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	if _, err := w.events.Write(append(data, '\n')); err != nil {
		// Retain a valid prefix if a write was partial. Failure to repair remains unfinalized.
		_ = w.events.Truncate(position)
		_, _ = w.events.Seek(position, io.SeekStart)
		return err
	}
	w.seq++
	return nil
}

func (w *evidenceWriter) chunk(data []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.beforeChunk != nil {
		w.beforeChunk()
	}
	n, err := w.output.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	if err == nil {
		err = w.event(Event{Kind: "output", Offset: w.offset, Length: n})
	}
	if err != nil {
		_ = w.output.Truncate(w.offset)
		_, _ = w.output.Seek(w.offset, io.SeekStart)
		return err
	}
	w.offset += int64(n)
	return nil
}

func (w *evidenceWriter) finalize(dir string, s Session, state, reason string, boundary *Boundary) error {
	w.admissionClosed.Store(true)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.commands.closed = true
	if boundary != nil {
		if err := w.event(Event{Kind: "capture-boundary", Boundary: boundary}); err != nil {
			return err
		}
	}
	if err := w.event(Event{Kind: "capture-ended", Reason: reason}); err != nil {
		return err
	}
	if err := w.output.Sync(); err != nil {
		return err
	}
	if err := w.events.Sync(); err != nil {
		return err
	}
	outHash, size, err := digest(filepath.Join(dir, "output.bin"))
	if err != nil {
		return err
	}
	eventHash, _, err := digest(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		return err
	}
	count, indexed, err := eventPrefix(filepath.Join(dir, "events.jsonl"))
	if err != nil || size != w.offset || indexed != size || count != w.seq {
		return errors.New("cannot finalize inconsistent evidence")
	}
	return atomicJSON(filepath.Join(dir, "final.json"), Final{
		Schema: schemaVersion, SessionID: s.ID, State: state, Reason: reason, Ended: now(),
		Bytes: w.offset, Events: w.seq, OutputSHA256: outHash, EventsSHA256: eventHash,
		Boundary:     boundary,
		CommandError: w.commands.failure,
		MarkError:    w.markFailure,
	})
}

// RunRecorder is launched by tmux pipe-pane. Its stdin is terminal output, never keyboard input.
func RunRecorder(dir string, input *os.File) error {
	return runRecorder(dir, input, recorderOptions{})
}

type recorderOptions struct {
	queueBytes  int
	beforeChunk func()
}

func runRecorder(dir string, input *os.File, options recorderOptions) error {
	// pipe-pane supplies a Unix socket. Deadlines allow detecting a retained dead
	// pane, whose socket tmux intentionally leaves open after draining its queue.
	capture, err := net.FileConn(input)
	if err != nil {
		return fmt.Errorf("open capture socket: %w", err)
	}
	defer capture.Close()
	s, err := loadSession(dir)
	if err != nil {
		return err
	}
	unlock, err := recorderLock(dir, true)
	if err != nil {
		return fmt.Errorf("recorder ownership: %w", err)
	}
	defer unlock()
	token, err := newID()
	if err != nil {
		return err
	}
	token = strings.ToUpper(token)
	filter := fenceFilter{marker: fenceBytes(token)}
	output, err := os.OpenFile(filepath.Join(dir, "output.bin"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer output.Close()
	events, err := os.OpenFile(filepath.Join(dir, "events.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer events.Close()
	w := evidenceWriter{output: output, events: events, beforeChunk: options.beforeChunk}
	if err := w.event(Event{Kind: "capture-started"}); err != nil {
		return err
	}
	if err := events.Sync(); err != nil {
		return err
	}
	listener, err := net.Listen("unix", filepath.Join(captureRuntime(s), "recorder.sock"))
	if err != nil {
		return err
	}
	defer listener.Close()
	if err := os.Chmod(filepath.Join(captureRuntime(s), "recorder.sock"), 0600); err != nil {
		return err
	}
	var mu sync.Mutex
	result := controlResponse{State: "recording", PID: os.Getpid()}
	var stopDeadline time.Time
	var closeOnce sync.Once
	closePipe := func() {
		closeOnce.Do(func() { _, _ = tmux(s, "pipe-pane", "-t", s.Pane) })
	}
	if options.queueBytes <= 0 {
		options.queueBytes = captureQueueBytes
	}
	captureFailed := make(chan struct{})
	backlog := newCaptureBuffer(capture, options.queueBytes, filter.marker, func() {
		w.admissionClosed.Store(true)
		mu.Lock()
		result.State, result.Error = "incomplete", errCaptureBacklog.Error()
		mu.Unlock()
		close(captureFailed)
		closePipe()
		_, _ = tmux(s, "set-option", "-w", "-t", s.Pane, "@follow_state", "incomplete")
	})
	defer backlog.Close()
	var fenceOnce sync.Once
	fenceFailure := make(chan error, 1)
	done, accepted := make(chan struct{}), make(chan struct{})
	var clients sync.WaitGroup
	connections := make(chan struct{}, 32)
	mutations := make(chan struct{}, 4)
	go func() {
		defer close(accepted)
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			select {
			case connections <- struct{}{}:
			default:
				_ = conn.Close()
				continue
			}
			clients.Add(1)
			go func() {
				defer clients.Done()
				defer func() { <-connections }()
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
				var req controlRequest
				if json.NewDecoder(io.LimitReader(conn, 128<<10)).Decode(&req) != nil {
					return
				}
				if req.Action == "mark" || req.Action == "hook" || req.Action == "managed-exec" || req.Action == "managed-return" {
					if w.admissionClosed.Load() {
						_ = json.NewEncoder(conn).Encode(controlResponse{State: "stopped", Error: "recording is stopping or stopped; metadata rejected"})
						return
					}
					select {
					case mutations <- struct{}{}:
						defer func() { <-mutations }()
					default:
						_ = json.NewEncoder(conn).Encode(controlResponse{Error: "recorder metadata busy; request rejected"})
						return
					}
				}
				switch req.Action {
				case "managed-exec":
					_ = json.NewEncoder(conn).Encode(w.submitManaged(s, req.Managed))
					return
				case "managed-next":
					_ = json.NewEncoder(conn).Encode(w.takeManaged(s, req.Managed))
					return
				case "managed-return":
					_ = json.NewEncoder(conn).Encode(w.finishManaged(s, req.Managed))
					return
				case "managed-result":
					_ = json.NewEncoder(conn).Encode(w.queryManaged(s, req.Managed))
					return
				case "mark":
					response := w.recordMark(s, req.Mark)
					_ = json.NewEncoder(conn).Encode(response)
					return
				case "hook":
					response := w.recordHook(s, req.Hook)
					_ = json.NewEncoder(conn).Encode(response)
					return
				case "status":
				case "stop":
					w.admissionClosed.Store(true)
					mu.Lock()
					if result.State == "recording" {
						result.State = "stopping"
						stopDeadline = time.Now().Add(10 * time.Second)
					}
					failed := result.State == "incomplete"
					mu.Unlock()
					if failed {
						break
					}
					fenceOnce.Do(func() {
						if err := writeFence(s, filter.marker); err != nil && !paneExited(s) {
							fenceFailure <- err
							closePipe()
							_ = capture.Close()
						}
					})
					select {
					case <-done:
					case <-captureFailed:
					case <-time.After(12 * time.Second):
						_ = json.NewEncoder(conn).Encode(controlResponse{State: "stopping", Error: "capture drain timed out; finalization is not confirmed"})
						return
					}
				default:
					_ = json.NewEncoder(conn).Encode(controlResponse{Error: "unknown control action"})
					return
				}
				mu.Lock()
				response := result
				mu.Unlock()
				response.QueueBytes, response.QueuePeak, response.QueueCapacity, _ = backlog.stats()
				_ = json.NewEncoder(conn).Encode(response)
			}()
		}
	}()

	// Graceful signal interruption is distinct from an explicit recording stop.
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer signal.Stop(signals)
	interrupted := make(chan struct{})
	go func() {
		select {
		case <-signals:
			close(interrupted)
			closePipe()
			_ = capture.Close()
		case <-done:
		}
	}()

	state, reason := "incomplete", "capture pipe closed before a confirmed shell exit or recording stop"
	var boundary *Boundary
	buffer := make([]byte, 32<<10)
	exitedConfirmed := false
	flushPending := true
	retain := func(data []byte) bool {
		keep := min(int64(len(data)), max(int64(0), s.MaxBytes-w.offset))
		if keep > 0 {
			if err := w.chunk(data[:keep]); err != nil {
				reason = "evidence write failed: " + err.Error()
				return false
			}
		}
		if keep < int64(len(data)) {
			reason = "recording byte limit reached; subsequent output was not recorded"
			return false
		}
		return true
	}
	for {
		mu.Lock()
		deadline := stopDeadline
		mu.Unlock()
		if !deadline.IsZero() && time.Now().After(deadline) {
			reason = "capture boundary was not received before the stop deadline"
			closePipe()
			break
		}
		n, readErr := backlog.Read(buffer)
		if n > 0 {
			data, found := filter.push(buffer[:n])
			if !retain(data) {
				flushPending = false
				closePipe()
				break
			}
			if found {
				state, reason = "stopped", "all terminal output preceding the stop boundary was recorded"
				boundary = &Boundary{Method: "pty-output-fence-v1", Offset: w.offset, Token: token}
				closePipe()
				break
			}
		}
		if readErr != nil {
			if timeout, ok := readErr.(net.Error); ok && timeout.Timeout() {
				// pane_dead is only set after tmux has drained its pipe output
				// queue and closed the PTY. A read timeout then exhausts our side.
				if exitedConfirmed {
					state, reason = "exited", "shell exited and capture drained"
					break
				}
				// Read again after confirmation: bytes may have arrived between
				// the timeout and the tmux status query.
				exitedConfirmed = paneExited(s)
				backlog.discardIdle()
				continue
			}
			select {
			case <-interrupted:
				reason = "recorder interrupted by signal"
			default:
				if readErr != io.EOF {
					reason = "capture read failed: " + readErr.Error()
				}
			}
			break
		}
	}
	if boundary == nil && flushPending && len(filter.pending) > 0 {
		if !retain(filter.pending) {
			state = "incomplete"
		}
	}
	select {
	case err := <-fenceFailure:
		state, reason, boundary = "incomplete", "capture boundary failed: "+err.Error(), nil
	default:
	}
	backlog.Close()
	if _, _, _, overflow := backlog.stats(); overflow {
		state, reason, boundary = "incomplete", errCaptureBacklog.Error(), nil
	}
	if state == "exited" {
		boundary = &Boundary{Method: "tmux-pane-exit-drain-v1", Offset: w.offset}
	}
	finalErr := w.finalize(dir, s, state, reason, boundary)
	if s.MultiShell || s.ParentID != "" {
		_, _ = tmux(s, "set-option", "-w", "-t", s.Pane, "@follow_state", state)
	} else {
		_, _ = tmux(s, "set-option", "-t", "follow", "status-left", " follow: "+state+" ")
	}
	mu.Lock()
	result.State = state
	if finalErr != nil {
		result.State, result.Error = "interrupted", "evidence finalization failed: "+finalErr.Error()
	} else if state == "incomplete" {
		result.Error = reason
	}
	mu.Unlock()
	close(done)
	_ = listener.Close()
	<-accepted
	clients.Wait()
	if finalErr != nil {
		return fmt.Errorf("finalize recording: %w", finalErr)
	}
	return nil
}
