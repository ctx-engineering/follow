package follow

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// stepViewer shows an attempt as it runs. It is purely presentational: its
// failures are never recorded, and it cannot change a step, a verdict or the
// evidence. A nil viewer means a headless run.
type stepViewer interface {
	// start attaches to the attempt's session once its shells exist. title
	// names the run on the viewer's ribbon.
	start(sessionDir, title string) error
	// focus marks the named shell as the one the next step acts in (none for
	// a checkpoint or the evaluation) and describes that step.
	focus(shell, kind, label string)
	// done reports how a step in the named shell ended.
	done(shell, outcome string)
	// evidence shows what the checks look at: previews during the run, the
	// report's statuses at the end.
	evidence(snap evidenceSnapshot)
	// close shows the final line briefly and detaches. It must run before the
	// session is terminated and is safe to call more than once.
	close(final string)
}

const (
	watchServiceDwell = 1500 * time.Millisecond
	watchFinalDwell   = 4 * time.Second
	watchDetachWait   = 2 * time.Second
	watchPoll         = 400 * time.Millisecond
	watchSummaryTile  = "+summary"
)

// watchPreflight refuses --watch before any side effect when the terminal or
// tmux cannot support it.
func watchPreflight(stdin, stdout *os.File) error {
	if !isTerminal(stdin) || !isTerminal(stdout) {
		return errors.New("--watch needs an interactive terminal on stdin and stdout")
	}
	out, err := exec.Command("tmux", "-V").Output()
	if err != nil {
		return fmt.Errorf("--watch needs tmux: %v", err)
	}
	var major, minor int
	if _, err := fmt.Sscanf(strings.TrimPrefix(strings.TrimSpace(string(out)), "tmux "), "%d.%d", &major, &minor); err == nil && (major < 3 || (major == 3 && minor < 2)) {
		return fmt.Errorf("--watch needs tmux 3.2 or newer (found %s)", strings.TrimSpace(string(out)))
	}
	return nil
}

// Tile modes. A live tile shows the recorded shell itself at its recorded
// size; an evidence tile shows what the shell's checks look at; a one-line
// shell is a line in the summary tile.
const (
	modeLive     = "live"
	modeEvidence = "evidence"
	modeLine     = "line"
)

type tileState struct {
	active   bool
	failed   bool // its last step failed or did not return
	override string
	ev       *shellEvidence
}

// tileMode decides how a shell is shown: the active shell and a failing one
// stay live; settled shells show their evidence, or one line once all of
// their checks pass or when no check reads them.
func tileMode(t tileState) string {
	switch {
	case t.override != "":
		return t.override
	case t.active, t.failed:
		return modeLive
	case t.ev != nil && len(t.ev.Checks) > 0 && !t.ev.allPass():
		return modeEvidence
	}
	return modeLine
}

type tileItem struct {
	Name string
	Mode string
	H    int // pane rows
	Prio int // higher stays when space runs out
}

// planColumns places tiles top to bottom in columns of tw cells (the last
// column takes the leftover width) within a w x h window, each tile under a
// one-line title. One-line shells share a summary tile placed last; tiles
// that do not fit are dropped lowest priority first and named in the summary.
func planColumns(w, h, tw int, big []tileItem, lines int) (cols [][]tileItem, hidden []string) {
	ncols := max(1, (w+1)/(tw+1))
	keep := append([]tileItem(nil), big...)
	for {
		summary := lines
		if len(hidden) > 0 {
			summary++
		}
		items := append([]tileItem(nil), keep...)
		if summary > 0 {
			items = append(items, tileItem{Name: watchSummaryTile, Mode: modeLine, H: summary})
		}
		for i := range items {
			items[i].H = max(1, min(items[i].H, h-1))
		}
		// Spread the tiles evenly over the columns; fall back to filling
		// each column in turn when spreading does not fit.
		for _, balanced := range []bool{true, false} {
			if cols, ok := placeColumns(items, h, ncols, balanced); ok {
				return cols, hidden
			}
		}
		if len(keep) == 0 {
			// Only the summary is left: give it whatever height there is.
			items[0].H = max(1, h-1)
			return [][]tileItem{items}, hidden
		}
		drop := 0
		for i, it := range keep {
			if it.Prio <= keep[drop].Prio {
				drop = i
			}
		}
		hidden = append(hidden, keep[drop].Name)
		keep = append(keep[:drop], keep[drop+1:]...)
	}
}

