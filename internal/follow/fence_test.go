package follow

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestFenceEverySplitAndFalsePrefixes(t *testing.T) {
	marker := fenceBytes("0123456789ABCDEF01234567")
	prefix := append([]byte{0, 255, 10, 13}, []byte("\x1b]999;FOLLOW;wrong\x07\x1b]999;")...)
	stream := append(bytes.Clone(prefix), marker...)
	stream = append(stream, []byte("outside")...)
	for split := 0; split <= len(stream); split++ {
		f := fenceFilter{marker: marker}
		out, found := f.push(stream[:split])
		out = bytes.Clone(out)
		if !found {
			tail, yes := f.push(stream[split:])
			out = append(out, tail...)
			found = yes
		}
		if !found || !bytes.Equal(out, prefix) {
			t.Fatalf("split %d: %q %v", split, out, found)
		}
	}
	f := fenceFilter{marker: marker}
	var out []byte
	for _, b := range append(bytes.Clone(prefix), marker...) {
		chunk, _ := f.push([]byte{b})
		out = append(out, chunk...)
	}
	if !bytes.Equal(out, prefix) {
		t.Fatal("single-byte reads changed output")
	}
}

func TestQueuedOutputBeforeStopIsComplete(t *testing.T) {
	for _, natural := range []bool{false, true} {
		name := "stop"
		if natural {
			name = "natural-exit"
		}
		t.Run(name, func(t *testing.T) {
			work := t.TempDir()
			source := filepath.Join(work, "source")
			goFile := filepath.Join(work, "go")
			doneFile := filepath.Join(work, "done")
			pattern := append([]byte{0, 255, 13, 10}, []byte("\\\x1b]999;FOLLOW;NOT-A-FENCE\x07")...)
			want := bytes.Repeat(pattern, 160000)
			if err := os.WriteFile(source, want, 0600); err != nil {
				t.Fatal(err)
			}
			script := `stty -opost; while [ ! -f "$1" ]; do sleep .01; done; cat "$2"; touch "$3"; `
			if !natural {
				script += `sleep 60`
			}
			s, dir, root := fixture(t, "16777216", "bash", "-c", script, "fixture", goFile, source, doneFile)
			status, err := request(s, "status", time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(status.PID, syscall.SIGSTOP); err != nil {
				t.Fatal(err)
			}
			defer syscall.Kill(status.PID, syscall.SIGCONT)
			if err := os.WriteFile(goFile, nil, 0600); err != nil {
				t.Fatal(err)
			}
			eventually(t, func() bool { _, err := os.Stat(doneFile); return err == nil })
			info, err := os.Stat(filepath.Join(dir, "output.bin"))
			if err != nil {
				t.Fatal(err)
			}
			if info.Size() != 0 {
				t.Fatalf("recorder was not paused: %d bytes", info.Size())
			}
			if err := syscall.Kill(status.PID, syscall.SIGCONT); err != nil {
				t.Fatal(err)
			}
			if !natural {
				if data, err := cli(root, "stop", s.ID); err != nil {
					t.Fatalf("stop %s: %v", data, err)
				}
			}
			i := finalized(t, dir)
			got, err := os.ReadFile(filepath.Join(dir, "output.bin"))
			if err != nil {
				t.Fatal(err)
			}
			if i.Completeness != "verified" || !bytes.Equal(got, want) {
				t.Fatalf("queued bytes: got %d want %d, state %s, completeness %s", len(got), len(want), i.State, i.Completeness)
			}
		})
	}
}

func TestStopDuringContinuousOutput(t *testing.T) {
	pattern := []byte("0123456789ABCDEF")
	s, dir, root := fixture(t, "33554432", "bash", "-c", `stty -opost; for ((i=0; i<131072; i++)); do printf '0123456789ABCDEF'; done; sleep 60`)
	eventually(t, func() bool {
		info, err := os.Stat(filepath.Join(dir, "output.bin"))
		return err == nil && info.Size() > 65536
	})
	if data, err := cli(root, "stop", s.ID); err != nil {
		t.Fatalf("stop: %s %v", data, err)
	}
	i := finalized(t, dir)
	got, err := os.ReadFile(filepath.Join(dir, "output.bin"))
	if err != nil {
		t.Fatal(err)
	}
	want := bytes.Repeat(pattern, (len(got)+len(pattern)-1)/len(pattern))[:len(got)]
	if i.Completeness != "verified" || !bytes.Equal(got, want) {
		t.Fatalf("invalid stream prefix: %s, %d bytes", i.Completeness, len(got))
	}
	if paneExited(s) {
		t.Fatal("stop killed producer")
	}
}

func TestBlockedTTYCannotClaimCompleteStop(t *testing.T) {
	s, dir, root := fixture(t, "1048576", "sleep", "60")
	tty, err := tmux(s, "display-message", "-p", "-t", s.Pane, "#{pane_tty}")
	if err != nil {
		t.Fatal(err)
	}
	fd, err := syscall.Open(tty, syscall.O_WRONLY|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fd)
	const tcxonc = 0x540A // Linux asm-generic/ioctls.h; TCOOFF=0, TCOON=1.
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), tcxonc, 0)
	if errno != 0 {
		t.Fatal(errno)
	}
	defer syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), tcxonc, 1)
	if data, err := cli(root, "stop", s.ID); err == nil {
		t.Fatalf("blocked stop succeeded: %s", data)
	}
	i := finalized(t, dir)
	if i.State != "incomplete" || i.Completeness != "incomplete" || i.Final.Boundary != nil {
		t.Fatalf("false proof: %+v", i)
	}
}

