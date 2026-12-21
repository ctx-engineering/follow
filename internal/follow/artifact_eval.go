package follow

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const maxCheckOutput = 64 << 10

type checkResult struct {
	Status   string
	Reason   string
	Evidence []evidenceRef
}

func pass(reason string, refs ...evidenceRef) checkResult {
	return checkResult{"pass", reason, refs}
}
func failed(reason string, refs ...evidenceRef) checkResult {
	return checkResult{"fail", reason, refs}
}
func unknown(reason string, refs ...evidenceRef) checkResult {
	return checkResult{"unknown", reason, refs}
}

type evaluator struct {
	scope  string // step scope: "" for the main artifact, "environment"
	live   bool   // environment handoff: the recording is still growing
	ctx    context.Context
	self   string
	art    *artifactV1
	state  *attemptState
	vars   map[string]any
	hashes map[string]string
	shell  map[string]string // shell ID -> integrity problem, "" when verified
}

// evaluateAttempt is a pure function of the manifest, the attempt's step
// records and retained Follow evidence: `run` and `eval` share it, so offline
// re-evaluation never re-executes the workflow.
func evaluateAttempt(ctx context.Context, self string, art *artifactV1, state *attemptState, report *artifactRunReport) {
	evaluateAttemptMode(ctx, self, art, state, report, false)
}

// evaluateWithEnvironment also judges a referenced environment. A scenario
// cannot pass unless its environment passed.
func evaluateWithEnvironment(ctx context.Context, self string, art, envArt *artifactV1, state *attemptState, report *artifactRunReport) {
	evaluateAttemptMode(ctx, self, art, state, report, false)
	if envArt == nil {
		return
	}
	evaluateEnvironment(ctx, self, envArt, state, report, false)
	if report.Verdict == "passed" && report.Environment.Verdict != "passed" {
		report.Verdict = "unknown"
	}
}

