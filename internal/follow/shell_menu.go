package follow

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// Ctrl-b s: run-shell expands the formats; the helper reports errors itself.
const shellMenuBinding = "run-shell -b \"#{q:@follow_mark_runtime}/recorder _shell-menu-open #{q:@follow_mark_runtime}/evidence #{q:client_name} #{client_readonly} #{q:pane_current_path} >/dev/null 2>&1\""

// shellMenuRequest is private popup input; the popup answers with an action.
type shellMenuRequest struct {
	Dir      string `json:"dir"`
	Client   string `json:"client"`
	ReadOnly bool   `json:"read_only"`
	Cwd      string `json:"cwd"`
	Action   string `json:"action"`
}

type shellMenuAction struct {
	Switch string `json:"switch,omitempty"`
}

type shellMenuRow struct {
	Name, ID, Process, Recording string
	Bytes                        int64
	Current, Managed             bool
	Session                      Session
	Dir                          string
}

// sessionRootDir resolves a shell's evidence directory to its recording's root.
func sessionRootDir(dir string) (string, error) {
	s, err := loadSession(dir)
	if err != nil {
		return "", err
	}
	if s.ParentID == "" {
		return dir, nil
	}
	root := filepath.Dir(filepath.Dir(dir))
	parent, err := loadSession(root)
	if err != nil || parent.ID != s.ParentID {
		return "", errors.New("shell is not a member of a readable recording")
	}
	return root, nil
}

// runShellMenu is started by the Ctrl-b s binding. It shows the popup on the
// invoking client, then performs any switch after the popup has closed.
func runShellMenu(args []string) error {
	err := runShellMenuOpen(args)
	if err != nil && len(args) >= 2 {
		// The binding discards stderr, so tell the person why nothing opened.
		if evidence, e := filepath.EvalSymlinks(args[0]); e == nil {
			if s, e := loadSession(evidence); e == nil {
				_, _ = tmux(s, "display-message", "-c", args[1], "Follow shells: "+err.Error())
			}
		}
	}
	return err
}

