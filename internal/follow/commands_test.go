package follow

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func sendCommand(t *testing.T, s Session, command string) {
	t.Helper()
	if _, err := tmux(s, "send-keys", "-t", s.Pane, "-l", command); err != nil {
		t.Fatal(err)
	}
	if _, err := tmux(s, "send-keys", "-t", s.Pane, "Enter"); err != nil {
		t.Fatal(err)
	}
}

func commandRows(t *testing.T, dir string, count int, returned bool) []CommandObservation {
	t.Helper()
	var rows []CommandObservation
	eventually(t, func() bool {
		s, err := loadSession(dir)
		if err != nil {
			return false
		}
		_, rows, err = inspectCommands(dir, s, "recording")
		return err == nil && len(rows) == count && (count == 0 || !returned || rows[count-1].ExitStatus != nil)
	})
	return rows
}

func readyCommands(t *testing.T, s Session, dir string) {
	t.Helper()
	eventually(t, func() bool {
		summary, _, err := inspectCommands(dir, s, "recording")
		return err == nil && summary.Coverage == "observed"
	})
}

func TestBashCommandObservationsAndOfflineInspection(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	readyCommands(t, s, dir)
	work := t.TempDir()
	commands := []string{"false", `printf 'previous=%s\n' "$?"`, "printf x | false", "(exit 7)", "cd " + shellQuote(work), "for x in one two; do\n printf '%s\\n' \"$x\"\ndone", "sleep 30 &"}
	want := []int{1, 0, 1, 7, 0, 0, 0}
	for index, command := range commands {
		sendCommand(t, s, command)
		rows := commandRows(t, dir, index+1, true)
		last := rows[index]
		if *last.ExitStatus != want[index] || last.TextBasis != "bash-history" || last.Text == "" || last.Returned == nil || last.Started.After(*last.Returned) {
			t.Fatalf("command %d: %+v", index, last)
		}
		if index >= 5 && last.Cwd != work {
			t.Fatalf("cwd: %+v", last)
		}
	}
	if data, err := cli(root, "stop", s.ID); err != nil {
		t.Fatalf("stop: %s %v", data, err)
	}
	before, _ := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	sendCommand(t, s, "printf after-stop")
	if data, err := cli(root, "terminate", s.ID); err != nil {
		t.Fatalf("terminate %s %v", data, err)
	}
	after, _ := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if !bytes.Equal(before, after) {
		t.Fatal("post-stop command changed finalized evidence")
	}
	data, err := cli(root, "inspect", "--commands", "--json", s.ID)
	if err != nil {
		t.Fatalf("inspect: %s %v", data, err)
	}
	var i Inspection
	if err := json.Unmarshal(data, &i); err != nil {
		t.Fatal(err)
	}
	if len(i.Commands) != 7 || i.Completeness != "verified" || i.CommandMetadata.Coverage != "observed" {
		t.Fatalf("offline commands: %+v", i)
	}
	output, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
	if !bytes.Contains(output, []byte("previous=1\r\n")) {
		t.Fatalf("hooks changed status: %q", output)
	}
	if err := os.WriteFile(filepath.Join(dir, "events.jsonl"), append(after, []byte("tamper\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	i, err = Inspect(dir, false)
	if err != nil || i.State != "corrupt" {
		t.Fatal("command event corruption accepted")
	}
}

func TestBashHooksPreservePromptConfigurationAndHistoryPolicy(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	for _, array := range []bool{false, true} {
		t.Run(map[bool]string{false: "scalar", true: "array"}[array], func(t *testing.T) {
			work := t.TempDir()
			rc := filepath.Join(work, "custom rc")
			status := filepath.Join(work, "prompt-status")
			hook := "printf '%s\\n' \"$?\" >> " + shellQuote(status)
			prompt := "PROMPT_COMMAND=" + shellQuote(hook)
			if array {
				prompt = "PROMPT_COMMAND=(" + shellQuote(hook) + " ':')"
			}
			content := "HISTFILE=/dev/null\nHISTCONTROL=ignorespace:ignoredups\nPS0='original-preexec\\n'\n" + prompt + "\n"
			if err := os.WriteFile(rc, []byte(content), 0600); err != nil {
				t.Fatal(err)
			}
			s, dir, _ := fixture(t, "1048576", "bash", "--rcfile", rc, "-i")
			readyCommands(t, s, dir)
			sendCommand(t, s, "false")
			commandRows(t, dir, 1, true)
			eventually(t, func() bool { b, _ := os.ReadFile(status); return bytes.Contains(b, []byte("\n1\n")) })
			sendCommand(t, s, "false")
			rows := commandRows(t, dir, 2, true)
			if rows[1].TextBasis != "unavailable" || *rows[1].ExitStatus != 1 {
				t.Fatalf("duplicate history invented text: %+v", rows[1])
			}
			sendCommand(t, s, " true")
			rows = commandRows(t, dir, 3, true)
			if rows[2].TextBasis != "unavailable" || *rows[2].ExitStatus != 0 {
				t.Fatalf("ignored history invented text: %+v", rows[2])
			}
			sendCommand(t, s, "set +o history")
			commandRows(t, dir, 4, true)
			sendCommand(t, s, "false")
			rows = commandRows(t, dir, 5, true)
			if rows[4].TextBasis != "unavailable" {
				t.Fatal("disabled history reused text")
			}
			output, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
			if !bytes.Contains(output, []byte("original-preexec")) {
				t.Fatal("PS0 replaced")
			}
		})
	}
}

func TestBashOpenCommandsExecExitAndNestedShell(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Run("stop-running", func(t *testing.T) {
		s, dir, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
		readyCommands(t, s, dir)
		sendCommand(t, s, "sleep 60")
		commandRows(t, dir, 1, false)
		if _, err := cli(root, "stop", s.ID); err != nil {
			t.Fatal(err)
		}
		_, rows, err := inspectCommands(dir, s, "stopped")
		if err != nil || rows[0].State != "unresolved" || rows[0].ExitStatus != nil {
			t.Fatalf("invented completion: %+v %v", rows, err)
		}
	})
	for _, cmd := range []string{"exec true", "exit 9"} {
		t.Run(cmd, func(t *testing.T) {
			s, dir, _ := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
			readyCommands(t, s, dir)
			sendCommand(t, s, cmd)
			i := finalized(t, dir)
			_, rows, err := inspectCommands(dir, s, i.State)
			if err != nil || len(rows) != 1 || rows[0].ExitStatus != nil || rows[0].State != "unresolved" {
				t.Fatalf("exec/exit: %+v %v", rows, err)
			}
		})
	}
	t.Run("nested", func(t *testing.T) {
		s, dir, _ := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
		readyCommands(t, s, dir)
		sendCommand(t, s, "bash --noprofile --norc -i")
		commandRows(t, dir, 1, false)
		sendCommand(t, s, "printf nested; exit 4")
		rows := commandRows(t, dir, 1, true)
		if *rows[0].ExitStatus != 4 {
			t.Fatalf("nested shell status: %+v", rows)
		}
	})
}

func TestBashSignalReturnsAndMissingHooks(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, root := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	readyCommands(t, s, dir)
	for index, key := range []string{"C-c", "C-z"} {
		sendCommand(t, s, "sleep 60")
		commandRows(t, dir, index+1, false)
		if _, err := tmux(s, "send-keys", "-t", s.Pane, key); err != nil {
			t.Fatal(err)
		}
		rows := commandRows(t, dir, index+1, true)
		if *rows[index].ExitStatus <= 128 {
			t.Fatalf("signal status: %+v", rows[index])
		}
	}
	sendCommand(t, s, "PS0=''")
	commandRows(t, dir, 3, true)
	eventually(t, func() bool {
		summary, _, e := inspectCommands(dir, s, "recording")
		return e == nil && summary.Coverage == "gapped"
	})
	if data, err := cli(root, "stop", s.ID); err != nil {
		t.Fatalf("stop: %s %v", data, err)
	}
	i, err := Inspect(dir, false)
	if err != nil || i.Completeness != "verified" || i.CommandMetadata.Gaps == 0 {
		t.Fatalf("independent coverage: %+v %v", i, err)
	}
}

func TestBashChildShellAndUnsupportedInvocation(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	main, dir, root := fixture(t, "1048576", "sleep", "60")
	child := addFixtureShell(t, root, main.ID, "commands", t.TempDir(), "bash", "--noprofile", "--norc", "-i")
	childDir := filepath.Join(dir, "shells", child.ID)
	readyCommands(t, child, childDir)
	sendCommand(t, child, "false")
	commandRows(t, childDir, 1, true)
	if _, err := cli(root, "stop", main.ID); err != nil {
		t.Fatal(err)
	}
	i, err := Inspect(dir, false)
	if err != nil || i.CommandMetadata.Coverage != "mixed" || i.CommandMetadata.Started != 1 || i.Shells[0].CommandMetadata.Coverage != "unavailable" || i.Shells[1].CommandMetadata.Returned != 1 {
		t.Fatalf("member metadata: %+v %v", i, err)
	}
}

func TestCommandProtocolRejectsFalseReturnsAndBoundsMetadata(t *testing.T) {
	dir := t.TempDir()
	events, err := os.Create(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	w := evidenceWriter{events: events}
	s := Session{CommandProtocol: commandProtocol}
	w.recordHook(s, &hookRequest{Phase: "ready", Cwd: "/", History: "1 initial"})
	w.recordHook(s, &hookRequest{Phase: "start", Cwd: "/", History: "2 false", HistoryEnabled: true, Invocation: 1})
	w.recordHook(s, &hookRequest{Phase: "return", Cwd: "/", Invocation: 2, Status: 0})
	b, _ := os.ReadFile(events.Name())
	if bytes.Contains(b, []byte("command-return")) || !bytes.Contains(b, []byte("command-gap")) {
		t.Fatalf("borrowed another invocation's status: %s", b)
	}
	w.commands.bytes = commandByteLimit
	r := w.recordHook(s, &hookRequest{Phase: "start", Cwd: "/", Invocation: 3})
	if !strings.Contains(r.Error, "limit") || w.commands.failure == "" {
		t.Fatal("unbounded metadata")
	}
	before, _ := os.ReadFile(events.Name())
	w.commands.closed = true
	w.recordHook(s, &hookRequest{Phase: "ready", Cwd: "/"})
	after, _ := os.ReadFile(events.Name())
	if !bytes.Equal(before, after) {
		t.Fatal("closed metadata changed")
	}
	c := commandTimeline{}
	if c.accept(Event{Kind: "command-return", Command: &CommandEvent{ID: 1}}) == nil {
		t.Fatal("accepted orphan return")
	}
}

func TestBashStartupHistoryBaselineAndUnavailableHooks(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Run("default-and-norc", func(t *testing.T) {
		work := t.TempDir()
		t.Setenv("HOME", work)
		marker := filepath.Join(work, "initialized")
		rc := "HISTFILE=/dev/null\nHISTCONTROL=ignorespace\nprintf initialized > " + shellQuote(marker) + "\nPROMPT_COMMAND='history -s synthetic-prompt-entry'\n"
		if err := os.WriteFile(filepath.Join(work, ".bashrc"), []byte(rc), 0600); err != nil {
			t.Fatal(err)
		}
		s, dir, _ := fixture(t, "1048576", "bash", "-i")
		readyCommands(t, s, dir)
		if _, err := os.Stat(marker); err != nil {
			t.Fatal("default startup was not loaded")
		}
		sendCommand(t, s, " false")
		rows := commandRows(t, dir, 1, true)
		if rows[0].TextBasis != "unavailable" || *rows[0].ExitStatus != 1 {
			t.Fatalf("prompt-inserted history became a command: %+v", rows)
		}
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
		n, ndir, _ := fixture(t, "1048576", "bash", "--norc", "-i")
		readyCommands(t, n, ndir)
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("--norc loaded user configuration")
		}
	})
	for _, setup := range []string{"readonly PROMPT_COMMAND=':'", "shopt -u promptvars"} {
		t.Run(setup, func(t *testing.T) {
			rc := filepath.Join(t.TempDir(), "rc")
			if err := os.WriteFile(rc, []byte("HISTFILE=/dev/null\n"+setup+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			s, dir, root := fixture(t, "1048576", "bash", "--rcfile", rc, "-i")
			eventually(t, func() bool {
				m, _, err := inspectCommands(dir, s, "recording")
				return err == nil && m.Coverage == "gapped"
			})
			sendCommand(t, s, "printf still-usable")
			eventually(t, func() bool {
				b, _ := os.ReadFile(filepath.Join(dir, "output.bin"))
				return bytes.Contains(b, []byte("still-usable"))
			})
			if _, err := cli(root, "stop", s.ID); err != nil {
				t.Fatal(err)
			}
			i, err := Inspect(dir, false)
			if err != nil || i.Completeness != "verified" || i.CommandMetadata.Started != 0 {
				t.Fatalf("unavailable hooks affected capture: %+v %v", i, err)
			}
		})
	}
}

func TestBashStopInsideShellRetainsUnresolvedCommand(t *testing.T) {
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s, dir, _ := fixture(t, "1048576", "bash", "--noprofile", "--norc", "-i")
	readyCommands(t, s, dir)
	sendCommand(t, s, shellQuote(testBinary)+" stop")
	// An individual recorder finalizes before the session stop publishes its
	// aggregate manifest. Wait for the session boundary, not just main's final.
	var i Inspection
	eventually(t, func() bool {
		var err error
		i, err = Inspect(dir, false)
		return err == nil && i.RecordingFinal != nil && i.State == "stopped"
	})
	_, rows, err := inspectCommands(dir, s, i.State)
	if err != nil || len(rows) != 1 || rows[0].State != "unresolved" || rows[0].ExitStatus != nil || i.Completeness != "verified" {
		t.Fatalf("in-shell stop: %+v %v %+v", rows, err, i)
	}
	if shellProcess(s) != "running" {
		t.Fatal("in-shell stop ended the shell")
	}
}
