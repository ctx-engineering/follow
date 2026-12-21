package follow

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Evidence views show, per shell, only what the attempt's checks look at.
// They are built from the same evaluator the report uses, in its live mode
// while the run goes on ("previews"), and from the report's own statuses at
// the end. Nothing here is ever written to the report or the evidence.

const (
	evidenceContext  = 1  // dim lines around a matched line
	evidenceTail     = 10 // last lines of a step shown for a failed check
	evidenceExitTail = 3  // last lines shown with an exit-status check
	evidenceMaxMatch = 3  // matched places shown per check
)

type evidenceLine struct {
	Kind string // match, context, detail, tail
	Text string
}

type evidenceCheck struct {
	ID     string
	Status string // pass, fail, unknown, pending
	Reason string
	Lines  []evidenceLine
}

type shellEvidence struct {
	Checks []evidenceCheck
	Lines  int // lines the shell has printed so far
}

type evidenceSnapshot struct {
	Seq                          int64
	Final                        bool
	Shells                       map[string]*shellEvidence
	Pass, Fail, Unknown, Pending int
}

// checkSteps lists the steps a check reads, in order, without duplicates.
func checkSteps(c *artifactCheck) []string {
	var out []string
	var walk func(c *artifactCheck)
	walk = func(c *artifactCheck) {
		if c.Step != "" && !slices.Contains(out, c.Step) {
			out = append(out, c.Step)
		}
		for i := range c.Checks {
			walk(&c.Checks[i])
		}
	}
	walk(c)
	return out
}

func checkHas(c *artifactCheck, typ string) bool {
	if c.Type == typ {
		return true
	}
	for i := range c.Checks {
		if checkHas(&c.Checks[i], typ) {
			return true
		}
	}
	return false
}

func checkLeaves(c *artifactCheck) []*artifactCheck {
	if c.Type != "all" {
		return []*artifactCheck{c}
	}
	var out []*artifactCheck
	for i := range c.Checks {
		out = append(out, checkLeaves(&c.Checks[i])...)
	}
	return out
}

// matchLines marks the lines covered by byte ranges of text, with context.
func matchLines(text string, ranges [][2]int) []evidenceLine {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	starts := make([]int, len(lines))
	pos := 0
	for i, l := range lines {
		starts[i] = pos
		pos += len(l) + 1
	}
	lineOf := func(off int) int {
		i := 0
		for i+1 < len(starts) && starts[i+1] <= off {
			i++
		}
		return i
	}
	kind := map[int]string{}
	for _, r := range ranges {
		a, b := lineOf(r[0]), lineOf(max(r[0], r[1]-1))
		for i := a; i <= b; i++ {
			kind[i] = "match"
		}
		for i := a - evidenceContext; i <= b+evidenceContext; i++ {
			if i >= 0 && i < len(lines) && kind[i] == "" {
				kind[i] = "context"
			}
		}
	}
	var out []evidenceLine
	last := -1
	for i := range lines {
		if kind[i] == "" {
			continue
		}
		if last >= 0 && i > last+1 {
			out = append(out, evidenceLine{"context", "···"})
		}
		out = append(out, evidenceLine{kind[i], lines[i]})
		last = i
	}
	return out
}

func tailLines(text string, n int) []evidenceLine {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	var out []evidenceLine
	for _, l := range lines {
		out = append(out, evidenceLine{"tail", l})
	}
	return out
}

// lastJSONLine returns the byte range of the line lastJSONObject would parse.
func lastJSONLine(text string) (int, int, bool) {
	lines := strings.Split(text, "\n")
	pos := len(text)
	for i := len(lines) - 1; i >= 0; i-- {
		pos -= len(lines[i])
		if _, ok := lastJSONObject(lines[i]); ok {
			return pos, pos + len(lines[i]), true
		}
		pos--
	}
	return 0, 0, false
}

