package follow

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// This mode exists only in the test executable. The production CLI has no
// environment-controlled delay or smaller-queue backdoor.
func pressureRecorderMain() {
	time.AfterFunc(20*time.Second, func() { os.Exit(91) })
	if len(os.Args) != 6 {
		os.Exit(92)
	}
	capacity, err := strconv.Atoi(os.Args[5])
	if err != nil {
		os.Exit(93)
	}
	dir, err := filepath.EvalSymlinks(os.Args[2])
	if err != nil {
		os.Exit(97)
	}
	var once sync.Once
	err = runRecorder(dir, os.Stdin, recorderOptions{queueBytes: capacity, beforeChunk: func() {
		once.Do(func() {
			if os.WriteFile(os.Args[3], nil, 0600) != nil {
				os.Exit(94)
			}
			deadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(os.Args[4]); err == nil {
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			os.Exit(95)
		})
	}})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(96)
	}
	os.Exit(0)
}

func touchPressure(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
}

// Replace only this freshly-created fixture's recorder while its producer is
// gated. Never signal or alter a user recording or shared tmux server.
func pressureFixture(t *testing.T, burst int) (Session, string, string, string, string, []byte) {
	t.Helper()
	control := t.TempDir()
	source := filepath.Join(control, "source")
	payload := bytes.Repeat([]byte("finite pressure\n"), burst/16)
	if err := os.WriteFile(source, payload, 0600); err != nil {
		t.Fatal(err)
	}
	script := `stty -opost -echo; while [ ! -f "$1/go" ]; do sleep .01; done; printf first; while [ ! -f "$1/burst" ]; do sleep .01; done; cat "$1/source"; touch "$1/produced"; read -r answer; printf '%s' "$answer" > "$1/answer"; sleep 20`
	s, dir, root := fixture(t, "2097152", "timeout", "20s", "bash", "-c", script, "pressure", control)
	old, err := request(s, "status", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(old.PID, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if _, err := tmux(s, "pipe-pane", "-t", s.Pane); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { _, err := request(s, "status", 100*time.Millisecond); return err != nil })
	for _, path := range []string{filepath.Join(dir, "output.bin"), filepath.Join(dir, "events.jsonl"), filepath.Join(captureRuntime(s), "recorder.sock")} {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(captureRuntime(s), "pressure-recorder")
	if err := os.Symlink(exe, helper); err != nil {
		t.Fatal(err)
	}
	release := filepath.Join(control, "release")
	t.Cleanup(func() {
		_ = os.WriteFile(release, nil, 0600)
		if t.Failed() {
			data, _ := os.ReadFile(filepath.Join(captureRuntime(s), "recorder.log"))
			t.Logf("helper log: %s", data)
		}
	})
	command := "exec " + shellQuote(helper) + " _pressure-recorder " + shellQuote(filepath.Join(captureRuntime(s), "evidence")) + " " + shellQuote(filepath.Join(control, "held")) + " " + shellQuote(release) + " 131072 2>>" + shellQuote(filepath.Join(captureRuntime(s), "recorder.log"))
	if _, err := tmux(s, "pipe-pane", "-t", s.Pane, command); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		r, err := request(s, "status", time.Second)
		return err == nil && r.State == "recording" && r.PID != old.PID
	})
	touchPressure(t, filepath.Join(control, "go"))
	eventually(t, func() bool { _, err := os.Stat(filepath.Join(control, "held")); return err == nil })
	return s, dir, root, control, release, append([]byte("first"), payload...)
}

func metadataPressure(s Session) controlResponse {
	conn, err := net.DialTimeout("unix", filepath.Join(captureRuntime(s), "recorder.sock"), time.Second)
	if err != nil {
		return controlResponse{Error: err.Error()}
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(7 * time.Second))
	_ = json.NewEncoder(conn).Encode(controlRequest{Action: "mark", Mark: &Mark{ID: "0123456789abcdef01234567", SessionID: recordingID(s), ShellID: s.ID, Kind: "note", Text: "pressure"}})
	var r controlResponse
	if err := json.NewDecoder(conn).Decode(&r); err != nil {
		r.Error = err.Error()
	}
	return r
}