func placeColumns(items []tileItem, h, ncols int, balanced bool) ([][]tileItem, bool) {
	total := 0
	for _, it := range items {
		total += it.H + 1
	}
	target := h
	if balanced {
		target = (total + ncols - 1) / ncols
	}
	cols, used := [][]tileItem{nil}, 0
	for _, it := range items {
		need := it.H + 1
		if used > 0 && (used+need > h || (used+need > target && len(cols) < ncols)) {
			if len(cols) == ncols {
				return nil, false
			}
			cols, used = append(cols, nil), 0
		}
		if need > h {
			return nil, false
		}
		cols[len(cols)-1] = append(cols[len(cols)-1], it)
		used += need
	}
	return cols, true
}

type gridShell struct {
	name, session string
	status        string
	last          time.Time
	failed        bool
	override      string
}

// gridWatcher shows every recorded shell of an attempt at once. It runs its
// own tmux server; a live tile is a read-only, ignore-size client of one
// recorded shell, so the recorded panes keep their fixed size and a watched
// run records exactly what a headless one would.
type gridWatcher struct {
	stdin, stdout *os.File
	notice        io.Writer

	mu      sync.Mutex
	dir     string
	root    Session
	sock    string
	title   string
	cmd     *exec.Cmd
	exited  chan struct{}
	stop    chan struct{}
	client  string
	gone    bool
	closed  bool
	dwell   bool
	started time.Time

	shells       map[string]*gridShell
	order        []string
	tileW, tileH int
	window       string
	sig          string            // layout signature of the current window
	panes        map[string]string // tile name -> viewer pane
	content      map[string]string // tile name -> what its pane shows
	hidden       []string
	active       string
	head, intent string
	since        time.Time
	size         string // last client size seen
	snap         evidenceSnapshot
	cycled       string // the shell Ctrl-b n last brought up
}

func newWatcher(stdin, stdout *os.File, notice io.Writer) *gridWatcher {
	return &gridWatcher{stdin: stdin, stdout: stdout, notice: notice}
}

// vt runs a command on the viewer's own tmux server.
func (g *gridWatcher) vt(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "tmux", append([]string{"-S", g.sock, "-f", g.sock + ".conf"}, args...)...)
	cmd.Env = cleanEnv()
	data, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("tmux %s: %w (%s)", args[0], err, strings.TrimSpace(string(data)))
	}
	return strings.TrimSpace(string(data)), nil
}

// The viewer's keys: Ctrl-b d detaches; Ctrl-b l flips the selected tile
// between its live shell and its evidence; Ctrl-b n (or a click on the summary
// tile) brings the next shell that is not shown up live. A click selects a
// tile. Nothing reaches the shells.
const watchConfig = `set -g prefix C-b
unbind-key -a -T prefix
unbind-key -a -T root
bind-key d detach-client
bind-key n set-option -g @watch_cycle 1
bind-key l set-option -gF @watch_toggle '#{@tile}'
bind-key -n MouseDown1Pane select-pane -t = \; if-shell -F '#{==:#{@tile},` + watchSummaryTile + `}' 'set-option -g @watch_cycle 1'
set -g mouse on
set -g escape-time 0
set -g history-limit 100
set -g bell-action none
set -g visual-bell off
set -g set-titles off
set -g remain-on-exit on
set -g status 2
set -g status-interval 0
set -g status-style 'bg=colour236,fg=colour252'
set -g status-format[0] '#[bold] #{@watch_line1}'
set -g status-format[1] ' #{@watch_line2}'
set -g pane-border-status top
set -g pane-border-format '#{?#{@tile_active},#[fg=colour16 bg=colour114 bold],#[fg=colour250]} #{@tile_label} #[default]'
set -g pane-border-style 'fg=colour240'
set -g pane-active-border-style 'fg=colour114'
set -g window-style 'fg=colour246'
set -g window-active-style 'fg=default'
`