func assertLines(doc any, asserts []artifactAssert, vars map[string]any, prefix string) []evidenceLine {
	var out []evidenceLine
	for _, as := range asserts {
		got, found := jsonLookup(doc, as.Path)
		mark := "✓"
		if problems, err := assertJSON(doc, []artifactAssert{as}, vars); err != nil || len(problems) > 0 {
			mark = "✗"
		}
		actual := "missing"
		if found {
			actual = jsonText(got)
		}
		want := ""
		switch {
		case as.Exists != nil:
			want = fmt.Sprintf("exists=%v", *as.Exists)
		case as.Contains != "":
			text, err := expandText(as.Contains, vars)
			if err != nil {
				text = as.Contains
			}
			want = "contains " + text
		default:
			v := as.Equals
			if str, ok := v.(string); ok {
				if expanded, err := expandValue(str, vars); err == nil {
					v = expanded
				}
			}
			want = "= " + jsonText(v)
		}
		out = append(out, evidenceLine{"detail", fmt.Sprintf("%s %s%s = %s   (expected %s)", mark, prefix, as.Path, actual, want)})
	}
	return out
}

// leafLines describes what one non-compound check looks at.
func leafLines(ev *evaluator, c *artifactCheck, status string) []evidenceLine {
	switch c.Type {
	case "output":
		text, _, bad := ev.stepOutput(c)
		if bad != nil {
			return []evidenceLine{{"detail", bad.Reason}}
		}
		var out []evidenceLine
		switch {
		case c.Contains != "":
			want, err := expandText(c.Contains, ev.vars)
			if err == nil && want != "" {
				var ranges [][2]int
				for from := 0; len(ranges) < evidenceMaxMatch; {
					i := strings.Index(text[from:], want)
					if i < 0 {
						break
					}
					ranges = append(ranges, [2]int{from + i, from + i + len(want)})
					from += i + len(want)
				}
				out = append(out, evidenceLine{"detail", fmt.Sprintf("output of %s contains %q", c.Step, want)})
				out = append(out, matchLines(text, ranges)...)
			}
		case c.Regex != "":
			out = append(out, evidenceLine{"detail", fmt.Sprintf("output of %s matches /%s/", c.Step, c.Regex)})
			if re, err := regexp.Compile(c.Regex); err == nil {
				var ranges [][2]int
				for _, m := range re.FindAllStringIndex(text, evidenceMaxMatch) {
					ranges = append(ranges, [2]int{m[0], m[1]})
				}
				out = append(out, matchLines(text, ranges)...)
			}
		default:
			if a, b, ok := lastJSONLine(text); ok {
				out = append(out, matchLines(text, [][2]int{{a, b}})...)
				doc, _ := lastJSONObject(text[a:b])
				out = append(out, assertLines(doc, c.JSON, ev.vars, "")...)
			} else {
				out = append(out, evidenceLine{"detail", fmt.Sprintf("output of %s has no JSON line", c.Step)})
			}
		}
		if status != "pass" {
			// The last lines, minus those already shown above.
			shown := map[string]bool{}
			for _, l := range out {
				shown[l.Text] = true
			}
			for _, l := range tailLines(text, evidenceTail) {
				if !shown[l.Text] {
					out = append(out, l)
				}
			}
		}
		return out
	case "exit_status":
		rec := ev.step(c.Step)
		if rec == nil || rec.ExitStatus == nil || c.Equals == nil {
			return []evidenceLine{{"detail", fmt.Sprintf("step %s has no recorded exit", c.Step)}}
		}
		out := []evidenceLine{{"detail", fmt.Sprintf("%s exit %d (expected %d)", map[bool]string{true: "✓", false: "✗"}[*rec.ExitStatus == *c.Equals], *rec.ExitStatus, *c.Equals)}}
		if rec.ShellID != "" {
			if data, _, _, err := commandOutput(ev.shellDir(rec.ShellID), rec.RequestID); err == nil {
				n := evidenceExitTail
				if status != "pass" {
					n = evidenceTail
				}
				out = append(out, tailLines(stripTerminalControls(string(data)), n)...)
			}
		}
		return out
	case "network":
		src, ok := ev.state.Sources[c.Source]
		if !ok {
			return []evidenceLine{{"detail", "network source " + c.Source + " was never started"}}
		}
		exchanges, err := ev.networkExchanges(src)
		if err != nil {
			return []evidenceLine{{"detail", err.Error()}}
		}
		out := []evidenceLine{{"detail", fmt.Sprintf("HTTP %s %s on %s", c.Method, c.Path, c.Source)}}
		shown := 0
		for _, x := range exchanges {
			u, perr := url.Parse(x.URL)
			if perr != nil || x.Method != c.Method || u.Path != c.Path {
				continue
			}
			if shown++; shown > evidenceMaxMatch {
				break
			}
			resp := "no response yet"
			if x.HasResp {
				resp = fmt.Sprint(x.Status)
			}
			out = append(out, evidenceLine{"match", fmt.Sprintf("%s %s -> %s", x.Method, x.URL, resp)})
			if doc, ok := parseBodyJSON(x.ReqBody); ok && len(c.Request) > 0 {
				out = append(out, assertLines(doc, c.Request, ev.vars, "request.")...)
			}
			if doc, ok := parseBodyJSON(x.RespBody); ok && len(c.Response) > 0 {
				out = append(out, assertLines(doc, c.Response, ev.vars, "response.")...)
			}
		}
		if shown == 0 {
			out = append(out, evidenceLine{"detail", "no matching exchange captured yet"})
		}
		return out
	case "logs_same":
		return []evidenceLine{{"detail", "logs are compared with the accepted baseline when the recording stops"}}
	}
	return nil
}