func TestCapturePressureOverflow(t *testing.T) {
	s, dir, root, control, release, want := pressureFixture(t, 1<<20)
	peer := addFixtureShell(t, root, s.ID, "peer", t.TempDir(), "sleep", "20")
	responses := make(chan controlResponse, 8)
	for range 8 {
		go func() { responses <- metadataPressure(s) }()
	}
	// Four blocked writers must leave excess requests promptly rejected.
	for range 4 {
		select {
		case r := <-responses:
			if !strings.Contains(r.Error, "busy") {
				t.Fatalf("expected busy rejection: %+v", r)
			}
		case <-time.After(time.Second):
			t.Fatal("metadata admission did not stay bounded")
		}
	}
	touchPressure(t, filepath.Join(control, "burst"))
	var status controlResponse
	eventually(t, func() bool { status, _ = request(s, "status", time.Second); return status.State == "incomplete" })
	if status.QueueCapacity != 128<<10 || status.QueuePeak > status.QueueCapacity || status.QueueBytes > status.QueueCapacity || status.QueuePeak == 0 {
		t.Fatalf("queue: %+v", status)
	}
	if r, err := request(s, "stop", time.Second); err != nil || r.State != "incomplete" {
		t.Fatalf("stop blocked: %+v %v", r, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "final.json")); !os.IsNotExist(err) {
		t.Fatal("finalized while storage was held")
	}
	eventually(t, func() bool { _, err := os.Stat(filepath.Join(control, "produced")); return err == nil })
	if _, err := tmux(s, "send-keys", "-t", s.Pane, "still-alive", "Enter"); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { b, _ := os.ReadFile(filepath.Join(control, "answer")); return string(b) == "still-alive" })
	server, err := tmux(s, "display-message", "-p", "#{pid}")
	if err != nil {
		t.Fatal(err)
	}
	serverPID, _ := strconv.Atoi(server)
	for _, pid := range []int{status.PID, serverPID} {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "VmRSS:") {
				fields := strings.Fields(line)
				kib, _ := strconv.Atoi(fields[1])
				found = true
				t.Logf("owned PID %d RSS %d KiB; queue peak %d bytes", pid, kib, status.QueuePeak)
				if kib > 192<<10 {
					t.Fatalf("unexpected fixture memory: %s", line)
				}
			}
		}
		if !found {
			t.Fatal("missing RSS measurement")
		}
	}
	touchPressure(t, release)
	for range 4 {
		select {
		case r := <-responses:
			if r.Error == "" {
				t.Fatalf("pending mark accepted: %+v", r)
			}
		case <-time.After(time.Second):
			t.Fatal("pending metadata failed to return")
		}
	}
	finalized(t, dir)
	i, err := inspectSingle(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "output.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if i.Final.State != "incomplete" || i.Final.Boundary != nil || !strings.Contains(i.Final.Reason, "backlog") || i.Integrity != "verified" || len(got) == 0 || len(got) >= len(want) || !bytes.Equal(got, want[:len(got)]) {
		t.Fatalf("invalid retained prefix: %+v; %d bytes", i.Final, len(got))
	}
	if _, err := request(peer, "stop", 3*time.Second); err != nil {
		t.Fatal(err)
	}
	peerDir := filepath.Join(dir, "shells", peer.ID)
	if p := finalized(t, peerDir); p.Completeness != "verified" {
		t.Fatalf("peer affected: %+v", p)
	}
	before, _ := os.ReadFile(filepath.Join(dir, "final.json"))
	if _, err := cli(root, "stop", s.ID); err == nil {
		t.Fatal("incomplete aggregate stop succeeded")
	}
	after, _ := os.ReadFile(filepath.Join(dir, "final.json"))
	output, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
	if !bytes.Equal(before, after) || !bytes.Equal(got, output) {
		t.Fatal("stopped evidence changed")
	}
}

