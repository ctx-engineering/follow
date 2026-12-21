package follow

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

const fixtureByteLimit = 512 << 10
const exchangeProtocol = "http-messages-v2"

var sha256Pattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

type fixtureProvenance struct {
	CaptureID   string `json:"capture_id"`
	SessionID   string `json:"session_id,omitempty"`
	FinalSHA256 string `json:"final_sha256"`
}
type fixtureRequest struct {
	Method      string      `json:"method"`
	URL         string      `json:"url"`
	BodySHA256  string      `json:"body_sha256"`
	Headers     [][2]string `json:"headers,omitempty"`
	IgnoreQuery []string    `json:"ignore_query,omitempty"`
}
type fixtureResponse struct {
	Status  int         `json:"status"`
	Headers [][2]string `json:"headers"`
	Body    []byte      `json:"body_base64"`
}
type fixtureExchange struct {
	ID               string          `json:"id"`
	SourceExchangeID string          `json:"source_exchange_id"`
	RequestSeq       int64           `json:"request_seq"`
	ResponseSeq      int64           `json:"response_seq"`
	Request          fixtureRequest  `json:"request"`
	Response         fixtureResponse `json:"response"`
}
type replayFixture struct {
	Schema    int               `json:"schema"`
	Reviewed  bool              `json:"reviewed"`
	Matching  string            `json:"matching"`
	Unmatched string            `json:"unmatched"`
	Source    fixtureProvenance `json:"source"`
	Notes     []string          `json:"notes"`
	Entries   []fixtureExchange `json:"entries"`
}
type replayDecision struct {
	Outcome  string `json:"outcome"`
	Position int    `json:"position"`
	EntryID  string `json:"entry_id,omitempty"`
}
type replaySummary struct {
	Matched    int      `json:"matched"`
	Mismatches int      `json:"mismatches"`
	Unused     []string `json:"unused"`
	Verdict    string   `json:"verdict"`
	Reason     string   `json:"reason"`
}

