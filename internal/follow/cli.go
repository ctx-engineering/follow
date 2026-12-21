package follow

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

// defaultShellSize is the fixed terminal size of every recorded shell created
// detached (artifact runs, agent shells). It does not depend on any viewer, so
// watched and headless runs record the same output.
const defaultShellSize = "120x28"

const usage = `Follow — record a shell without tying its lifetime to recording.

  follow debug context|marks|logs|network|exchange [OPTIONS]
  follow logs prepare|inspect|accept|compare [OPTIONS]
  follow artifact list|workspace|copy|validate|plan|run|start|eval|resume|teardown [OPTIONS] (follow artifact help)
  follow network start|list|env|probe|stop|terminate|use|record|inspect|validate|export|fixture [OPTIONS]
  follow setup [--agent claude|codex|opencode|pi] [--config FILE] [--init|--show|--check|--transparent]
  follow claude|codex|opencode|pi [SETUP OPTIONS]
  follow run [--session SESSION] [--network NAME] -- COMMAND ARGS...
  follow start [--no-network] [--config FILE] [--alias NAME] [--detach] [--cwd DIR] [--max-bytes N] [--mark-key KEY] [-- COMMAND ARGS...]
  follow attach [--shell NAME] [--read-only] SESSION
  follow stop [SESSION]
  follow recover [--dry-run] [--json] [SESSION]
  follow --version
  follow inspect [--recovered] [--json] [--output] [--commands] [--marks] [--network] [--timeline] [SESSION]
  follow mark [--session SESSION] [--shell SHELL] [--kind note|action|expectation] [--output-start N --output-end N] [--json] [TEXT]
  follow terminate [SESSION]
  follow rename [SESSION] NEW_ALIAS
  follow shell new [--session SESSION] [--managed] [--detach] [--cwd DIR] NAME [-- COMMAND ARGS...]
  follow shell exec [--session SESSION] [--wait DURATION] [--request-id ID] NAME -- COMMAND ARGS...
  follow shell result [--session SESSION] [--wait DURATION] NAME REQUEST_ID
  follow shell list [--json] [SESSION]
  follow shell attach [--session SESSION] [--read-only] NAME
  follow shell terminate [--session SESSION] NAME

start defaults to interactive Bash. Detach with tmux's Ctrl-b d.
Flags go before positional arguments; a startup program must follow -- and exist.
Outbound capture starts automatically when available; --no-network records logs only.
.followignore in the invocation directory lists commands to open in unrecorded windows.
Select output in the shell, then Ctrl-b m to mark it. Tab changes mark type.
stop finalizes recording and leaves the shell running; terminate closes the shell.
SESSION is an ID or alias. Omit it inside Follow to use the current session.
Use --alias (or --name) at startup; rename changes the alias, never the ID.
Evidence: $FOLLOW_DATA_DIR, $XDG_STATE_HOME/follow, or ~/.local/state/follow.
`

func Run(args []string, stdin *os.File, stdout, stderr io.Writer) int {
	if err := run(args, stdin, stdout, stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		var exit commandExit
		if errors.As(err, &exit) {
			if exit < 0 {
				return 1
			}
			return int(exit)
		}
		fmt.Fprintln(stderr, "follow:", err)
		return 1
	}
	return 0
}

// Version is set at release build time with
// -ldflags "-X github.com/ctx-engineering/follow/internal/follow.Version=1.2.3".
var Version = "0.0.0-dev"