func TestCapturePressureRecoversBelowLimit(t *testing.T) {
	s, dir, _, control, release, want := pressureFixture(t, 32<<10)
	touchPressure(t, filepath.Join(control, "burst"))
	eventually(t, func() bool { _, err := os.Stat(filepath.Join(control, "produced")); return err == nil })
	stopped := make(chan controlResponse, 1)
	go func() {
		r, err := request(s, "stop", 5*time.Second)
		if err != nil {
			r.Error = err.Error()
		}
		stopped <- r
	}()
	eventually(t, func() bool { r, _ := request(s, "status", time.Second); return r.State == "stopping" })
	// Stop admission and fence delivery must not depend on the held writer lock.
	touchPressure(t, release)
	select {
	case r := <-stopped:
		if r.Error != "" {
			t.Fatalf("stop: %+v", r)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("stop never returned")
	}
	i := finalized(t, dir)
	got, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
	if i.Completeness != "verified" || !bytes.Equal(got, want) {
		t.Fatalf("recovered capture: %+v (%d/%d bytes)", i.Final, len(got), len(want))
	}
}

func TestCaptureBufferFenceAndOverflow(t *testing.T) {
	for _, split := range []int{0, 1, 7, len(fenceBytes("TEST")) - 1} {
		t.Run(strconv.Itoa(split), func(t *testing.T) {
			reader, writer := net.Pipe()
			marker := fenceBytes("TEST")
			overflow := make(chan struct{}, 1)
			b := newCaptureBuffer(reader, 128, marker, func() { overflow <- struct{}{} })
			defer b.Close()
			defer writer.Close()
			_ = writer.SetWriteDeadline(time.Now().Add(time.Second))
			if split > 0 {
				if _, err := writer.Write(append([]byte("before"), marker[:split]...)); err != nil {
					t.Fatal(err)
				}
			}
			payload := append(bytes.Clone(marker[split:]), bytes.Repeat([]byte("after"), 1000)...)
			if split == 0 {
				payload = append([]byte("before"), payload...)
			}
			if _, err := writer.Write(payload); err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(b)
			if err != nil || !bytes.Equal(got, append([]byte("before"), marker...)) {
				t.Fatalf("fence stream %q %v", got, err)
			}
			select {
			case <-overflow:
				t.Fatal("post-fence bytes caused overflow")
			default:
			}
		})
	}
	reader, writer := net.Pipe()
	overflow := make(chan struct{})
	b := newCaptureBuffer(reader, 16, fenceBytes("TEST"), func() { close(overflow) })
	defer b.Close()
	defer writer.Close()
	_ = writer.SetWriteDeadline(time.Now().Add(time.Second))
	for _, p := range []string{"0123456789", "abcdef"} {
		if _, err := writer.Write([]byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	first := make([]byte, 10)
	if n, err := io.ReadFull(b, first); n != 10 || err != nil {
		t.Fatal(n, err)
	}
	if _, err := writer.Write([]byte("GHIJKLMNO")); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("too much")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-overflow:
	case <-time.After(time.Second):
		t.Fatal("overflow not reported")
	}
	rest, err := io.ReadAll(b)
	if !errors.Is(err, errCaptureBacklog) || string(rest) != "abcdefGHIJKLMNO" {
		t.Fatalf("ring prefix %q %v", rest, err)
	}
}

func TestCaptureBufferIdleRequiresSocketObservation(t *testing.T) {
	reader, writer := net.Pipe()
	b := newCaptureBuffer(reader, 128, fenceBytes("TEST"), func() {})
	defer b.Close()
	defer writer.Close()
	buf := make([]byte, 128)
	if _, err := b.Read(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal(err)
	}
	b.discardIdle()
	_ = writer.SetWriteDeadline(time.Now().Add(time.Second))
	if _, err := writer.Write([]byte("after-idle")); err != nil {
		t.Fatal(err)
	}
	if n, err := b.Read(buf); err != nil || string(buf[:n]) != "after-idle" {
		t.Fatalf("lost bytes %q %v", buf[:n], err)
	}
}