func TestFenceDoesNotBecomeShellInputOrVisibleText(t *testing.T) {
	answer := filepath.Join(t.TempDir(), "answer")
	s, dir, root := fixture(t, "1048576", "bash", "-c", `stty olcuc; printf READY; IFS= read -r line; printf '%s' "$line" > "$1"; sleep 60`, "fixture", answer)
	eventually(t, func() bool {
		data, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
		return bytes.Equal(data, []byte("READY"))
	})
	if data, err := cli(root, "stop", s.ID); err != nil {
		t.Fatalf("stop: %s %v", data, err)
	}
	i := finalized(t, dir)
	if i.Completeness != "verified" || i.OutputTail != "READY" {
		t.Fatalf("bad terminal capture: %+v", i)
	}
	if _, err := os.Stat(answer); !os.IsNotExist(err) {
		t.Fatal("fence reached shell input")
	}
	screen, err := tmux(s, "capture-pane", "-p", "-t", s.Pane)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(screen, "FOLLOW") || strings.Contains(screen, i.Final.Boundary.Token) {
		t.Fatal("fence appeared as visible text")
	}
	if _, err := tmux(s, "send-keys", "-t", s.Pane, "-l", "actual-input"); err != nil {
		t.Fatal(err)
	}
	if _, err := tmux(s, "send-keys", "-t", s.Pane, "Enter"); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { b, _ := os.ReadFile(answer); return string(b) == "actual-input" })
}

func TestFenceAtExactOutputLimit(t *testing.T) {
	s, dir, root := fixture(t, "16", "bash", "-c", `printf '0123456789ABCDEF'; sleep 60`)
	eventually(t, func() bool { b, _ := os.ReadFile(filepath.Join(dir, "output.bin")); return len(b) == 16 })
	if data, err := cli(root, "stop", s.ID); err != nil {
		t.Fatalf("stop: %s %v", data, err)
	}
	i := finalized(t, dir)
	if i.Completeness != "verified" || i.OutputTail != "0123456789ABCDEF" {
		t.Fatalf("fence counted against output limit: %+v", i)
	}
}

func TestBoundaryProofValidationAndLegacy(t *testing.T) {
	s, dir, root := fixture(t, "1048576", "bash", "-c", `printf 'retained'; sleep 60`)
	if data, err := cli(root, "stop", s.ID); err != nil {
		t.Fatalf("stop %s %v", data, err)
	}
	i := finalized(t, dir)
	if i.Completeness != "verified" || i.Final.Boundary == nil {
		t.Fatalf("missing proof: %+v", i)
	}
	original := *i.Final
	t.Run("mismatched-offset", func(t *testing.T) {
		bad := original
		proof := *bad.Boundary
		proof.Offset++
		bad.Boundary = &proof
		if err := atomicJSON(filepath.Join(dir, "final.json"), bad); err != nil {
			t.Fatal(err)
		}
		got, err := Inspect(dir, false)
		if err != nil || got.State != "corrupt" || got.Completeness != "failed" {
			t.Fatalf("accepted wrong offset: %+v %v", got, err)
		}
	})
	t.Run("missing-proof", func(t *testing.T) {
		bad := original
		bad.Boundary = nil
		if err := atomicJSON(filepath.Join(dir, "final.json"), bad); err != nil {
			t.Fatal(err)
		}
		got, err := Inspect(dir, false)
		if err != nil || got.State != "corrupt" {
			t.Fatalf("accepted missing proof: %+v %v", got, err)
		}
	})
	t.Run("legacy", func(t *testing.T) {
		// Reconstruct the original schema-1 layout, with matching hashes but no
		// boundary event or protocol. Upgrading inspection must not upgrade proof.
		s.CaptureProtocol = ""
		s.MultiShell = false
		s.Schema = 1
		s.MarkKey = ""
		s.RepositoryProtocol, s.InitialRepository = "", nil
		if err := atomicJSON(filepath.Join(dir, "session.json"), s); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		var rebuilt []byte
		var seq int64
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			var event Event
			if err := json.Unmarshal([]byte(line), &event); err != nil {
				t.Fatal(err)
			}
			if event.Kind == "capture-boundary" {
				continue
			}
			seq++
			event.Seq = seq
			b, _ := json.Marshal(event)
			rebuilt = append(rebuilt, append(b, '\n')...)
		}
		if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), rebuilt, 0600); err != nil {
			t.Fatal(err)
		}
		legacy := original
		legacy.Boundary = nil
		legacy.Events = seq
		legacy.EventsSHA256, _, err = digest(filepath.Join(dir, "events.jsonl"))
		if err != nil {
			t.Fatal(err)
		}
		if err := atomicJSON(filepath.Join(dir, "final.json"), legacy); err != nil {
			t.Fatal(err)
		}
		got, err := Inspect(dir, false)
		if err != nil || got.Integrity != "verified" || got.Completeness != "unverified" {
			t.Fatalf("legacy: %+v %v", got, err)
		}
	})
}