func bodyHash(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }
func secretHeader(name string) bool {
	switch strings.ToLower(name) {
	case "authorization", "proxy-authorization", "cookie", "set-cookie", "www-authenticate", "proxy-authenticate", "x-api-key", "api-key", "x-auth-token":
		return true
	}
	return false
}
func transportHeader(name string) bool {
	switch strings.ToLower(name) {
	case "connection", "proxy-connection", "keep-alive", "transfer-encoding", "te", "trailer", "upgrade", "content-length", "host":
		return true
	}
	return false
}
func sensitiveQuery(key string) bool {
	switch strings.ToLower(key) {
	case "access_token", "refresh_token", "token", "api_key", "apikey", "key", "password", "secret", "signature", "sig", "authorization", "appsecret_proof":
		return true
	}
	return false
}
func fixtureURL(raw string, ignored []string) string {
	u, err := url.Parse(canonicalNetworkURL(raw))
	if err != nil {
		return raw
	}
	ignore := map[string]bool{}
	for _, k := range ignored {
		ignore[k] = true
	}
	kept := []string{}
	if u.RawQuery != "" {
		for _, part := range strings.Split(u.RawQuery, "&") {
			key, _, _ := strings.Cut(part, "=")
			decoded, err := url.QueryUnescape(key)
			if err != nil || !ignore[decoded] {
				kept = append(kept, part)
			}
		}
	}
	u.RawQuery = strings.Join(kept, "&")
	u.ForceQuery = false
	return u.String()
}
func validFixtureHeaders(headers [][2]string, _ bool) error {
	if len(headers) > 128 {
		return errors.New("too many fixture headers")
	}
	total := 0
	for _, p := range headers {
		total += len(p[0]) + len(p[1])
		if !networkMethod.MatchString(p[0]) || transportHeader(p[0]) || secretHeader(p[0]) || strings.IndexFunc(p[1], func(r rune) bool { return r > 255 || r == 127 || (r < 32 && r != '\t') }) >= 0 {
			return errors.New("invalid, credential or transport fixture header")
		}
	}
	if total > 32768 {
		return errors.New("fixture headers exceed 32 KiB")
	}
	return nil
}
func validateFixture(f replayFixture, reviewed bool) error {
	if f.Schema != 1 || f.Matching != "ordered-exact-v1" || f.Unmatched != "reject" || len(f.Entries) == 0 || len(f.Entries) > 128 || !idPattern.MatchString(f.Source.CaptureID) || !sha256Pattern.MatchString(f.Source.FinalSHA256) {
		return errors.New("invalid fixture schema, ordering, unmatched policy, provenance or entry count")
	}
	if f.Source.SessionID != "" && !idPattern.MatchString(f.Source.SessionID) {
		return errors.New("invalid fixture session provenance")
	}
	if reviewed && !f.Reviewed {
		return errors.New("fixture is a draft; review its content and matching, then set reviewed=true")
	}
	ids := map[string]bool{}
	for _, e := range f.Entries {
		r, p := e.Request, e.Response
		if validateAlias(e.ID) != nil || ids[e.ID] || e.SourceExchangeID == "" || e.RequestSeq < 1 || e.ResponseSeq <= e.RequestSeq || !networkMethod.MatchString(r.Method) || !validNetworkURL(r.URL) || !sha256Pattern.MatchString(r.BodySHA256) || len(r.URL) > 32768 {
			return errors.New("invalid fixture entry or request matcher")
		}
		ids[e.ID] = true
		if r.Method == "HEAD" || r.Method == "CONNECT" || p.Status < 200 || p.Status > 599 || p.Status == 407 || len(p.Body) > 64<<10 || ((p.Status == 204 || p.Status == 304) && len(p.Body) != 0) {
			return errors.New("unsupported fixture method/status/body; HEAD, CONNECT and proxy-auth replay are not supported")
		}
		if len(r.IgnoreQuery) > 32 {
			return errors.New("too many ignored query keys")
		}
		keys := map[string]bool{}
		for _, k := range r.IgnoreQuery {
			if k == "" || len(k) > 256 || keys[k] || strings.ContainsAny(k, "\x00\r\n") {
				return errors.New("invalid ignored query key")
			}
			keys[k] = true
		}
		if fixtureURL(r.URL, r.IgnoreQuery) != r.URL {
			return errors.New("fixture URL must be canonical and omit explicitly ignored query fields")
		}
		if err := validFixtureHeaders(r.Headers, false); err != nil {
			return err
		}
		if err := validFixtureHeaders(p.Headers, true); err != nil {
			return err
		}
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if len(b)+1 > fixtureByteLimit {
		return errors.New("fixture exceeds 512 KiB")
	}
	return nil
}
func loadFixture(path string, reviewed bool) (replayFixture, error) {
	var f replayFixture
	file, size, err := recoveryFile(path)
	if err != nil {
		return f, err
	}
	file.Close()
	if size > fixtureByteLimit {
		return f, errors.New("fixture exceeds 512 KiB")
	}
	if err := strictNetworkJSON(path, &f); err != nil {
		return f, err
	}
	return f, validateFixture(f, reviewed)
}
func matchFixture(e fixtureExchange, request networkEvent, body *networkMessage) bool {
	r := e.Request
	if !completeMessage(body) || hasUpgrade(request.Headers) || r.Method != request.Method || r.URL != fixtureURL(request.URL, r.IgnoreQuery) || r.BodySHA256 != bodyHash(body.Body) {
		return false
	}
	names := map[string]bool{}
	for _, p := range r.Headers {
		names[strings.ToLower(p[0])] = true
	}
	for name := range names {
		expected, actual := []string{}, []string{}
		for _, p := range r.Headers {
			if strings.EqualFold(p[0], name) {
				expected = append(expected, p[1])
			}
		}
		for _, p := range request.Headers {
			if strings.EqualFold(p[0], name) {
				actual = append(actual, p[1])
			}
		}
		if len(expected) != len(actual) {
			return false
		}
		for i := range expected {
			if expected[i] != actual[i] {
				return false
			}
		}
	}
	return true
}
func hasUpgrade(headers [][2]string) bool {
	for _, p := range headers {
		if strings.EqualFold(p[0], "upgrade") {
			return true
		}
	}
	return false
}
func completeMessage(m *networkMessage) bool {
	return m != nil && m.BodyAvailable && !m.BodyTruncated && !m.HeadersTruncated && m.BodyBytes == len(m.Body) && m.TrailersPresent != nil && !*m.TrailersPresent
}
func safeResponseHeaders(headers [][2]string) [][2]string {
	blocked := map[string]bool{}
	for _, p := range headers {
		if strings.EqualFold(p[0], "connection") {
			for _, name := range strings.Split(p[1], ",") {
				blocked[strings.ToLower(strings.TrimSpace(name))] = true
			}
		}
	}
	result := [][2]string{}
	for _, p := range headers {
		if !secretHeader(p[0]) && !transportHeader(p[0]) && !blocked[strings.ToLower(p[0])] {
			result = append(result, p)
		}
	}
	return result
}
func exportFixture(dir, out string, selected, matchHeaders, ignoreQuery []string) error {
	i, err := inspectNetwork(dir, false)
	if err != nil {
		return err
	}
	if i.State != "stopped" || i.Integrity != "verified" || i.Errors != 0 || i.Pending != 0 || i.Gaps != 0 || i.Truncated != 0 || i.Config.ExchangeProtocol != exchangeProtocol {
		return errors.New("export requires a complete, error-free finalized capture with current message/trailer observations")
	}
	hash, _, err := digest(filepath.Join(dir, "final.json"))
	if err != nil {
		return err
	}
	f := replayFixture{Schema: 1, Matching: "ordered-exact-v1", Unmatched: "reject", Source: fixtureProvenance{CaptureID: i.Config.ID, SessionID: i.Config.SessionID, FinalSHA256: hash}, Entries: []fixtureExchange{}, Notes: []string{"Draft: review response bodies and URLs for sensitive data; automated header/query removal is not complete sanitization.", "Matching uses ordered method, URL/query, raw request-body SHA-256 and selected headers. Ignored query keys and omitted credentials are not assertions about authentication."}}
	wanted := map[string]bool{}
	for _, id := range selected {
		if id == "" || wanted[id] {
			return errors.New("invalid/duplicate selected exchange")
		}
		wanted[id] = true
	}
	if len(wanted) > 128 {
		return errors.New("select at most 128 exchanges")
	}
	headerNames := map[string]bool{}
	for _, h := range matchHeaders {
		if !networkMethod.MatchString(h) || secretHeader(h) || transportHeader(h) {
			return errors.New("invalid or credential/transport matching header")
		}
		headerNames[strings.ToLower(h)] = true
	}
	type exchange struct {
		request  networkEvent
		body     *networkMessage
		response networkEvent
	}
	exchanges := map[string]*exchange{}
	order := []string{}
	file, _, err := recoveryFile(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		return err
	}
	defer file.Close()
	scan := bufio.NewScanner(file)
	scan.Buffer(make([]byte, 64<<10), 512<<10)
	for scan.Scan() {
		var e networkEvent
		if err := json.Unmarshal(scan.Bytes(), &e); err != nil {
			return err
		}
		if len(wanted) > 0 && !wanted[e.ID] {
			continue
		}
		if e.Kind == "request" {
			if len(order) >= 128 {
				return errors.New("capture has more than 128 exchanges; select explicit IDs with --exchanges")
			}
			order = append(order, e.ID)
			exchanges[e.ID] = &exchange{request: e}
		}
		x := exchanges[e.ID]
		if x == nil {
			continue
		}
		if e.Kind == "request-body" {
			x.body = e.Message
		}
		if e.Kind == "response" {
			x.response = e
		}
	}
	if err := scan.Err(); err != nil {
		return err
	}
	if len(wanted) > 0 && len(order) != len(wanted) {
		return errors.New("one or more selected exchange IDs were not found")
	}
	for n, id := range order {
		x := exchanges[id]
		r := x.request
		p := x.response
		if r.HeadersTruncated || hasUpgrade(r.Headers) || !completeMessage(x.body) || p.Kind != "response" || !completeMessage(p.Message) || (r.Route != "observe" && r.Route != "respond" && r.Route != "replay") {
			return fmt.Errorf("exchange %s lacks complete replayable request/response evidence", id)
		}
		ignored := map[string]bool{}
		for _, k := range ignoreQuery {
			ignored[k] = true
		}
		u, _ := url.Parse(r.URL)
		for _, part := range strings.Split(u.RawQuery, "&") {
			key, _, _ := strings.Cut(part, "=")
			if decoded, err := url.QueryUnescape(key); err == nil && sensitiveQuery(decoded) {
				ignored[decoded] = true
			}
		}
		keys := []string{}
		for key := range ignored {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		request := fixtureRequest{Method: r.Method, URL: fixtureURL(r.URL, keys), BodySHA256: bodyHash(x.body.Body), IgnoreQuery: keys}
		for _, h := range r.Headers {
			if headerNames[strings.ToLower(h[0])] {
				request.Headers = append(request.Headers, h)
			}
		}
		f.Entries = append(f.Entries, fixtureExchange{ID: fmt.Sprintf("exchange-%03d", n+1), SourceExchangeID: id, RequestSeq: r.Seq, ResponseSeq: p.Seq, Request: request, Response: fixtureResponse{Status: p.Status, Headers: safeResponseHeaders(p.Message.Headers), Body: p.Message.Body}})
	}
	if err := validateFixture(f, false); err != nil {
		return err
	}
	again, err := inspectNetwork(dir, false)
	if err != nil || again.Integrity != "verified" {
		return errors.New("source evidence changed during export")
	}
	hash2, _, err := digest(filepath.Join(dir, "final.json"))
	if err != nil || hash2 != hash {
		return errors.New("source final changed during export")
	}
	b, _ := json.MarshalIndent(f, "", "  ")
	output, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		output.Close()
		if !ok {
			os.Remove(out)
		}
	}()
	if _, err := output.Write(append(b, '\n')); err != nil {
		return err
	}
	if err := output.Sync(); err != nil {
		return err
	}
	if err := output.Close(); err != nil {
		return err
	}
	ok = true
	return nil
}
func csvList(s string) []string {
	if s == "" {
		return nil
	}
	result := []string{}
	for _, v := range strings.Split(s, ",") {
		result = append(result, strings.TrimSpace(v))
	}
	return result
}
func fixtureCommand(args []string, out, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: follow network fixture inspect|validate FILE")
	}
	if args[0] == "inspect" || args[0] == "validate" {
		if len(args) != 2 {
			return errors.New("usage: follow network fixture inspect|validate FILE")
		}
		f, err := loadFixture(args[1], args[0] == "validate")
		if err != nil {
			return err
		}
		if args[0] == "validate" {
			fmt.Fprintln(out, "Reviewed fixture valid")
			return nil
		}
		fmt.Fprintf(out, "Reviewed: %t; matching: %s; unmatched: %s\nSource: %s; entries: %d\n", f.Reviewed, f.Matching, f.Unmatched, f.Source.CaptureID, len(f.Entries))
		for _, e := range f.Entries {
			fmt.Fprintf(out, "  %s: %s %q body_sha256=%s => %d (%d bytes); ignored query=%q\n", e.ID, e.Request.Method, e.Request.URL, e.Request.BodySHA256, e.Response.Status, len(e.Response.Body), e.Request.IgnoreQuery)
		}
		fmt.Fprintln(out, "Review the JSON response bodies and matching before setting reviewed=true.")
		return nil
	}
	if args[0] != "export" {
		return errors.New("unknown fixture operation")
	}
	fs := flag.NewFlagSet("network export", flag.ContinueOnError)
	fs.SetOutput(stderr)
	output := fs.String("out", "", "new fixture file")
	selected := fs.String("exchanges", "", "comma-separated exchange IDs; default all (max 128)")
	headers := fs.String("match-headers", "content-type", "comma-separated request headers to match")
	ignore := fs.String("ignore-query", "", "additional query keys to omit from matching")
	session := fs.String("session", "", "managed session ID or alias")
	source := fs.String("source", "", "managed source name or ID")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *output == "" {
		return errors.New("export requires --out NEW_FILE")
	}
	dir := ""
	if *source != "" {
		if fs.NArg() != 0 {
			return errors.New("choose a managed source or capture directory")
		}
		root, err := dataRoot()
		if err != nil {
			return err
		}
		parent, err := resolveSession(root, *session, true)
		if err != nil {
			return err
		}
		s, err := loadSession(parent)
		if err != nil {
			return err
		}
		m, err := readNetworkMembers(parent, s)
		if err != nil {
			return err
		}
		for _, ref := range m.Sources {
			if ref.Name == *source || ref.ID == *source {
				if _, err := sourceConfig(parent, s, ref); err != nil {
					return err
				}
				dir = networkSourceDir(parent, ref)
				break
			}
		}
		if dir == "" {
			return errors.New("managed source not found")
		}
	} else {
		if fs.NArg() != 1 || *session != "" {
			return errors.New("provide CAPTURE_DIRECTORY or --session SESSION --source NAME")
		}
		dir = fs.Arg(0)
	}
	if err := exportFixture(dir, *output, csvList(*selected), csvList(*headers), csvList(*ignore)); err != nil {
		return err
	}
	fmt.Fprintf(out, "Exported draft fixture: %s\nReview response content and request matching, then set reviewed=true and run follow network fixture validate FILE.\n", *output)
	return nil
}

func sameFixtureHeaders(a, b [][2]string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !strings.EqualFold(a[i][0], b[i][0]) || a[i][1] != b[i][1] {
			return false
		}
	}
	return true
}
func assertReplayPassed(i networkInspection) error {
	if i.Replay == nil {
		return errors.New("capture has no replay fixture")
	}
	if i.Integrity != "verified" || i.Replay.Verdict != "passed" {
		return errors.New("replay assertions did not pass; inspect matched, mismatched and unused entries")
	}
	return nil
}
func printReplaySummary(out io.Writer, i networkInspection) {
	if i.Replay != nil {
		fmt.Fprintf(out, "Replay: %s; %d matched, %d mismatches; unused=%q\n%s\n", i.Replay.Verdict, i.Replay.Matched, i.Replay.Mismatches, i.Replay.Unused, i.Replay.Reason)
	}
}