type evidenceScope struct {
	scope string
	art   *artifactV1
	vars  map[string]any
	final map[string]string // expectation ID -> official status, at the end
}

// buildEvidence judges (or, with final statuses, describes) every expectation
// whose steps have all run, and files each under the shells it reads.
func buildEvidence(ctx context.Context, self string, art, envArt *artifactV1, state *attemptState, final, envFinal map[string]string) evidenceSnapshot {
	snap := evidenceSnapshot{Final: final != nil, Shells: map[string]*shellEvidence{}}
	base := placeholderValues(state)
	scopes := []evidenceScope{{"", art, base, final}}
	if envArt != nil {
		scopes = append([]evidenceScope{{"environment", envArt, environmentValues(state, base), envFinal}}, scopes...)
	}
	shellIDs := map[string]string{}
	for _, sc := range scopes {
		ev := &evaluator{ctx: ctx, self: self, art: sc.art, state: state, scope: sc.scope, live: !snap.Final || !state.Stopped,
			vars: sc.vars, hashes: map[string]string{}, shell: map[string]string{}}
		for _, e := range sc.art.Expectations {
			if e.Check == nil {
				continue
			}
			steps := checkSteps(e.Check)
			ready := true
			var homes []string
			for _, id := range steps {
				rec := ev.step(id)
				if rec == nil {
					ready = false
					continue
				}
				if rec.Shell != "" && !slices.Contains(homes, rec.Shell) {
					homes = append(homes, rec.Shell)
					shellIDs[rec.Shell] = rec.ShellID
				}
			}
			status := ""
			switch {
			case snap.Final:
				status = firstNonEmpty(sc.final[e.ID], "unknown")
			case !ready:
				status = "pending"
			case e.Check.Type == "logs_same":
				status = "pending"
			default:
				status = ev.run(e.Check).Status
				if status == "unknown" && checkHas(e.Check, "logs_same") {
					status = "pending"
				}
			}
			switch status {
			case "pass":
				snap.Pass++
			case "fail":
				snap.Fail++
			case "pending":
				snap.Pending++
			default:
				snap.Unknown++
			}
			if !ready && !snap.Final {
				continue
			}
			for _, home := range homes {
				ec := evidenceCheck{ID: e.ID, Status: status, Reason: e.Expect}
				for _, leaf := range checkLeaves(e.Check) {
					if leaf.Step != "" {
						if rec := ev.step(leaf.Step); rec == nil || rec.Shell != home {
							continue
						}
					}
					leafStatus := status
					if !snap.Final && leaf.Type != "logs_same" {
						leafStatus = ev.run(leaf).Status
					}
					ec.Lines = append(ec.Lines, leafLines(ev, leaf, leafStatus)...)
				}
				sh := snap.Shells[home]
				if sh == nil {
					sh = &shellEvidence{}
					snap.Shells[home] = sh
				}
				sh.Checks = append(sh.Checks, ec)
			}
		}
	}
	for name, sh := range snap.Shells {
		if id := shellIDs[name]; id != "" && state.SessionDir != "" {
			sh.Lines = countLines(filepath.Join(state.SessionDir, "shells", id, "output.bin"))
		}
	}
	return snap
}