func evaluateAttemptMode(ctx context.Context, self string, art *artifactV1, state *attemptState, report *artifactRunReport, live bool) {
	ev := &evaluator{live: live, ctx: ctx, self: self, art: art, state: state, vars: placeholderValues(state), hashes: map[string]string{}, shell: map[string]string{}}
	report.Expectations = report.Expectations[:0]
	var failures, unknowns int
	for _, e := range art.Expectations {
		var res reportExpectation
		switch {
		case report.Execution == "blocked":
			res = reportExpectation{ID: e.ID, Status: "unknown", DecidedBy: "runner", Reason: "run blocked before the workflow could be observed"}
		case e.Check == nil:
			res = reportExpectation{ID: e.ID, Status: "unknown", DecidedBy: "agent", Reason: "no machine check declared", Needs: "agent judgment of: " + e.Expect}
			report.Needs = appendUnique(report.Needs, e.ID)
		default:
			c := ev.run(e.Check)
			res = reportExpectation{ID: e.ID, Status: c.Status, DecidedBy: "check", Reason: c.Reason, Evidence: c.Evidence}
		}
		switch res.Status {
		case "fail":
			failures++
		case "unknown":
			unknowns++
		}
		report.Expectations = append(report.Expectations, res)
	}
	report.Capture = ev.capture()
	switch {
	case report.Execution == "interrupted":
		report.Verdict = "interrupted"
	case report.Execution == "blocked":
		// A blocked run never observed the product, so it can say nothing about it.
		report.Verdict = "unknown"
	case failures > 0 || report.ProcedureStatus == "deviated" || report.Cleanup.Status == "failed":
		report.Verdict = "failed"
	case unknowns > 0 || report.Execution != "completed" && report.Execution != "evaluated" && report.Execution != "handoff":
		report.Verdict = "unknown"
	default:
		report.Verdict = "passed"
	}
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

func (ev *evaluator) capture() reportCapture {
	c := reportCapture{Integrity: "verified", Completeness: "scoped"}
	if ev.live || !ev.state.Stopped || ev.state.SessionDir == "" {
		return reportCapture{Integrity: "unverified", Completeness: "unverified", Limitations: []string{"recording is not finalized, so integrity is unverified"}}
	}
	for name, id := range ev.state.Shells {
		if problem := ev.shellIntegrity(id); problem != "" {
			c.Integrity = "failed"
			c.Limitations = append(c.Limitations, fmt.Sprintf("shell %s: %s", name, problem))
		}
	}
	for _, src := range ev.state.Sources {
		if _, err := ev.networkExchanges(src); err != nil {
			c.Integrity = "failed"
			c.Limitations = append(c.Limitations, fmt.Sprintf("network source %s: %v", src.Name, err))
		}
	}
	c.Limitations = append(c.Limitations,
		"Command output is attributed by event order between a managed command's start and return; managed shells serialize commands.",
		"HTTP evidence covers only the explicitly routed sources declared by the artifact.")
	return c
}

func (ev *evaluator) shellDir(id string) string {
	return filepath.Join(ev.state.SessionDir, "shells", id)
}

// shellIntegrity returns "" when the shell's finalized evidence verifies.
func (ev *evaluator) shellIntegrity(id string) string {
	if v, ok := ev.shell[id]; ok {
		return v
	}
	problem := ""
	switch {
	case id == "":
		problem = "shell ID unknown"
	case !ev.state.Stopped && !ev.live:
		problem = "recording not stopped"
	default:
		insp, err := inspectSingle(ev.shellDir(id), false)
		switch {
		case err != nil:
			problem = err.Error()
		case ev.live && insp.Integrity == "unfinalized":
			// A live handoff cannot be finalized yet. The retained events are
			// readable; the verdict stays labelled unverified and the
			// authoritative one comes from `follow artifact eval` after teardown.
		case insp.Integrity != "verified" || insp.Completeness != "verified":
			problem = fmt.Sprintf("integrity %s, completeness %s (%s)", insp.Integrity, insp.Completeness, insp.Reason)
		}
	}
	ev.shell[id] = problem
	return problem
}

func (ev *evaluator) hash(path string) string {
	if h, ok := ev.hashes[path]; ok {
		return h
	}
	h, err := fileSHA256(path)
	if err != nil {
		h = ""
	}
	ev.hashes[path] = h
	return h
}

func (ev *evaluator) step(id string) *stepRecord {
	var found *stepRecord
	for i := range ev.state.Steps {
		if ev.state.Steps[i].ID == id && ev.state.Steps[i].Scope == ev.scope {
			found = &ev.state.Steps[i]
		}
	}
	return found
}

func (ev *evaluator) run(c *artifactCheck) checkResult {
	switch c.Type {
	case "exit_status":
		return ev.exitStatus(c)
	case "output":
		return ev.output(c)
	case "network":
		return ev.network(c)
	case "logs_same":
		return ev.logsSame(c)
	case "all":
		var reasons []string
		var refs []evidenceRef
		status := "pass"
		for i := range c.Checks {
			r := ev.run(&c.Checks[i])
			refs = append(refs, r.Evidence...)
			reasons = append(reasons, r.Reason)
			if r.Status == "fail" || (r.Status == "unknown" && status == "pass") {
				status = r.Status
			}
		}
		return checkResult{status, strings.Join(reasons, "; "), refs}
	}
	return unknown("unsupported check type " + c.Type)
}

func (ev *evaluator) exitStatus(c *artifactCheck) checkResult {
	rec := ev.step(c.Step)
	if rec == nil || rec.Status == "skip" {
		return unknown(fmt.Sprintf("step %s did not run", c.Step))
	}
	if rec.State != "returned" || rec.ExitStatus == nil {
		return unknown(fmt.Sprintf("step %s has no recorded return", c.Step))
	}
	refs := ev.commandRef(rec)
	if *rec.ExitStatus == *c.Equals {
		return pass(fmt.Sprintf("step %s exited %d", c.Step, *c.Equals), refs...)
	}
	return failed(fmt.Sprintf("step %s exited %d, expected %d", c.Step, *rec.ExitStatus, *c.Equals), refs...)
}

func (ev *evaluator) commandRef(rec *stepRecord) []evidenceRef {
	if rec.ShellID == "" || ev.state.SessionDir == "" {
		return nil
	}
	path := filepath.Join(ev.shellDir(rec.ShellID), "events.jsonl")
	return []evidenceRef{{Kind: "command", Path: path, Locator: fmt.Sprintf("shell %s request %s command %d; exit_status %s", rec.Shell, rec.RequestID, rec.CommandID, exitText(rec.ExitStatus)), SHA256: ev.hash(path)}}
}

// commandOutput returns the bytes the shell produced between a managed
// command's start and return events.
func commandOutput(shellDir, requestID string) (data []byte, truncated, returned bool, err error) {
	file, err := os.Open(filepath.Join(shellDir, "events.jsonl"))
	if err != nil {
		return nil, false, false, err
	}
	defer file.Close()
	type span struct{ off, n int64 }
	var spans []span
	started := false
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1<<20), 32<<20)
scan:
	for scanner.Scan() {
		var e Event
		if json.Unmarshal(scanner.Bytes(), &e) != nil {
			continue
		}
		switch e.Kind {
		case "command-start":
			if e.Command != nil && e.Command.RequestID == requestID {
				started = true
			}
		case "command-return":
			if started && e.Command != nil && e.Command.RequestID == requestID {
				returned = true
				break scan
			}
		case "output":
			if started {
				spans = append(spans, span{e.Offset, int64(e.Length)})
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, false, false, err
	}
	if !started {
		return nil, false, false, errors.New("no command-start event for this request")
	}
	out, err := os.Open(filepath.Join(shellDir, "output.bin"))
	if err != nil {
		return nil, false, returned, err
	}
	defer out.Close()
	for _, s := range spans {
		room := int64(maxCheckOutput) - int64(len(data))
		if room <= 0 {
			return data, true, returned, nil
		}
		n := s.n
		if n > room {
			n, truncated = room, true
		}
		buf := make([]byte, n)
		if _, err := out.ReadAt(buf, s.off); err != nil && !errors.Is(err, io.EOF) {
			return nil, false, returned, err
		}
		data = append(data, buf...)
	}
	return data, truncated, returned, nil
}

func (ev *evaluator) stepOutput(c *artifactCheck) (text string, refs []evidenceRef, fail *checkResult) {
	rec := ev.step(c.Step)
	bad := func(reason string) (string, []evidenceRef, *checkResult) {
		r := unknown(reason)
		return "", nil, &r
	}
	if rec == nil || rec.Status == "skip" {
		return bad(fmt.Sprintf("step %s did not run", c.Step))
	}
	if rec.State != "returned" || rec.ExitStatus == nil {
		return bad(fmt.Sprintf("step %s has no recorded return", c.Step))
	}
	expect := 0
	if rec.ExpectExit != nil {
		expect = *rec.ExpectExit
	}
	if *rec.ExitStatus != expect {
		return bad(fmt.Sprintf("observation command %s failed (exit %d); a failed observation is not evidence about the application", c.Step, *rec.ExitStatus))
	}
	if problem := ev.shellIntegrity(rec.ShellID); problem != "" {
		return bad(fmt.Sprintf("shell evidence for %s unverified: %s", c.Step, problem))
	}
	data, truncated, returned, err := commandOutput(ev.shellDir(rec.ShellID), rec.RequestID)
	if err != nil {
		return bad(fmt.Sprintf("cannot read output of %s: %v", c.Step, err))
	}
	if !returned {
		return bad(fmt.Sprintf("no recorded return for %s in retained evidence", c.Step))
	}
	if truncated {
		return bad(fmt.Sprintf("output of %s exceeds the %d byte check bound", c.Step, maxCheckOutput))
	}
	path := filepath.Join(ev.shellDir(rec.ShellID), "output.bin")
	refs = append(ev.commandRef(rec), evidenceRef{Kind: "shell-output", Path: path, Locator: fmt.Sprintf("shell %s output of request %s (%d bytes)", rec.Shell, rec.RequestID, len(data)), SHA256: ev.hash(path)})
	return stripTerminalControls(string(data)), refs, nil
}

var ansiSequence = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

// stripTerminalControls normalizes a command's terminal output for checks only:
// CRLF becomes LF and color/cursor sequences are removed, since tools such as jq
// colorize on a TTY. The retained evidence itself is untouched.
func stripTerminalControls(s string) string {
	return strings.ReplaceAll(ansiSequence.ReplaceAllString(s, ""), "\r\n", "\n")
}

func (ev *evaluator) output(c *artifactCheck) checkResult {
	text, refs, bad := ev.stepOutput(c)
	if bad != nil {
		return *bad
	}
	switch {
	case c.Contains != "":
		want, err := expandText(c.Contains, ev.vars)
		if err != nil {
			return unknown(err.Error(), refs...)
		}
		if strings.Contains(text, want) {
			return pass(fmt.Sprintf("output of %s contains the expected text", c.Step), refs...)
		}
		return failed(fmt.Sprintf("output of %s does not contain the expected text", c.Step), refs...)
	case c.Regex != "":
		re := regexp.MustCompile(c.Regex)
		if re.MatchString(text) {
			return pass(fmt.Sprintf("output of %s matches the pattern", c.Step), refs...)
		}
		return failed(fmt.Sprintf("output of %s does not match the pattern", c.Step), refs...)
	}
	doc, ok := lastJSONObject(text)
	if !ok {
		return unknown(fmt.Sprintf("output of %s has no JSON object line", c.Step), refs...)
	}
	problems, err := assertJSON(doc, c.JSON, ev.vars)
	if err != nil {
		return unknown(err.Error(), refs...)
	}
	if len(problems) > 0 {
		return failed(fmt.Sprintf("%s: %s", c.Step, strings.Join(problems, "; ")), refs...)
	}
	return pass(fmt.Sprintf("%s satisfies %d JSON assertions", c.Step, len(c.JSON)), refs...)
}

func lastJSONObject(text string) (any, bool) {
	lines := strings.Split(text, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var doc map[string]any
		dec := json.NewDecoder(strings.NewReader(line))
		dec.UseNumber()
		if dec.Decode(&doc) == nil {
			return doc, true
		}
	}
	return nil, false
}

func jsonLookup(doc any, path string) (any, bool) {
	cur := doc
	for _, part := range strings.Split(path, ".") {
		switch t := cur.(type) {
		case map[string]any:
			v, ok := t[part]
			if !ok {
				return nil, false
			}
			cur = v
		case []any:
			i, err := strconv.Atoi(part)
			if err != nil || i < 0 || i >= len(t) {
				return nil, false
			}
			cur = t[i]
		default:
			return nil, false
		}
	}
	return cur, true
}

func valuesEqual(a, b any) bool {
	na, aok := a.(json.Number)
	nb, bok := b.(json.Number)
	if aok && bok {
		fa, e1 := na.Float64()
		fb, e2 := nb.Float64()
		return e1 == nil && e2 == nil && fa == fb
	}
	return a == b
}

// assertJSON returns the failed assertions, or an error when an assertion
// cannot be evaluated (an unresolved placeholder).
func assertJSON(doc any, asserts []artifactAssert, vars map[string]any) ([]string, error) {
	var problems []string
	for _, as := range asserts {
		got, found := jsonLookup(doc, as.Path)
		switch {
		case as.Exists != nil:
			if found != *as.Exists {
				problems = append(problems, fmt.Sprintf("%s exists=%v, expected %v", as.Path, found, *as.Exists))
			}
		case as.Contains != "":
			want, err := expandText(as.Contains, vars)
			if err != nil {
				return nil, err
			}
			if s, ok := got.(string); !found || !ok || !strings.Contains(s, want) {
				problems = append(problems, fmt.Sprintf("%s does not contain the expected text", as.Path))
			}
		default:
			want := as.Equals
			if s, ok := want.(string); ok {
				v, err := expandValue(s, vars)
				if err != nil {
					return nil, err
				}
				want = v
			}
			if !found || !valuesEqual(got, want) {
				if !found {
					problems = append(problems, fmt.Sprintf("%s missing", as.Path))
				} else {
					problems = append(problems, fmt.Sprintf("%s is %s, expected %s", as.Path, jsonText(got), jsonText(want)))
				}
			}
		}
	}
	return problems, nil
}

func jsonText(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	if len(b) > 80 {
		return string(b[:80]) + "…"
	}
	return string(b)
}

type exchange struct {
	ID       string
	Method   string
	URL      string
	Status   int
	HasResp  bool
	ReqBody  []byte
	RespBody []byte
	ReqSeq   int64
	RespSeq  int64
}

// networkExchanges reads a finalized source's retained events. An unfinalized
// source or one with recorded gaps cannot support a decision.
func (ev *evaluator) networkExchanges(src networkSourceState) ([]exchange, error) {
	path := filepath.Join(src.Directory, "events.jsonl")
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	var list []*exchange
	byID := map[string]*exchange{}
	ended := false
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 1<<20), 64<<20)
	for scanner.Scan() {
		var e struct {
			Seq     int64  `json:"seq"`
			Kind    string `json:"kind"`
			ID      string `json:"id"`
			Method  string `json:"method"`
			URL     string `json:"url"`
			Status  int    `json:"status"`
			Message *struct {
				Body string `json:"body_base64"`
			} `json:"message"`
		}
		if json.Unmarshal(scanner.Bytes(), &e) != nil {
			continue
		}
		body := func() []byte {
			if e.Message == nil {
				return nil
			}
			b, _ := base64.StdEncoding.DecodeString(e.Message.Body)
			return b
		}
		switch e.Kind {
		case "gap":
			return nil, errors.New("evidence has recorded gaps")
		case "capture-ended":
			ended = true
		case "request":
			x := &exchange{ID: e.ID, Method: e.Method, URL: e.URL, ReqSeq: e.Seq}
			byID[e.ID] = x
			list = append(list, x)
		case "request-body":
			if x := byID[e.ID]; x != nil {
				x.ReqBody = body()
			}
		case "response":
			if x := byID[e.ID]; x != nil {
				x.Status, x.HasResp, x.RespSeq, x.RespBody = e.Status, true, e.Seq, body()
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if !ended && !ev.live {
		return nil, errors.New("capture was not finalized")
	}
	out := make([]exchange, len(list))
	for i, x := range list {
		out[i] = *x
	}
	return out, nil
}

func parseBodyJSON(b []byte) (any, bool) {
	var doc any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	return doc, dec.Decode(&doc) == nil
}

func (ev *evaluator) network(c *artifactCheck) checkResult {
	src, ok := ev.state.Sources[c.Source]
	if !ok {
		return unknown(fmt.Sprintf("network source %s was never started", c.Source))
	}
	exchanges, err := ev.networkExchanges(src)
	if err != nil {
		return unknown(fmt.Sprintf("source %s evidence unusable: %v", c.Source, err))
	}
	path := filepath.Join(src.Directory, "events.jsonl")
	var matched []exchange
	for _, x := range exchanges {
		u, perr := url.Parse(x.URL)
		if perr == nil && x.Method == c.Method && u.Path == c.Path {
			matched = append(matched, x)
		}
	}
	var refs []evidenceRef
	for _, x := range matched {
		refs = append(refs, evidenceRef{Kind: "network-event", Path: path, Locator: fmt.Sprintf("source %s/%s exchange %s seq %d-%d", src.Name, src.ID, x.ID, x.ReqSeq, x.RespSeq), SHA256: ev.hash(path)})
	}
	if c.Count != nil && len(matched) != *c.Count {
		return failed(fmt.Sprintf("%d %s %s exchanges captured on %s, expected %d", len(matched), c.Method, c.Path, c.Source, *c.Count), refs...)
	}
	if len(matched) == 0 {
		return failed(fmt.Sprintf("no %s %s exchange captured on %s", c.Method, c.Path, c.Source), refs...)
	}
	for _, x := range matched {
		if !x.HasResp {
			return unknown(fmt.Sprintf("exchange %s has no recorded response", x.ID), refs...)
		}
		if c.Status != nil && x.Status != *c.Status {
			return failed(fmt.Sprintf("exchange %s responded %d, expected %d", x.ID, x.Status, *c.Status), refs...)
		}
		for _, side := range []struct {
			label   string
			body    []byte
			asserts []artifactAssert
		}{{"request", x.ReqBody, c.Request}, {"response", x.RespBody, c.Response}} {
			if len(side.asserts) == 0 {
				continue
			}
			doc, ok := parseBodyJSON(side.body)
			if !ok {
				return unknown(fmt.Sprintf("exchange %s %s body is not retained JSON", x.ID, side.label), refs...)
			}
			problems, err := assertJSON(doc, side.asserts, ev.vars)
			if err != nil {
				return unknown(err.Error(), refs...)
			}
			if len(problems) > 0 {
				return failed(fmt.Sprintf("exchange %s %s body: %s", x.ID, side.label, strings.Join(problems, "; ")), refs...)
			}
		}
	}
	return pass(fmt.Sprintf("%d %s %s exchange(s) on %s matched", len(matched), c.Method, c.Path, c.Source), refs...)
}

func (ev *evaluator) logsSame(c *artifactCheck) checkResult {
	artifact := filepath.Join(ev.state.Snapshot, filepath.FromSlash(c.Artifact))
	ref := evidenceRef{Kind: "inspection", Path: artifact, Locator: "follow logs compare against the accepted baseline", SHA256: ev.hash(artifact)}
	if !ev.state.Stopped || ev.state.SessionID == "" {
		return unknown("recording was not stopped; log comparison needs finalized evidence", ref)
	}
	res, err := runSelf(ev.ctx, ev.self, "logs", "compare", "--artifact", artifact, "--json", ev.state.SessionID)
	if err != nil {
		return unknown("log comparison could not run: "+err.Error(), ref)
	}
	var cmp logComparison
	_ = json.Unmarshal(res.Stdout, &cmp)
	switch res.ExitCode {
	case 0:
		return pass(fmt.Sprintf("logs match the accepted baseline (policy %s)", short(cmp.PolicySHA256)), ref)
	case 1:
		var diff []string
		for _, s := range cmp.Streams {
			if s.Status != "same" {
				diff = append(diff, s.Shell)
			}
		}
		return failed(fmt.Sprintf("logs differ from the accepted baseline in: %s", strings.Join(diff, ", ")), ref)
	}
	return unknown("log comparison was unusable: "+firstNonEmpty(res.Stderr, "exit "+strconv.Itoa(res.ExitCode)), ref)
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

func artifactEvalCommand(args []string, out, stderr io.Writer) error {
	fs := flag.NewFlagSet("artifact eval", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "print the new report as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: follow artifact eval [--json] ATTEMPT_DIR")
	}
	dir, err := filepath.Abs(fs.Arg(0))
	if err != nil {
		return err
	}
	var state attemptState
	if err := readJSON(filepath.Join(dir, "run.json"), &state); err != nil {
		return fmt.Errorf("not an attempt directory: %w", err)
	}
	var prior artifactRunReport
	if err := readJSON(filepath.Join(dir, "report.json"), &prior); err != nil {
		return fmt.Errorf("attempt has no report: %w", err)
	}
	manifest := filepath.Join(state.Snapshot, filepath.Base(state.Manifest))
	_, art, _, err := loadArtifact(manifest)
	if err != nil || art == nil {
		return fmt.Errorf("snapshot manifest unusable: %v", err)
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if !state.Stopped {
		fmt.Fprintln(stderr, "note: the recording was not stopped; evidence-based checks will be unknown")
	}
	now := time.Now().UTC()
	report := prior
	report.Executor = "runner-eval"
	if report.Execution == "completed" || report.Execution == "evaluated" {
		report.Execution = "evaluated"
	}
	report.EvaluatedFrom = filepath.Join(dir, "report.json")
	report.StartedAt, report.FinishedAt = now, &now
	report.Needs, report.Verdict = nil, ""
	report.Steps = state.Steps
	envArt, err := loadEnvironmentForAttempt(&state)
	if err != nil {
		return err
	}
	evaluateWithEnvironment(context.Background(), self, art, envArt, &state, &report)
	name := "report.eval-" + now.Format("20060102T150405Z") + ".json"
	if err := atomicJSON(filepath.Join(dir, name), &report); err != nil {
		return err
	}
	if *asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(&report)
	} else {
		printReportSummary(out, &report, dir)
		fmt.Fprintf(out, "Written: %s\n", filepath.Join(dir, name))
	}
	switch report.Verdict {
	case "passed":
		return nil
	case "failed":
		return commandExit(exitFailed)
	}
	return commandExit(exitNeedsAgent)
}
