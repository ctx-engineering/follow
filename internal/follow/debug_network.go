package follow

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"path/filepath"
	"strings"
)

// Bodies are left encoded during listing; only an explicitly selected exchange
// is decoded. The source is streamed, never loaded as an aggregate document.
type debugHTTPEvent struct {
	Schema           int             `json:"schema"`
	Seq              int64           `json:"seq"`
	Time             float64         `json:"time"`
	Kind             string          `json:"kind"`
	ID               string          `json:"id"`
	Method           string          `json:"method"`
	URL              string          `json:"url"`
	Status           int             `json:"status"`
	Route            string          `json:"route"`
	Headers          [][2]string     `json:"headers"`
	HeadersTruncated bool            `json:"headers_truncated"`
	Message          json.RawMessage `json:"message"`
}
type debugRequest struct {
	Method, URL string
	Time        float64
}
type debugHTTPRow struct {
	Seq       int64    `json:"seq"`
	Start     int64    `json:"start"`
	End       int64    `json:"end"`
	Time      float64  `json:"time"`
	Kind      string   `json:"kind"`
	ID        string   `json:"exchange_id,omitempty"`
	Method    string   `json:"method,omitempty"`
	URL       string   `json:"url,omitempty"`
	Status    int      `json:"status,omitempty"`
	Route     string   `json:"route,omitempty"`
	ElapsedMS *float64 `json:"elapsed_ms,omitempty"`
	Issue     string   `json:"issue,omitempty"`
}

func debugURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[invalid URL omitted]"
	}
	u.User = nil
	u.Fragment = ""
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		u.RawQuery = "[query omitted]"
	} else {
		for k := range q {
			if sensitiveQuery(k) {
				q[k] = []string{"[REDACTED]"}
			}
		}
		u.RawQuery = q.Encode()
	}
	return debugClip(u.String(), 1024)
}
func debugClip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "[truncated]"
}
func debugHeaders(headers [][2]string) ([][2]string, bool) {
	result := [][2]string{}
	budget := 8192
	for _, h := range headers {
		name, value := h[0], h[1]
		if secretHeader(name) {
			value = "[REDACTED]"
		}
		switch strings.ToLower(name) {
		case "location", "referer", "referrer":
			value = debugURL(value)
		}
		if len(result) >= 64 || len(name)+len(value) > budget {
			return result, true
		}
		budget -= len(name) + len(value)
		result = append(result, [2]string{name, value})
	}
	return result, false
}
func debugDetails(e debugHTTPEvent, row debugHTTPRow, bodyBytes int) (map[string]any, error) {
	h, cut := debugHeaders(e.Headers)
	d := map[string]any{"observation": row, "headers": h, "headers_truncated": cut || e.HeadersTruncated}
	if len(e.Message) > 0 && string(e.Message) != "null" {
		var m networkMessage
		if err := json.Unmarshal(e.Message, &m); err != nil {
			return nil, errors.New("invalid HTTP message")
		}
		if len(m.Body) > 64<<10 || m.BodyBytes < len(m.Body) {
			return nil, errors.New("invalid retained body size")
		}
		headers, cut := debugHeaders(m.Headers)
		message := map[string]any{"headers": headers, "headers_truncated": cut || m.HeadersTruncated, "body_bytes": m.BodyBytes, "retained_body_bytes": len(m.Body), "body_available": m.BodyAvailable, "body_truncated": m.BodyTruncated, "preview_omitted": bodyBytes == 0, "trailers_present": m.TrailersPresent}
		if bodyBytes > 0 {
			b := m.Body[:min(len(m.Body), bodyBytes)]
			message["body_base64"] = b
			message["preview_truncated"] = len(b) < len(m.Body)
		}
		d["message"] = message
	}
	return d, nil
}
func debugMatch(row debugHTTPRow, req debugRequest, o debugOptions) bool {
	// Capture gaps must remain visible even when a request filter cannot match them.
	if row.Kind == "gap" {
		return true
	}
	if o.host != "" {
		u, err := url.Parse(req.URL)
		if err != nil || !strings.EqualFold(u.Hostname(), o.host) {
			return false
		}
	}
	if o.method != "" && !strings.EqualFold(req.Method, o.method) {
		return false
	}
	if o.status != 0 && row.Status != o.status {
		return false
	}
	if o.errors && row.Kind != "error" && row.Status < 400 {
		return false
	}
	return true
}