// countLines counts newlines in a file without holding it in memory.
func countLines(path string) int {
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	defer f.Close()
	n, buf := 0, make([]byte, 64<<10)
	for {
		k, err := f.Read(buf)
		n += bytes.Count(buf[:k], []byte("\n"))
		if err != nil {
			return n
		}
	}
}

// allPass reports whether every check of a shell passed.
func (s *shellEvidence) allPass() bool {
	if s == nil || len(s.Checks) == 0 {
		return false
	}
	for _, c := range s.Checks {
		if c.Status != "pass" {
			return false
		}
	}
	return true
}

func statusMark(status string) string {
	switch status {
	case "pass":
		return "✓"
	case "fail":
		return "✗"
	case "pending":
		return "◇"
	}
	return "?"
}

const (
	ansiReset = "\x1b[0m"
	ansiDim   = "\x1b[2m"
	ansiBold  = "\x1b[1m"
)

func statusColor(status string) string {
	switch status {
	case "pass":
		return "\x1b[32m"
	case "fail":
		return "\x1b[31m"
	case "pending":
		return "\x1b[33m"
	}
	return "\x1b[35m"
}

func clip(s string, width int) string {
	s = strings.ReplaceAll(s, "\t", "    ")
	r := []rune(s)
	if width > 1 && len(r) > width {
		return string(r[:width-1]) + "…"
	}
	return s
}

// renderEvidence draws a shell's evidence view as terminal text, at most
// height lines of at most width columns.
func renderEvidence(sh *shellEvidence, final bool, width, height int) []string {
	var out []string
	add := func(style, text string) { out = append(out, style+clip(text, width)+ansiReset) }
	shown := 0
	for _, c := range sh.Checks {
		label := statusMark(c.Status) + " " + c.ID
		if !final && c.Status != "pending" {
			label += "  (preview)"
		}
		add(ansiBold+statusColor(c.Status), label+"  "+c.Reason)
		for _, l := range c.Lines {
			switch l.Kind {
			case "match":
				add(statusColor(c.Status)+ansiBold, "  ▌ "+l.Text)
				shown++
			case "context":
				add(ansiDim, "    "+l.Text)
				shown++
			case "tail":
				add(ansiDim, "  │ "+l.Text)
				shown++
			default:
				add("", "    "+l.Text)
			}
		}
	}
	footer := fmt.Sprintf("··· %d other lines hidden · Ctrl-b l shows the live shell", max(0, sh.Lines-shown))
	if height > 0 && len(out)+1 > height {
		out = append(out[:max(0, height-2)], ansiDim+"  … (more evidence; Ctrl-b l for the live shell)"+ansiReset)
	}
	return append(out, ansiDim+clip(footer, width)+ansiReset)
}