func run(args []string, stdin *os.File, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		_, err := fmt.Fprint(stdout, usage)
		return err
	}
	if len(args) == 1 && (args[0] == "--version" || args[0] == "-v" || args[0] == "version") {
		_, err := fmt.Fprintln(stdout, Version)
		return err
	}
	if args[0] == "_transparent_run" && len(args) == 2 {
		return transparentRunHelper(args[1], stdin, stdout, stderr)
	}
	if args[0] == "_session-shell" && len(args) >= 3 {
		return launchSessionShell(args[1], args[2:], stdin, stdout, stderr)
	}
	if args[0] == "_ignored" && len(args) >= 3 {
		return launchIgnored(args[1], args[2:], stdin, stdout, stderr)
	}
	if args[0] == "_ignored-exec" && len(args) == 2 {
		return execIgnored(args[1], stdin, stdout, stderr)
	}
	if args[0] == "_transparent_cleanup" && len(args) == 2 {
		return transparentCleanupHelper(args[1])
	}
	if args[0] == "_env-read" && len(args) == 2 {
		return environmentRead(args[1], stdout)
	}
	if args[0] == "_env-save" && len(args) == 4 {
		return environmentSave(args[1], args[2], args[3], stdin)
	}
	if args[0] == "setup" {
		return setupCommand(args[1:], stdin, stdout, stderr)
	}
	if args[0] == "debug" {
		return debugCommand(args[1:], stdout, stderr)
	}
	if args[0] == "artifact" {
		return artifactCommand(args[1:], stdout, stderr)
	}
	if args[0] == "logs" {
		return logsCommand(args[1:], stdout, stderr)
	}
	if knownAgent(args[0]) {
		return setupCommand(append([]string{"--agent", args[0]}, args[1:]...), stdin, stdout, stderr)
	}
	if args[0] == "run" {
		return runWithNetwork(args[1:], stdin, stdout, stderr)
	}
	if args[0] == "_network" {
		if err := outsideCaptureScope(); err != nil {
			return err
		}
		if len(args) != 2 {
			return errors.New("invalid network supervisor invocation")
		}
		var launch networkLaunch
		if err := strictNetworkJSON(args[1], &launch); err != nil {
			return err
		}
		if launch.Config.Runtime == "" || !idPattern.MatchString(launch.Config.ID) {
			return errors.New("invalid managed network launch")
		}
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
		defer cancel()
		return recordNetwork(ctx, launch.Directory, launch.Config, launch.UpstreamCA, stdout)
	}
	if args[0] == "_record" {
		if len(args) != 2 {
			return errors.New("invalid recorder invocation")
		}
		dir, err := filepath.EvalSymlinks(args[1])
		if err != nil {
			return err
		}
		return RunRecorder(dir, stdin)
	}
	if args[0] == "_hook" {
		return runHook(args[1:], stdin)
	}
	if args[0] == "_managed-next" || args[0] == "_managed-return" {
		return managedWorkerCall(args, stdout)
	}
	if args[0] == "_mark-prompt" {
		if len(args) != 2 && len(args) != 3 {
			return errors.New("invalid mark popup invocation")
		}
		draft := ""
		if len(args) == 3 {
			draft = args[2]
		}
		return markPrompt(args[1], draft, stdin, stdout)
	}
	if args[0] == "_shell-menu-open" {
		return runShellMenu(args[1:])
	}
	if args[0] == "_shell-menu" {
		if len(args) != 2 {
			return errors.New("invalid shell menu invocation")
		}
		return shellMenu(args[1], stdin, stdout)
	}
	if args[0] == "_mark-selected" {
		return runNativeMark(args[1:], stdin)
	}
	if args[0] == "_mark-context" {
		if len(args) != 2 {
			return errors.New("invalid mark context invocation")
		}
		return captureMarkContext(args[1], stdin)
	}
	if args[0] == "_terminate" || args[0] == "_terminate-shell" {
		if len(args) != 2 {
			return errors.New("invalid termination invocation")
		}
		s, err := loadSession(args[1])
		if err != nil {
			return err
		}
		var networkErr error
		if args[0] == "_terminate" {
			networkErr = terminateManagedNetworks(args[1])
		}
		if _, err := os.Stat(filepath.Join(s.Runtime, "tmux.sock")); err == nil {
			if args[0] == "_terminate-shell" {
				if shellProcess(s) == "unavailable" {
					return nil
				}
				_, err := tmux(s, "kill-session", "-t", tmuxSession(s))
				return err
			}
			if _, err := tmux(s, "list-sessions"); err == nil {
				if _, err := tmux(s, "kill-server"); err != nil {
					return err
				}
			}
		}
		if args[0] == "_terminate-shell" {
			return nil
		}
		if networkErr != nil {
			return networkErr
		}
		return os.RemoveAll(s.Runtime)
	}
	if args[0] == "network" {
		return networkCommand(args[1:], stdout, stderr)
	}
	root, err := dataRoot()
	if err != nil {
		return err
	}
	if args[0] == "shell" {
		return shellCommand(root, args[1:], stdin, stdout, stderr)
	}
	if args[0] == "mark" {
		return markCommand(root, args[1:], stdout, stderr)
	}
	if args[0] == "start" {
		fs := flag.NewFlagSet("start", flag.ContinueOnError)
		fs.SetOutput(stderr)
		detach := fs.Bool("detach", false, "start detached and print session JSON")
		cwd := fs.String("cwd", ".", "shell working directory")
		configPath := fs.String("config", os.Getenv("FOLLOW_CONFIG"), "explicit .follow.json path")
		noNetwork := fs.Bool("no-network", false, "record logs only; do not start outbound capture")
		limit := fs.Int64("max-bytes", defaultMaxBytes, "maximum retained terminal output bytes")
		markKey := fs.String("mark-key", "m", "single letter/digit after Ctrl-b for marking (d reserved for detach)")
		var alias string
		fs.StringVar(&alias, "alias", "", "unique session alias")
		fs.StringVar(&alias, "name", "", "alias for --alias")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if *limit <= 0 {
			return errors.New("max-bytes must be positive")
		}
		if !markKeyPattern.MatchString(*markKey) || *markKey == "d" {
			return errors.New("mark-key must be one ASCII letter/digit other than d")
		}
		rest := fs.Args()
		command, err := explicitCommand("start", rest, len(rest) > 0 && args[len(args)-len(rest)-1] == "--")
		if err != nil {
			return err
		}
		if len(command) == 0 {
			command = []string{"bash", "-i"}
		}
		if err := checkStartCommand("start", *cwd, command); err != nil {
			return err
		}
		if !*detach && !isTerminal(stdin) {
			return errors.New("start requires a terminal; use --detach")
		}
		if alias != "" {
			if err := validateAlias(alias); err != nil {
				return err
			}
		}
		s, dir, err := startSession(root, *cwd, command, *limit, alias, *markKey, *configPath, !*noNetwork, stderr)
		if err != nil {
			return err
		}
		if *detach {
			return json.NewEncoder(stdout).Encode(struct {
				Session   Session `json:"session"`
				Directory string  `json:"directory"`
				Alias     string  `json:"alias,omitempty"`
			}{s, dir, alias})
		}
		fmt.Fprintf(stderr, "Follow session %s\nEvidence: %s\nDetach: Ctrl-b d; stop recording here: follow stop\n", sessionLabel(s.ID, alias), dir)
		fmt.Fprintf(stderr, "Outbound capture: %s", s.NetworkStartup)
		if s.AutoNetwork != "" {
			fmt.Fprintf(stderr, " (%s; shell and descendants)", s.AutoNetwork)
		}
		fmt.Fprintln(stderr)
		if len(s.IgnoreCommands) > 0 {
			fmt.Fprintf(stderr, "Ignored commands: %d (unrecorded windows via PATH lookup)\n", len(s.IgnoreCommands))
		}
		return attach(s, stdin, stdout, stderr)
	}
	includeOutput, asJSON, withCommands, withMarks := false, false, false, false
	withNetwork, withTimeline := false, false
	recovered, dryRun := false, false
	readOnly, shellName := false, "main"
	ids := args[1:]
	if args[0] == "attach" {
		fs := flag.NewFlagSet("attach", flag.ContinueOnError)
		fs.SetOutput(stderr)
		fs.BoolVar(&readOnly, "read-only", false, "view without sending shell input")
		fs.StringVar(&shellName, "shell", "main", "shell name or ID")
		if err := fs.Parse(ids); err != nil {
			return err
		}
		ids = fs.Args()
	}
	if args[0] == "recover" {
		fs := flag.NewFlagSet("recover", flag.ContinueOnError)
		fs.SetOutput(stderr)
		fs.BoolVar(&dryRun, "dry-run", false, "report recoverable prefixes without publishing")
		fs.BoolVar(&asJSON, "json", false, "print structured recovery report")
		if err := fs.Parse(ids); err != nil {
			return err
		}
		ids = fs.Args()
	}
	if args[0] == "inspect" {
		fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
		fs.SetOutput(stderr)
		fs.BoolVar(&recovered, "recovered", false, "inspect the separately recovered snapshot")
		fs.BoolVar(&includeOutput, "output", false, "include escaped last 32 KiB of output")
		fs.BoolVar(&asJSON, "json", false, "print structured evidence status")
		fs.BoolVar(&withCommands, "commands", false, "include observed Bash commands and return status")
		fs.BoolVar(&withNetwork, "network", false, "include latest 1000 HTTP records per source")
		fs.BoolVar(&withTimeline, "timeline", false, "include latest 1000 command, mark and HTTP observations")
		fs.BoolVar(&withMarks, "marks", false, "include retained human marks")
		if err := fs.Parse(ids); err != nil {
			return err
		}
		ids = fs.Args()
	}
	switch args[0] {
	case "stop", "inspect", "attach", "terminate", "rename", "recover":
	default:
		return fmt.Errorf("unknown command %q; run follow help", args[0])
	}
	newAlias := ""
	if args[0] == "rename" {
		if len(ids) < 1 || len(ids) > 2 {
			return errors.New("usage: follow rename [SESSION] NEW_ALIAS")
		}
		newAlias = ids[len(ids)-1]
		ids = ids[:len(ids)-1]
		if err := validateAlias(newAlias); err != nil {
			return err
		}
	}
	if len(ids) > 1 {
		return fmt.Errorf("%s accepts one session ID or alias", args[0])
	}
	target := ""
	if len(ids) == 1 {
		target = ids[0]
	}
	dir, err := resolveSession(root, target, args[0] != "attach")
	if err != nil {
		return err
	}
	s, err := loadSession(dir)
	if err != nil {
		return err
	}
	if args[0] == "recover" {
		report, err := recoverRecording(dir, dryRun)
		if err != nil {
			return err
		}
		if asJSON {
			return json.NewEncoder(stdout).Encode(report)
		}
		if dryRun {
			fmt.Fprintln(stdout, "Recovery preview; no snapshot published")
		} else {
			fmt.Fprintf(stdout, "Recovered snapshot: %s\nInspect: follow inspect --recovered %s\n", recoveryPath(dir), s.ID)
		}
		fmt.Fprintln(stdout, "Capture completeness: incomplete; original evidence preserved")
		for _, p := range report.Shells {
			fmt.Fprintf(stdout, "  %s: %d/%d output bytes; %d retained events; %s\n", p.Name, p.OutputBytes, p.SourceOutputBytes, p.Events, p.Reason)
		}
		return nil
	}
	if args[0] == "attach" {
		s, _, err = findShell(dir, shellName)
		if err != nil {
			return err
		}
		return attachShell(s, readOnly, stdin, stdout, stderr)
	}
	if args[0] == "rename" {
		if err := setAlias(root, s, newAlias, true); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Session %s is now %s\n", s.ID, newAlias)
		return nil
	}
	if args[0] == "terminate" {
		_, stopErr := stop(dir)
		// The caller may be running in the terminal it is closing. A separate
		// OS session lets cleanup finish even when that caller receives SIGHUP.
		executable, err := os.Executable()
		if err != nil {
			return err
		}
		cmd := exec.Command(executable, "_terminate", dir)
		cmd.Env = cleanEnv()
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if data, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("terminate cleanup: %w (%s)", err, data)
		}
		fmt.Fprintf(stdout, "%s: shell terminated; evidence retained\n", s.ID)
		return stopErr
	}
	var i Inspection
	if args[0] == "stop" {
		i, err = stop(dir)
	} else if recovered {
		i, _, err = inspectRecovered(dir, includeOutput)
		if err != nil {
			return err
		}
		dir = recoveryPath(dir)
	} else {
		i, err = Inspect(dir, includeOutput)
	}
	if i.Session.ID == "" {
		return err
	}
	if withCommands {
		if commandErr := includeCommands(&i, dir); commandErr != nil {
			return commandErr
		}
	}
	if withMarks {
		if markErr := includeMarks(&i, dir); markErr != nil {
			return markErr
		}
	}
	if withNetwork || withTimeline {
		if e := includeSessionNetwork(&i, dir, withTimeline, withNetwork); e != nil {
			return e
		}
	}
	if asJSON || args[0] == "stop" {
		if writeErr := json.NewEncoder(stdout).Encode(i); writeErr != nil {
			return writeErr
		}
	} else {
		fmt.Fprintf(stdout, "%s: %s\nOutput: %d bytes (%d indexed); %d events\nRetained-file integrity: %s\nCapture completeness: %s\n%s\n", sessionLabel(s.ID, i.Alias), i.State, i.Bytes, i.IndexedBytes, i.Events, i.Integrity, i.Completeness, i.Reason)
		for _, n := range i.Network {
			fmt.Fprintf(stdout, "HTTP %s (%s): capture=%s proxy=%s; %d requests; integrity=%s; coverage=%s\n", n.Name, n.ID, n.Capture.State, n.ProxyState, n.Capture.Requests, n.Capture.Integrity, n.Capture.Coverage)
			printReplaySummary(stdout, n.Capture)
			if n.Capture.State != "recording" && n.Capture.State != "stopped" {
				fmt.Fprintln(stdout, "  "+n.Capture.Reason)
			}
			if withNetwork {
				for _, e := range n.Capture.Records {
					fmt.Fprintf(stdout, "  #%d %s exchange=%s route=%s status=%d %q %q\n", e.Seq, e.Kind, e.ID, e.Route, e.Status, e.Method, e.URL)
				}
				if n.Capture.RecordsTruncated {
					fmt.Fprintln(stdout, "  Showing latest 1000 network records; full evidence retained on disk")
				}
			}
		}
		if withTimeline {
			fmt.Fprintln(stdout, "Timeline:", i.TimelineBasis)
			for _, e := range i.Timeline {
				fmt.Fprintf(stdout, "  %s %s/%s #%d %s exchange=%s %q\n", e.Time.Format(time.RFC3339Nano), e.Source, e.Name, e.Seq, e.Kind, e.ExchangeID, e.Text)
			}
			if i.TimelineTruncated {
				fmt.Fprintln(stdout, "  Timeline truncated to latest observations (up to 1000)")
			}
		}
		if len(i.Shells) <= 1 {
			printCommands(stdout, i)
			printMarks(stdout, i)
		}
		if includeOutput {
			if len(i.Shells) <= 1 {
				fmt.Fprintf(stdout, "Output tail (escaped): %q\n", i.OutputTail)
			}
		}
		if len(i.Shells) > 1 {
			for _, shell := range i.Shells {
				fmt.Fprintf(stdout, "Shell %s (%s): %s; %d bytes; completeness=%s\n", shell.Session.ShellName, shell.Session.ID, shell.State, shell.Bytes, shell.Completeness)
				printCommands(stdout, shell)
				printMarks(stdout, shell)
				if includeOutput {
					fmt.Fprintf(stdout, "Output tail (escaped): %q\n", shell.OutputTail)
				}
			}
		}
	}
	if err == nil && i.State == "corrupt" {
		return errors.New(i.Reason)
	}
	return err
}