func debugNetwork(dir string, s Session, o debugOptions, detail bool, out io.Writer) error {
	ref, c, err := debugSource(dir, s, o.source)
	if err != nil {
		return err
	}
	d := networkSourceDir(dir, ref)
	f, size, err := recoveryFile(filepath.Join(d, "events.jsonl"))
	if err != nil {
		return err
	}
	defer f.Close()
	if c.MaxBytes < 8192 || c.MaxBytes > 256<<20 || size > c.MaxBytes {
		return errors.New("network evidence exceeds recording bound")
	}
	state, err := debugState(d)
	if err != nil {
		return err
	}
	key := s.ID + "/network/" + ref.ID
	start, err := debugPosition(f, key, o.cursor, size, 0)
	if err != nil {
		return err
	}
	reader := bufio.NewReaderSize(io.NewSectionReader(f, 0, size), 512<<10)
	pending := map[string]debugRequest{}
	rows := []debugHTTPRow{}
	details := []map[string]any{}
	var position, seq, next int64
	gaps, failures, truncated := 0, 0, 0
	partial, full, foundBoundary := false, false, start == 0
	for {
		line, readErr := reader.ReadSlice('\n')
		if readErr == io.EOF {
			partial = len(line) > 0
			break
		}
		if readErr != nil {
			return errors.New("network event exceeds read bound or cannot be read")
		}
		eventStart := position
		position += int64(len(line))
		if position == start {
			foundBoundary = true
		}
		var e debugHTTPEvent
		if json.Unmarshal(line, &e) != nil || e.Schema != 1 || e.Seq != seq+1 || e.Time <= 0 || len(e.ID) > 128 || len(e.Method) > 32 || len(e.URL) > 32<<10 {
			return errors.New("invalid network event in debug snapshot")
		}
		seq = e.Seq
		req := pending[e.ID]
		switch e.Kind {
		case "request":
			if e.ID == "" || req.Method != "" {
				return errors.New("invalid network request identity")
			}
			req = debugRequest{e.Method, e.URL, e.Time}
			pending[e.ID] = req
			if len(pending) > 4096 {
				return errors.New("too many unresolved network requests")
			}
		case "response", "error":
			if req.Method == "" {
				return errors.New("network completion lacks request metadata")
			}
			delete(pending, e.ID)
			if e.Kind == "error" {
				failures++
			}
		case "gap":
			gaps++
		case "capture-started", "capture-ended", "request-body", "replay-decision":
		default:
			return errors.New("unknown network event kind")
		}
		var retention struct {
			BodyTruncated    bool `json:"body_truncated"`
			HeadersTruncated bool `json:"headers_truncated"`
			BodyAvailable    bool `json:"body_available"`
		}
		if len(e.Message) > 0 && string(e.Message) != "null" {
			if json.Unmarshal(e.Message, &retention) != nil {
				return errors.New("invalid network message metadata")
			}
			if retention.BodyTruncated || retention.HeadersTruncated || !retention.BodyAvailable {
				truncated++
			}
		}
		if e.HeadersTruncated {
			truncated++
		}
		row := debugHTTPRow{Seq: e.Seq, Start: eventStart, End: position, Time: e.Time, Kind: e.Kind, ID: e.ID, Method: req.Method, URL: debugURL(req.URL), Status: e.Status, Route: e.Route}
		if req.URL == "" {
			row.URL = ""
		}
		if (e.Kind == "response" || e.Kind == "error") && e.Time >= req.Time {
			elapsed := (e.Time - req.Time) * 1000
			row.ElapsedMS = &elapsed
		}
		if e.Kind == "error" || e.Kind == "gap" {
			row.Issue = "Recorded " + e.Kind + "; raw diagnostic omitted because it may contain credentials"
		}
		if detail {
			if e.ID == o.id {
				if len(details) >= 16 {
					return errors.New("exchange has too many observations")
				}
				value, err := debugDetails(e, row, o.bodyBytes)
				if err != nil {
					return err
				}
				details = append(details, value)
			}
			continue
		}
		if eventStart < start || full {
			continue
		}
		visible := (e.Kind == "request" || e.Kind == "response" || e.Kind == "error" || e.Kind == "gap") && debugMatch(row, req, o)
		if visible && len(rows) == o.limit {
			full = true
			next = eventStart
			continue
		}
		if visible {
			rows = append(rows, row)
		}
		next = position
	}
	if partial && state != "recording-or-interrupted" {
		return errors.New("finalized network evidence has a partial event")
	}
	if o.cursor == "end" {
		start = position
		next = position
		foundBoundary = true
	}
	if !detail && !foundBoundary {
		return errors.New("cursor is not at a complete network event boundary")
	}
	if !full {
		next = position
	}
	token, err := debugToken(f, key, next)
	if err != nil {
		return err
	}
	result := map[string]any{"schema": 1, "session_id": s.ID, "source": ref.Name, "source_id": ref.ID, "state": state, "integrity": "unchecked", "scope": debugScope(c), "snapshot": map[string]any{"events": seq, "gaps": gaps, "errors": failures, "truncated_observations": truncated, "pending_exchanges": len(pending)}, "notice": "Credential headers and known sensitive query values are redacted; arbitrary URLs, headers, logs and body previews may still contain secrets. Timing is observed wall-clock elapsed time, not proof of causality. This view does not validate full evidence integrity."}
	if detail {
		if len(details) == 0 {
			return errors.New("exchange not found in the captured snapshot")
		}
		result["exchange_id"] = o.id
		result["observations"] = details
		result["partial_tail"] = partial
	} else {
		result["observations"] = rows
		result["window"] = debugWindow{start, next, size, start > 0, full, partial, token}
	}
	return printLogJSON(out, result)
}
