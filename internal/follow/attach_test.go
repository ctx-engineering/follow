package follow

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

type attachedProcess struct {
	cmd    *exec.Cmd
	master *os.File
	done   chan struct{}
	err    error
	mu     sync.Mutex
	output []byte // most recent terminal output (bounded)
}

// seen reports whether the client terminal displayed text since the last reset.
func (p *attachedProcess) seen(text string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return bytes.Contains(p.output, []byte(text))
}

func (p *attachedProcess) resetOutput() {
	p.mu.Lock()
	p.output = nil
	p.mu.Unlock()
}

func terminalCLI(t *testing.T, root string, args ...string) *attachedProcess {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	var unlock, number uint32
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); e != 0 {
		master.Close()
		t.Fatal(e)
	}
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&number))); e != 0 {
		master.Close()
		t.Fatal(e)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		master.Close()
		t.Fatal(err)
	}
	size := [4]uint16{30, 120, 0, 0}
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), syscall.TIOCSWINSZ, uintptr(unsafe.Pointer(&size)))
	cmd := exec.Command(testBinary, args...)
	cmd.Env = append(os.Environ(), "FOLLOW_DATA_DIR="+root, "TERM=xterm-256color")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		master.Close()
		slave.Close()
		t.Fatal(err)
	}
	slave.Close()
	p := &attachedProcess{cmd: cmd, master: master, done: make(chan struct{})}
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := master.Read(buf)
			p.mu.Lock()
			p.output = append(p.output, buf[:n]...)
			if len(p.output) > 1<<20 {
				p.output = p.output[len(p.output)-(1<<19):]
			}
			p.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	go func() { p.err = cmd.Wait(); close(p.done) }()
	t.Cleanup(func() {
		_ = master.Close()
		_ = cmd.Process.Kill()
		select {
		case <-p.done:
		case <-time.After(3 * time.Second):
			t.Error("terminal client did not exit")
		}
	})
	return p
}

func TestIndependentClientsOwnershipSwitchAndReconnect(t *testing.T) {
	main, dir, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	worker := addFixtureShell(t, root, main.ID, "worker", t.TempDir(), "bash", "--noprofile", "--norc", "-i")
	first := terminalCLI(t, root, "attach", main.ID)
	eventually(t, func() bool { c, e := terminalClients(main); return e == nil && len(c) == 1 && c[0].Pane == main.Pane })
	second := terminalCLI(t, root, "attach", "--shell", "worker", main.ID)
	eventually(t, func() bool { c, e := terminalClients(main); return e == nil && len(c) == 2 && c[0].Pane != c[1].Pane })
	conflict := terminalCLI(t, root, "attach", main.ID)
	select {
	case <-conflict.done:
		if conflict.err == nil {
			t.Fatal("second writer was accepted")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("writer conflict did not return")
	}
	viewer := terminalCLI(t, root, "attach", "--read-only", main.ID)
	eventually(t, func() bool {
		c, e := terminalClients(main)
		if e != nil || len(c) != 3 {
			return false
		}
		for _, v := range c {
			if v.ReadOnly && v.Pane == main.Pane {
				return true
			}
		}
		return false
	})
	marker := filepath.Join(t.TempDir(), "input")
	if _, err := viewer.master.WriteString("printf bad > " + shellQuote(marker) + "\n"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("read-only viewer sent shell input")
	}
	if _, err := first.master.WriteString("printf good > " + shellQuote(marker) + "\n"); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { b, _ := os.ReadFile(marker); return string(b) == "good" })
	// Losing the second terminal must not end its shell or recording.
	_ = second.master.Close()
	_ = second.cmd.Process.Kill()
	eventually(t, func() bool { c, e := terminalClients(main); return e == nil && len(c) == 2 })
	if shellProcess(worker) != "running" {
		t.Fatal("client disconnect killed worker")
	}
	if _, err := first.master.WriteString(shellQuote(testBinary) + " shell attach worker\n"); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool {
		c, e := terminalClients(main)
		if e != nil {
			return false
		}
		for _, v := range c {
			if !v.ReadOnly && v.Pane == worker.Pane {
				return true
			}
		}
		return false
	})
	clients, err := terminalClients(main)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range clients {
		if c.ReadOnly && c.Pane != main.Pane {
			t.Fatal("switch moved the other viewer")
		}
	}
	if data, err := cli(root, "stop", main.ID); err != nil {
		t.Fatalf("stop: %s %v", data, err)
	}
	i, err := Inspect(dir, false)
	if err != nil || i.Completeness != "verified" {
		t.Fatalf("capture after clients: %+v %v", i, err)
	}
	_ = first.master.Close()
	_ = first.cmd.Process.Kill()
	_ = viewer.master.Close()
	_ = viewer.cmd.Process.Kill()
	eventually(t, func() bool { c, e := terminalClients(main); return e == nil && len(c) == 0 })
	reconnected := terminalCLI(t, root, "attach", "--shell", "worker", main.ID)
	eventually(t, func() bool { c, e := terminalClients(main); return e == nil && len(c) == 1 && c[0].Pane == worker.Pane })
	if data, err := cli(root, "terminate", main.ID); err != nil {
		t.Fatalf("terminate: %s %v", data, err)
	}
	select {
	case <-reconnected.done:
		if reconnected.err != nil {
			t.Fatal(reconnected.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("attached client did not exit on termination")
	}
}