func start(root, cwd string, command []string, limit int64, alias, markKey string) (Session, string, error) {
	return startWithConfig(root, cwd, command, limit, alias, markKey, os.Getenv("FOLLOW_CONFIG"))
}
func startWithConfig(root, cwd string, command []string, limit int64, alias, markKey, configPath string) (s Session, dir string, err error) {
	return startSession(root, cwd, command, limit, alias, markKey, configPath, false, io.Discard)
}
func startSession(root, cwd string, command []string, limit int64, alias, markKey, configPath string, autoNetwork bool, stderr io.Writer) (s Session, dir string, err error) {
	ignoreFile, ignored, err := readIgnorePolicy()
	if err != nil {
		return s, dir, err
	}
	if _, err = exec.LookPath("tmux"); err != nil {
		return s, dir, errors.New("tmux is required on PATH")
	}
	cwd, err = filepath.Abs(cwd)
	if err != nil {
		return
	}
	info, err := os.Stat(cwd)
	if err != nil {
		return s, dir, err
	}
	if !info.IsDir() {
		return s, dir, errors.New("cwd must be a directory")
	}
	setup, err := resolveConfig(cwd, configPath)
	if err != nil {
		return s, dir, err
	}
	for _, path := range []string{root, filepath.Join(root, "sessions")} {
		if err = privateDir(path); err != nil {
			return
		}
	}
	id, err := newID()
	if err != nil {
		return s, dir, err
	}
	dir, _ = sessionDir(root, id)
	if err = os.Mkdir(dir, 0700); err != nil {
		return
	}
	unlock, err := fileLock(filepath.Join(dir, ".session.lock"))
	if err != nil {
		return s, dir, err
	}
	defer func() { unlock() }()
	runtime, err := os.MkdirTemp("/tmp", "follow-")
	if err != nil {
		return s, dir, err
	}
	s = Session{Schema: sessionSchemaVersion, ID: id, Created: now(), Cwd: cwd, Command: command, Runtime: runtime, MaxBytes: limit, CaptureProtocol: captureProtocol, MultiShell: true, ShellName: "main"}
	s.MarkKey = markKey
	s.IgnoreFile, s.IgnoreCommands = ignoreFile, ignored
	s.NetworkStartup = "disabled"
	if err = atomicJSON(filepath.Join(runtime, "setup.json"), setup); err != nil {
		_ = os.RemoveAll(runtime)
		return
	}
	aliasReserved := false
	defer func() {
		if err != nil {
			unlock()
			unlock = func() {}
			_ = terminateManagedNetworks(dir)
			_, _ = tmux(s, "kill-server")
			_ = os.RemoveAll(runtime)
			if aliasReserved {
				_ = setAlias(root, s, "", false)
			}
		}
	}()
	config := "set -g remain-on-exit on\nset -g default-size " + defaultShellSize + "\nset -g status-left ' follow: #{@follow_shell} / #{@follow_state} '\nset -g status-left-length 96\nset -g status-right-length 80\nset -gw @follow_shell main\nset -gw @follow_state recording\nset -g status-right '" + sessionLabel(id, alias) + "'\n"
	config += "set -gw automatic-rename off\nset -gw allow-rename off\n"
	// Keep ordinary terminal/copy/detach keys, but route shell creation and
	// switching through Follow so native shortcuts cannot bypass capture or
	// writable-client ownership by accident. Raw tmux commands are unsupported.
	for _, key := range []string{"c", "%", "\"", "!", "w", "(", ")", "L"} {
		config += "bind-key " + shellQuote(key) + " display-message 'Use Ctrl-b s for Follow shells, or follow shell new, list or attach'\n"
	}
	config += "bind-key s " + shellQuote(shellMenuBinding) + "\n"
	config += "set -g mouse on\n"
	// Pass modified keys such as Shift+Enter through to programs that ask for
	// them (Claude Code requests modifyOtherKeys); otherwise tmux turns them
	// into plain Enter. "on" leaves programs that do not ask, like bash, alone.
	config += "set -s extended-keys on\nset -s extended-keys-format csi-u\nset -as terminal-features '*:extkeys'\n"
	// Keep a mouse highlight available to the mark shortcut after release.
	for _, table := range []string{"copy-mode", "copy-mode-vi"} {
		config += "bind-key -T " + table + " MouseDragEnd1Pane send-keys -X stop-selection\n"
	}
	selected := "#{q:@follow_mark_runtime}/recorder _mark-selected #{q:@follow_mark_runtime}/evidence #{q:client_name} #{pane_width} #{selection_start_x} #{selection_start_y} #{selection_end_x} #{selection_end_y} #{rectangle_toggle}"
	popup := "display-popup -E -d '#{@follow_mark_runtime}' -w 90% -h 80% -T 'Follow mark' ./recorder _mark-prompt ./evidence"
	config += "bind-key " + shellQuote(markKey) + " if-shell -F '#{selection_present}' " + shellQuote("send-keys -X pipe-no-clear "+shellQuote(selected)) + " " + shellQuote(popup) + "\n"
	if err = os.WriteFile(filepath.Join(runtime, "tmux.conf"), []byte(config), 0600); err != nil {
		return
	}
	gate := filepath.Join(runtime, "gate")
	if err = syscall.Mkfifo(gate, 0600); err != nil {
		return
	}
	s.Tmux, err = tmux(s, "-V")
	if err != nil {
		return
	}
	launchCommand, err := prepareBash(&s)
	if err != nil {
		return s, dir, err
	}
	launchCommand = append([]string{filepath.Join(runtime, "recorder"), "_session-shell", dir}, launchCommand...)
	// Direct argv execution: the only shell script is the fixed readiness gate.
	launch := []string{"new-session", "-d", "-s", "follow", "-n", "main", "-P", "-F", "#{pane_id}", "-c", cwd,
		"-e", "FOLLOW_SESSION=" + id, "-e", "FOLLOW_DATA_DIR=" + root, "-e", "FOLLOW_SHELL=" + id,
		"bash", "--noprofile", "--norc", "-c", `IFS= read -r ready < "$1" || exit; shift; exec "$@"`, "follow-gate", gate}
	s.Pane, err = tmux(s, append(launch, launchCommand...)...)
	if err != nil {
		return
	}
	if err = atomicJSON(filepath.Join(dir, "session.json"), s); err != nil {
		return
	}
	if err = atomicJSON(filepath.Join(dir, "shells.json"), Members{Schema: schemaVersion, SessionID: s.ID, Shells: []ShellRef{{ID: s.ID, Name: "main"}}}); err != nil {
		return
	}
	if err = atomicJSON(filepath.Join(dir, "networks.json"), networkMembers{Schema: 1, SessionID: s.ID, Sources: []networkRef{}}); err != nil {
		return
	}
	if alias != "" {
		if err = setAlias(root, s, alias, false); err != nil {
			return
		}
		aliasReserved = true
	}
	// Hold membership stable through source startup and recorder readiness.
	if autoNetwork {
		if e := enableSessionNetwork(dir, &s); e != nil {
			s.NetworkStartup = "unavailable"
			fmt.Fprintf(stderr, "Follow: outbound capture unavailable: %v. Continuing with logs only (--no-network skips setup).\n", e)
		}
	}
	if err = atomicJSON(filepath.Join(dir, "session.json"), s); err != nil {
		return
	}
	err = startRecorder(s, dir)
	if err == nil {
		err = releaseGate(gate)
	}
	return
}