func (g *gridWatcher) start(sessionDir, title string) error {
	root, err := loadSession(sessionDir)
	if err != nil {
		return err
	}
	g.dir, g.root, g.title, g.started = sessionDir, root, title, time.Now()
	g.sock = filepath.Join(root.Runtime, "watch.sock")
	g.shells, g.panes, g.content = map[string]*gridShell{}, map[string]string{}, map[string]string{}
	if err := g.loadShells(); err != nil {
		return err
	}
	// Pin window sizes so the viewer's geometry never reaches the recorded
	// panes, and blank (rather than dot) the space around a smaller window.
	if _, err := tmux(root, "set-option", "-gw", "window-size", "manual"); err != nil {
		return err
	}
	_, _ = tmux(root, "set-option", "-gw", "fill-character", " ")
	if err := os.WriteFile(g.sock+".conf", []byte(watchConfig), 0o600); err != nil {
		return err
	}
	w, h := terminalSize(g.stdout)
	if w <= 0 || h <= 2 {
		w, h = 200, 50
	}
	if _, err := g.vt("new-session", "-d", "-s", "watch", "-n", "boot", "-x", strconv.Itoa(w), "-y", strconv.Itoa(h-2), "exec sleep 2147483647"); err != nil {
		return err
	}
	g.mu.Lock()
	err = g.updateLocked(true)
	g.mu.Unlock()
	if err != nil {
		g.kill()
		return err
	}
	cmd := exec.Command("tmux", "-S", g.sock, "attach-session", "-t", "watch")
	cmd.Env = cleanEnv()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = g.stdin, g.stdout, g.stdout
	if err := cmd.Start(); err != nil {
		g.kill()
		return err
	}
	g.cmd, g.exited, g.stop = cmd, make(chan struct{}), make(chan struct{})
	go func() {
		_ = cmd.Wait()
		g.mu.Lock()
		g.gone = true
		closed := g.closed
		g.mu.Unlock()
		close(g.exited)
		if !closed {
			fmt.Fprintln(g.notice, "follow: stopped watching; the run continues (Ctrl-C interrupts it).")
		}
	}()
	if err := g.waitClient(cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		<-g.exited
		g.kill()
		return err
	}
	// Leaving the viewer ends its server and every tile's client.
	_, _ = g.vt("set-option", "-t", "watch", "destroy-unattached", "on")
	go g.poll()
	return nil
}