func runShellMenuOpen(args []string) error {
	// The working directory is optional: tmux expands pane_current_path to
	// nothing in a dead pane, which is exactly when the menu is needed.
	if len(args) != 3 && len(args) != 4 {
		return errors.New("invalid shell menu invocation")
	}
	evidence, err := filepath.EvalSymlinks(args[0])
	if err != nil {
		return err
	}
	dir, err := sessionRootDir(evidence)
	if err != nil {
		return err
	}
	s, err := loadSession(dir)
	if err != nil {
		return err
	}
	temp, err := os.MkdirTemp(s.Runtime, "shells-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	cwd := s.Cwd
	if len(args) == 4 && args[3] != "" {
		cwd = args[3]
	}
	request := shellMenuRequest{Dir: dir, Client: args[1], ReadOnly: args[2] == "1", Cwd: cwd, Action: filepath.Join(temp, "action.json")}
	requestPath := filepath.Join(temp, "request.json")
	if err := atomicJSON(requestPath, request); err != nil {
		return err
	}
	cmd := tmuxCommand(context.Background(), s, "display-popup", "-c", request.Client, "-E", "-d", s.Runtime, "-w", "70%", "-h", "60%", "-T", "Follow shells", "./recorder", "_shell-menu", requestPath)
	if err := cmd.Run(); err != nil {
		return err
	}
	var action shellMenuAction
	if readJSON(request.Action, &action) != nil || action.Switch == "" {
		return nil
	}
	target, _, err := findShell(dir, action.Switch)
	if err == nil {
		err = switchClientTo(target, request.Client, request.ReadOnly)
	}
	if err != nil {
		_, _ = tmux(s, "display-message", "-c", request.Client, "Follow: "+err.Error())
	}
	return nil
}

func shellMenuRows(dir, client string) ([]shellMenuRow, error) {
	parent, err := loadSession(dir)
	if err != nil {
		return nil, err
	}
	m, err := members(dir, parent)
	if err != nil {
		return nil, err
	}
	current, _ := tmux(parent, "display-message", "-p", "-c", client, "#{session_name}")
	rows := []shellMenuRow{}
	for _, ref := range m.Shells {
		child, err := loadMember(dir, parent, ref)
		if err != nil {
			return nil, err
		}
		i, err := inspectSingle(memberDir(dir, ref), false)
		if err != nil {
			return nil, err
		}
		rows = append(rows, shellMenuRow{Name: ref.Name, ID: ref.ID, Process: shellProcess(child), Recording: i.State, Bytes: i.Bytes,
			Current: strings.TrimSpace(current) == tmuxSession(child), Managed: child.Managed, Session: child, Dir: memberDir(dir, ref)})
	}
	return rows, nil
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// shellMenu is the popup UI. It never writes to a recorded shell.
func shellMenu(requestPath string, stdin *os.File, stdout io.Writer) error {
	var request shellMenuRequest
	if err := readJSON(requestPath, &request); err != nil {
		return err
	}
	term, restore, err := openMarkTerminal(stdin, stdout)
	if err != nil {
		return err
	}
	defer restore()
	rows, err := shellMenuRows(request.Dir, request.Client)
	if err != nil {
		return err
	}
	selected := 0
	for i, r := range rows {
		if r.Current {
			selected = i
		}
	}
	message := ""
	refresh := func() {
		if fresh, err := shellMenuRows(request.Dir, request.Client); err == nil {
			rows = fresh
		} else {
			message = err.Error()
		}
		selected = min(selected, len(rows)-1)
	}
	choose := func(r shellMenuRow) error {
		return atomicJSON(request.Action, shellMenuAction{Switch: r.ID})
	}
	for {
		lines := []string{"Follow shells", ""}
		nameWidth := 4
		for _, r := range rows {
			nameWidth = max(nameWidth, utf8.RuneCountInString(r.Name))
		}
		for i, r := range rows {
			cursor, current := "  ", " "
			if i == selected {
				cursor = "> "
			}
			if r.Current {
				current = "*"
			}
			kind := ""
			if r.Managed {
				kind = "  agent: view only"
			}
			lines = append(lines, fmt.Sprintf("%s%s %d  %-*s  %-8s %-10s %10s%s", cursor, current, i+1, nameWidth, r.Name, r.Process, r.Recording, humanBytes(r.Bytes), kind))
		}
		lines = append(lines, "", "Enter/1-9 switch   n new shell   x terminate   r refresh   q/Esc close", "* = this terminal's current shell; agent shells are view only (Ctrl-b m comments)")
		if message != "" {
			lines = append(lines, "", message)
		}
		term.screen(lines)
		key, err := term.key()
		if err != nil {
			return err
		}
		message = ""
		switch {
		case key == "q" || key == "\x1b" || key == "\x03":
			return nil
		case key == "\x1b[A" || key == "k":
			selected = max(0, selected-1)
		case key == "\x1b[B" || key == "j":
			selected = min(len(rows)-1, selected+1)
		case key == "r":
			refresh()
		case key == "\r" || key == "\n" || len(key) == 1 && key[0] >= '1' && key[0] <= '9':
			i := selected
			if key[0] >= '1' && key[0] <= '9' {
				if i = int(key[0] - '1'); i >= len(rows) {
					continue
				}
				selected = i
			}
			if rows[i].Current {
				return nil
			}
			return choose(rows[i])
		case key == "n":
			if request.ReadOnly {
				message = "Read-only viewers cannot create shells."
				continue
			}
			name, ok, err := menuInput(term, "New shell name (letters, digits, - _ .):", "")
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			cwd, ok, err := menuInput(term, "Working directory for "+name+":", request.Cwd)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			if info, err := os.Stat(cwd); err != nil || !info.IsDir() {
				message = fmt.Sprintf("Directory %q does not exist.", cwd)
				continue
			}
			if err := validateAlias(name); err != nil {
				message = "Invalid name: " + err.Error()
				continue
			}
			s, err := newShellMode(request.Dir, name, cwd, []string{"bash", "-i"}, false)
			if err != nil {
				message = "Cannot create shell: " + err.Error()
				continue
			}
			return atomicJSON(request.Action, shellMenuAction{Switch: s.ID})
		case key == "x":
			r := rows[selected]
			switch {
			case request.ReadOnly:
				message = "Read-only viewers cannot terminate shells."
			case r.Current:
				message = "Switch to another shell before terminating this one."
			case r.Name == "main":
				message = "The main shell closes with the whole recording: use follow terminate."
			case r.Process != "running":
				message = r.Name + " is not running."
			default:
				term.screen(append(lines[:len(lines):len(lines)], "", fmt.Sprintf("Terminate shell %s? Its recording is kept; its processes are closed. y/N", r.Name)))
				answer, err := term.key()
				if err != nil {
					return err
				}
				if answer != "y" && answer != "Y" {
					continue
				}
				if err := terminateShell(request.Dir, r.Dir); err != nil {
					message = "Terminate failed: " + err.Error()
				} else {
					message = "Terminated " + r.Name + "; evidence retained."
				}
				refresh()
			}
		}
	}
}

// menuInput edits one line in the popup. Escape cancels.
func menuInput(term *markTerminal, prompt, value string) (string, bool, error) {
	for {
		term.screen([]string{"Follow shells", "", prompt, "> " + value + "_", "", "Enter confirm   Esc cancel"})
		key, err := term.key()
		if err != nil {
			return "", false, err
		}
		switch {
		case key == "\x1b" || key == "\x03":
			return "", false, nil
		case key == "\r" || key == "\n":
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			return value, true, nil
		case key == "\x7f" || key == "\b":
			if value != "" {
				_, size := utf8.DecodeLastRuneInString(value)
				value = value[:len(value)-size]
			}
		case key == "\x1b[200~":
			text, _, err := term.paste()
			if err != nil {
				return "", false, err
			}
			value += strings.Map(func(r rune) rune {
				if r < 32 || r == 127 {
					return -1
				}
				return r
			}, text)
		case len(key) >= 1 && key[0] >= 32 && key[0] != 127 && !strings.HasPrefix(key, "\x1b"):
			if len(value) < 4096 {
				value += key
			}
		}
	}
}

// viewLine drops control characters and crops captured text to width cells.
func viewLine(line string, width int) string {
	line = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return -1
		}
		return r
	}, line)
	var b strings.Builder
	used := 0
	for g := uniseg.NewGraphemes(line); g.Next(); {
		w := g.Width()
		if used+w > width {
			break
		}
		b.WriteString(g.Str())
		used += w
	}
	return b.String()
}