func startRecorder(s Session, dir string) error {
	runtime := captureRuntime(s)
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	log := filepath.Join(runtime, "recorder.log")
	if err = os.WriteFile(log, nil, 0600); err != nil {
		return err
	}
	// tmux expands formats and strftime in pipe commands before the shell sees
	// quoting. Keep arbitrary user paths out of that string entirely.
	if err = os.Symlink(executable, filepath.Join(runtime, "recorder")); err != nil {
		return err
	}
	if err = os.Symlink(dir, filepath.Join(runtime, "evidence")); err != nil {
		return err
	}
	if err := installMarkPopup(s); err != nil {
		return err
	}
	_, err = tmux(s, "pipe-pane", "-t", s.Pane, "exec "+shellQuote(filepath.Join(runtime, "recorder"))+" _record "+shellQuote(filepath.Join(runtime, "evidence"))+" 2>>"+shellQuote(log))
	if err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		if response, requestErr := request(s, "status", 200*time.Millisecond); requestErr == nil && response.State == "recording" {
			ready = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !ready {
		return errors.New("recorder did not become ready; shell was not started")
	}
	return nil
}

// releaseGate lets the gated shell start. tmux returns before the pane's Bash
// has opened the FIFO for reading, and a non-blocking open for writing fails
// with ENXIO until it has, so wait a bounded time for the reader.
func releaseGate(gate string) error {
	deadline := time.Now().Add(10 * time.Second)
	fd, err := syscall.Open(gate, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
	for errors.Is(err, syscall.ENXIO) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		fd, err = syscall.Open(gate, syscall.O_WRONLY|syscall.O_NONBLOCK, 0)
	}
	if err != nil {
		return fmt.Errorf("release shell gate: %w", err)
	}
	f := os.NewFile(uintptr(fd), gate)
	_, err = f.WriteString("ready\n")
	_ = f.Close()
	_ = os.Remove(gate)
	return err
}

func attach(s Session, stdin *os.File, stdout, stderr io.Writer) error {
	return attachShell(s, false, stdin, stdout, stderr)
}

func stopSingle(dir string) (Inspection, error) {
	i, err := inspectSingle(dir, false)
	if err != nil {
		return i, err
	}
	if i.Final == nil && i.State != "corrupt" {
		_, requestErr := request(i.Session, "stop", 15*time.Second)
		i, err = inspectSingle(dir, false)
		if err != nil {
			return i, err
		}
		if i.Final == nil {
			if requestErr != nil {
				_, _ = tmux(i.Session, "pipe-pane", "-t", i.Session.Pane)
			}
			return i, fmt.Errorf("recording is %s; finalization is not confirmed", i.State)
		}
	}
	if i.State != "stopped" && i.State != "exited" {
		return i, fmt.Errorf("recording is %s: %s", i.State, i.Reason)
	}
	return i, nil
}