func (g *gridWatcher) waitClient(pid int) error {
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case <-g.exited:
			return errors.New("terminal attachment ended before it became ready")
		default:
		}
		if out, err := g.vt("list-clients", "-F", "#{client_pid} #{client_name}"); err == nil {
			for _, line := range strings.Split(out, "\n") {
				if p, name, ok := strings.Cut(line, " "); ok && p == strconv.Itoa(pid) {
					g.client = name
					return nil
				}
			}
		}
		if time.Now().After(deadline) {
			return errors.New("terminal attachment did not become ready")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// loadShells reads the attempt's shells and their recorded window size; it
// reports whether new shells (an environment step may add some) appeared.
func (g *gridWatcher) loadShells() error {
	m, err := members(g.dir, g.root)
	if err != nil {
		return err
	}
	var names []string
	for _, ref := range m.Shells {
		names = append(names, ref.Name)
	}
	// The session's own main shell is rarely used by artifacts: show it last.
	sort.SliceStable(names, func(i, j int) bool { return names[j] == "main" && names[i] != "main" })
	for _, name := range names {
		if g.shells[name] != nil {
			continue
		}
		s, _, err := findShell(g.dir, name)
		if err != nil {
			continue
		}
		sh := &gridShell{name: name, session: tmuxSession(s), status: "waiting"}
		if out, err := tmux(g.root, "display-message", "-p", "-t", "="+sh.session+":", "#{window_width} #{window_height}"); err == nil {
			var ww, wh int
			if _, err := fmt.Sscanf(out, "%d %d", &ww, &wh); err == nil {
				g.tileW, g.tileH = max(g.tileW, ww), max(g.tileH, wh+1) // + the shell's own status line
			}
		}
		g.shells[name] = sh
		g.order = append(g.order, name)
	}
	if len(g.order) == 0 {
		return errors.New("the attempt has no shells to watch")
	}
	if g.tileW == 0 {
		g.tileW, g.tileH = 120, 29
	}
	return nil
}

func (g *gridWatcher) tileCommand(name string) string {
	return "exec env -u TMUX tmux -S " + shellQuote(filepath.Join(g.root.Runtime, "tmux.sock")) +
		" attach-session -f read-only,ignore-size -t " + shellQuote("="+g.shells[name].session)
}

// textCommand shows fixed text in a viewer pane, without a cursor.
func (g *gridWatcher) textCommand(name, text string) string {
	path := filepath.Join(g.root.Runtime, "watch-"+strings.TrimPrefix(name, "+")+".txt")
	_ = os.WriteFile(path, []byte("\x1b[?25l"+text), 0o600)
	return "cat " + shellQuote(path) + "; exec sleep 2147483647"
}

func (g *gridWatcher) mode(name string) string {
	sh := g.shells[name]
	return tileMode(tileState{active: name == g.active, failed: sh.failed, override: sh.override, ev: g.snap.Shells[name]})
}

func (g *gridWatcher) oneLine(name string) string {
	sh, ev := g.shells[name], g.snap.Shells[name]
	if ev != nil && len(ev.Checks) > 0 {
		var marks []string
		for _, c := range ev.Checks {
			marks = append(marks, statusMark(c.Status)+" "+c.ID)
		}
		suffix := ""
		if !g.snap.Final {
			suffix = " (preview)"
		}
		return statusColor(ev.Checks[0].Status) + name + " · " + strings.Join(marks, "  ") + suffix + ansiReset
	}
	return ansiDim + name + " · " + sh.status + ansiReset
}

// updateLocked lays the tiles out for the current modes and refreshes what
// each pane shows. The window is rebuilt only when the layout changes.
func (g *gridWatcher) updateLocked(force bool) error {
	w, h := 0, 0
	target := "watch:"
	if g.window != "" {
		target = g.window
	}
	if size, err := g.vt("display-message", "-p", "-t", target, "#{window_width} #{window_height}"); err == nil {
		_, _ = fmt.Sscanf(size, "%d %d", &w, &h)
	}
	if w == 0 || h == 0 {
		w, h = 200, 48
	}
	var big []tileItem
	var lines []string
	evidence := map[string][]string{}
	for _, name := range g.order {
		switch mode := g.mode(name); mode {
		case modeLive:
			prio := 2
			if name == g.active {
				prio = 4
			} else if g.shells[name].override == modeLive {
				prio = 3
			}
			big = append(big, tileItem{Name: name, Mode: mode, H: g.tileH, Prio: prio})
		case modeEvidence:
			text := renderEvidence(g.snap.Shells[name], g.snap.Final, g.tileW, g.tileH)
			evidence[name] = text
			big = append(big, tileItem{Name: name, Mode: mode, H: len(text), Prio: 1})
		default:
			lines = append(lines, g.oneLine(name))
		}
	}
	cols, hidden := planColumns(w, h, g.tileW, big, len(lines))
	g.hidden = hidden
	if len(hidden) > 0 {
		lines = append(lines, fmt.Sprintf("%s+%d not shown: %s · click here or Ctrl-b n%s", ansiDim, len(hidden), strings.Join(hidden, ", "), ansiReset))
	}
	var sig strings.Builder
	for _, col := range cols {
		for _, it := range col {
			fmt.Fprintf(&sig, "%s:%s:%d,", it.Name, it.Mode, it.H)
		}
		sig.WriteString("|")
	}
	if force || sig.String() != g.sig {
		if err := g.rebuildLocked(cols, w); err != nil {
			return err
		}
		g.sig = sig.String()
	}
	for _, col := range cols {
		for _, it := range col {
			pane := g.panes[it.Name]
			want := ""
			switch {
			case it.Name == watchSummaryTile:
				want = "text:" + strings.Join(lines, "\n")
			case it.Mode == modeLive:
				want = "live"
			default:
				want = "text:" + strings.Join(evidence[it.Name], "\n")
			}
			if g.content[it.Name] == want {
				continue
			}
			g.content[it.Name] = want
			cmd := g.tileCommand
			if text, ok := strings.CutPrefix(want, "text:"); ok {
				cmd = func(string) string { return g.textCommand(it.Name, text) }
			}
			_, _ = g.vt("set-option", "-p", "-t", pane, "@tile", it.Name, ";", "respawn-pane", "-k", "-t", pane, cmd(it.Name))
		}
	}
	g.renderLocked()
	return nil
}

// rebuildLocked builds a fresh window for the planned columns and replaces
// the previous one.
func (g *gridWatcher) rebuildLocked(cols [][]tileItem, w int) error {
	old := g.window
	win, err := g.vt("new-window", "-d", "-P", "-F", "#{window_id}", "-t", "watch:", "exec sleep 2147483647")
	if err != nil {
		return err
	}
	size, err := g.vt("display-message", "-p", "-t", win, "#{window_width} #{window_height}")
	if err != nil {
		return err
	}
	var h int
	if _, err := fmt.Sscanf(size, "%d %d", &w, &h); err != nil {
		return err
	}
	first, err := g.vt("display-message", "-p", "-t", win, "#{pane_id}")
	if err != nil {
		return err
	}
	g.panes, g.content = map[string]string{}, map[string]string{}
	// Columns left to right (the last takes the leftover width), then tiles
	// top to bottom (the last takes the leftover rows).
	colPanes := []string{first}
	cellW := w
	for c := 1; c < len(cols); c++ {
		right, err := g.vt("split-window", "-h", "-d", "-t", colPanes[c-1], "-l", strconv.Itoa(cellW-g.tileW-1), "-P", "-F", "#{pane_id}", "exec sleep 2147483647")
		if err != nil {
			return err
		}
		colPanes = append(colPanes, right)
		cellW -= g.tileW + 1
	}
	for c, col := range cols {
		cur, curH := colPanes[c], h-1
		for i, it := range col {
			g.panes[it.Name] = cur
			if i < len(col)-1 {
				below, err := g.vt("split-window", "-v", "-d", "-t", cur, "-l", strconv.Itoa(curH-it.H-1), "-P", "-F", "#{pane_id}", "exec sleep 2147483647")
				if err != nil {
					return err
				}
				cur, curH = below, curH-it.H-1
			}
		}
	}
	g.window = win
	if _, err := g.vt("select-window", "-t", win); err != nil {
		return err
	}
	if old != "" {
		_, _ = g.vt("kill-window", "-t", old)
	} else {
		_, _ = g.vt("kill-window", "-t", "watch:boot")
	}
	if pane := g.panes[g.active]; pane != "" {
		_, _ = g.vt("select-pane", "-t", pane)
	}
	return nil
}

// renderLocked writes the tile titles and the two ribbon lines.
func (g *gridWatcher) renderLocked() {
	args := []string{}
	for name, pane := range g.panes {
		active, label := "", ""
		if name == watchSummaryTile {
			label = "other shells · Ctrl-b n brings the next one up live"
		} else {
			sh := g.shells[name]
			label = name + " · " + sh.status
			switch g.mode(name) {
			case modeEvidence:
				label = name + " · evidence · Ctrl-b l live"
			case modeLive:
				if g.snap.Shells[name] != nil {
					label += " · Ctrl-b l evidence"
				}
			}
			if name == g.active {
				active, label = "1", "▶ "+label
			}
		}
		args = append(args, "set-option", "-p", "-t", pane, "@tile_active", active, ";",
			"set-option", "-p", "-t", pane, "@tile_label", label, ";")
	}
	line1, line2 := g.ribbon()
	args = append(args, "set-option", "-g", "@watch_line1", line1, ";", "set-option", "-g", "@watch_line2", line2)
	_, _ = g.vt(args...)
}

func (g *gridWatcher) ribbon() (string, string) {
	parts := []string{"▶ " + firstNonEmpty(g.title, "artifact run")}
	if g.head != "" {
		step := g.head
		if g.active != "" {
			step += " → " + g.active
		}
		parts = append(parts, step, "step "+shortDuration(time.Since(g.since)))
	} else {
		parts = append(parts, "starting")
	}
	if s := g.snap; s.Pass+s.Fail+s.Unknown+s.Pending > 0 {
		counts := fmt.Sprintf("checks %d✓ %d✗ %d? %d◇", s.Pass, s.Fail, s.Unknown, s.Pending)
		if !s.Final {
			counts += " (preview)"
		}
		parts = append(parts, counts)
	}
	parts = append(parts, "total "+shortDuration(time.Since(g.started)))
	return strings.Join(parts, "  │  "), g.intent
}

func shortDuration(d time.Duration) string {
	d = d.Round(time.Second)
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}

// cycleLocked brings the next shell that is not shown as a tile up live.
func (g *gridWatcher) cycleLocked() {
	var candidates []string
	for _, name := range g.order {
		if _, shown := g.panes[name]; !shown || g.mode(name) == modeLine {
			candidates = append(candidates, name)
		}
	}
	if len(candidates) == 0 {
		return
	}
	if prev := g.shells[g.cycled]; prev != nil && prev.override == modeLive {
		prev.override = ""
	}
	next := candidates[0]
	if i := slices.Index(g.order, g.cycled); i >= 0 {
		for _, name := range append(g.order[i+1:], g.order[:i+1]...) {
			if slices.Contains(candidates, name) {
				next = name
				break
			}
		}
	}
	g.cycled = next
	g.shells[next].override = modeLive
}

// toggleLocked flips a tile between its live shell and its evidence (or one
// line when nothing reads it).
func (g *gridWatcher) toggleLocked(name string) {
	sh := g.shells[name]
	if sh == nil {
		return
	}
	if g.mode(name) == modeLive {
		sh.override = modeLine
		if ev := g.snap.Shells[name]; ev != nil && len(ev.Checks) > 0 {
			sh.override = modeEvidence
		}
		return
	}
	sh.override = modeLive
}

// poll redraws the clock and handles keys, clicks and terminal resizes.
func (g *gridWatcher) poll() {
	tick := time.NewTicker(watchPoll)
	defer tick.Stop()
	for {
		select {
		case <-g.stop:
			return
		case <-g.exited:
			return
		case <-tick.C:
		}
		g.mu.Lock()
		if g.closed || g.gone {
			g.mu.Unlock()
			return
		}
		out, err := g.vt("display-message", "-p", "-c", g.client, "#{client_width}x#{client_height}\t#{@watch_cycle}\t#{@watch_toggle}")
		if err == nil {
			f := strings.Split(out, "\t")
			for len(f) < 3 {
				f = append(f, "")
			}
			changed := false
			if f[1] == "1" {
				_, _ = g.vt("set-option", "-gu", "@watch_cycle")
				g.cycleLocked()
				changed = true
			}
			if f[2] != "" {
				_, _ = g.vt("set-option", "-gu", "@watch_toggle")
				g.toggleLocked(f[2])
				changed = true
			}
			resized := g.size != "" && f[0] != g.size
			g.size = f[0]
			if changed || resized {
				_ = g.updateLocked(resized)
			}
		}
		g.renderLocked()
		g.mu.Unlock()
	}
}

func (g *gridWatcher) live() bool {
	return g.client != "" && !g.gone && !g.closed
}

func (g *gridWatcher) focus(shell, kind, label string) {
	g.mu.Lock()
	if !g.live() {
		g.mu.Unlock()
		return
	}
	dwell := g.dwell
	g.mu.Unlock()
	if dwell {
		// Let a just-submitted service show its start before moving on.
		time.Sleep(watchServiceDwell)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.live() {
		return
	}
	g.dwell = kind == "service"
	g.head, g.intent, _ = strings.Cut(label, ": ")
	g.since = time.Now()
	g.active = shell
	if shell != "" {
		if g.shells[shell] == nil {
			_ = g.loadShells()
		}
		if sh := g.shells[shell]; sh != nil {
			sh.status, sh.last, sh.override = "running "+kind, time.Now(), ""
		}
	}
	_ = g.updateLocked(false)
	if pane := g.panes[shell]; pane != "" {
		_, _ = g.vt("select-pane", "-t", pane)
	}
}

func (g *gridWatcher) done(shell, outcome string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if sh := g.shells[shell]; sh != nil && g.live() {
		sh.status, sh.failed = outcome, !strings.HasPrefix(outcome, "✓")
		_ = g.updateLocked(false)
	}
}

func (g *gridWatcher) evidence(snap evidenceSnapshot) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.live() || g.snap.Final || (!snap.Final && snap.Seq < g.snap.Seq) {
		return
	}
	g.snap = snap
	_ = g.updateLocked(false)
}

func (g *gridWatcher) kill() {
	_, _ = g.vt("kill-server")
	_ = os.Remove(g.sock)
	_ = os.Remove(g.sock + ".conf")
	if g.root.Runtime != "" {
		files, _ := filepath.Glob(filepath.Join(g.root.Runtime, "watch-*.txt"))
		for _, f := range files {
			_ = os.Remove(f)
		}
	}
}

func (g *gridWatcher) close(final string) {
	g.mu.Lock()
	if g.closed || g.client == "" {
		g.closed = true
		g.mu.Unlock()
		return
	}
	g.closed = true
	close(g.stop)
	gone := g.gone
	if !gone && final != "" {
		g.head, g.intent, g.active = "", "", ""
		_, _ = g.vt("set-option", "-g", "@watch_line1", "■ "+firstNonEmpty(g.title, "artifact run")+"  │  "+final+"  │  total "+shortDuration(time.Since(g.started)), ";",
			"set-option", "-g", "@watch_line2", "The report prints after the viewer detaches.")
	}
	g.mu.Unlock()
	if !gone {
		if final != "" {
			time.Sleep(watchFinalDwell)
		}
		_, _ = g.vt("detach-client", "-t", g.client)
	}
	select {
	case <-g.exited:
	case <-time.After(watchDetachWait):
		_ = g.cmd.Process.Kill()
		<-g.exited
	}
	g.kill()
	// The recorded server may outlive the run (keep-session, handoff, checkpoint).
	_, _ = tmux(g.root, "set-option", "-gwu", "window-size", ";", "set-option", "-gwu", "fill-character")
}

// watchLabel describes a step for the walkthrough ribbon.
func (r *attemptRunner) watchLabel(phase string, step artifactStep) string {
	art := r.art
	if r.scope == "environment" && r.envArt != nil {
		art = r.envArt
	}
	steps := art.Procedure
	if phase == "cleanup" {
		steps = art.Cleanup.Steps
	}
	pos := ""
	for i, s := range steps {
		if s.ID == step.ID {
			pos = fmt.Sprintf(" %d/%d", i+1, len(steps))
		}
	}
	text := step.Intent
	if len(text) > 400 {
		text = text[:397] + "..."
	}
	return fmt.Sprintf("[%s] %s%s %s %s: %s", r.watchScope(), phase, pos, step.Kind, step.ID, text)
}

func (r *attemptRunner) watchScope() string {
	if r.scope == "environment" || r.art.Kind == "environment" {
		return "environment"
	}
	return "scenario"
}

// watchShell is the shell a step acts in: an await watches its service's shell.
func (r *attemptRunner) watchShell(step artifactStep) string {
	switch step.Kind {
	case "checkpoint":
		return ""
	case "await":
		if target := r.findStep(step.Step); target != nil {
			return target.Shell
		}
	}
	return step.Shell
}

// watchStep focuses the viewer on the shell a step runs in.
func (r *attemptRunner) watchStep(phase string, step artifactStep) {
	if r.viewer == nil {
		return
	}
	r.viewer.focus(r.watchShell(step), step.Kind, r.watchLabel(phase, step))
}

// watchDone tells the viewer how a step ended in its shell, then previews
// the checks that step made ready.
func (r *attemptRunner) watchDone(step artifactStep, rec stepRecord) {
	if r.viewer == nil {
		return
	}
	if shell := r.watchShell(step); shell != "" {
		mark := map[string]string{"pass": "✓", "fail": "✗", "unknown": "?"}[rec.Status]
		r.viewer.done(shell, strings.TrimSpace(fmt.Sprintf("%s %s %s: %s", mark, step.Kind, step.ID, rec.Reason)))
	}
	r.watchPreview()
}

var watchPreviewSeq atomic.Int64

// previewQueue runs one preview at a time; a preview asked for meanwhile
// replaces any waiting one, so only the latest state is judged next.
type previewQueue struct {
	mu      sync.Mutex
	running bool
	next    func()
}

var watchPreviews previewQueue

func (q *previewQueue) submit(job func()) {
	q.mu.Lock()
	if q.running {
		q.next = job
		q.mu.Unlock()
		return
	}
	q.running = true
	q.mu.Unlock()
	go func() {
		for {
			job()
			q.mu.Lock()
			if q.next == nil {
				q.running = false
				q.mu.Unlock()
				return
			}
			job, q.next = q.next, nil
			q.mu.Unlock()
		}
	}()
}

// watchPreview judges, in the background and on a copy of the attempt
// state, every check whose steps have run. Previews go only to the viewer.
func (r *attemptRunner) watchPreview() {
	state := *r.state
	state.Steps = append([]stepRecord(nil), r.state.Steps...)
	state.Sources = map[string]networkSourceState{}
	for k, v := range r.state.Sources {
		state.Sources[k] = v
	}
	if r.state.Env != nil {
		env := *r.state.Env
		state.Env = &env
	}
	art, envArt, self, viewer := r.art, r.envArt, r.self, r.viewer
	seq := watchPreviewSeq.Add(1)
	watchPreviews.submit(func() {
		defer func() { _ = recover() }() // a preview must never disturb the run
		snap := buildEvidence(context.Background(), self, art, envArt, &state, nil, nil)
		snap.Seq = seq
		viewer.evidence(snap)
	})
}

// watchEvaluate shows that the run is judging its expectations.
func (r *attemptRunner) watchEvaluate() {
	if r.viewer == nil {
		return
	}
	n := len(r.art.Expectations)
	if r.envArt != nil {
		n += len(r.envArt.Expectations)
	}
	r.viewer.focus("", "evaluate", fmt.Sprintf("[%s] evaluate: judging %d expectation(s) against the retained evidence", r.watchScope(), n))
}

// closeViewer shows the report's own statuses, then detaches the viewer
// with the attempt's outcome.
func (r *attemptRunner) closeViewer() {
	if r.viewer == nil {
		return
	}
	if r.report.Verdict != "" {
		final, envFinal := map[string]string{}, map[string]string{}
		for _, e := range r.report.Expectations {
			final[e.ID] = e.Status
		}
		if r.report.Environment != nil {
			for _, e := range r.report.Environment.Expectations {
				envFinal[e.ID] = e.Status
			}
		}
		func() {
			defer func() { _ = recover() }()
			snap := buildEvidence(context.Background(), r.self, r.art, r.envArt, r.state, final, envFinal)
			snap.Seq = watchPreviewSeq.Add(1)
			r.viewer.evidence(snap)
		}()
	}
	final := "finished: " + strings.ToUpper(firstNonEmpty(r.report.Verdict, r.report.Execution))
	switch r.report.Execution {
	case "handoff":
		final = "handed off (verdict " + firstNonEmpty(r.report.Verdict, "pending") + "); detaching, the session stays live"
	case "awaiting_human":
		final = "awaiting a human checkpoint; detaching, the session stays live"
	}
	r.viewer.close(final)
}

// startViewer attaches the viewer once the session and its shells exist. A
// viewer that cannot attach is dropped; the run goes on headless.
func (r *attemptRunner) startViewer() {
	if r.viewer == nil || r.state.SessionDir == "" {
		return
	}
	if err := r.viewer.start(r.state.SessionDir, r.art.ID); err != nil {
		fmt.Fprintln(r.stderr, "follow: cannot watch this run:", err)
		r.viewer = nil
	}
}
