package httpclient

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// Event is one SSE frame's JSON data payload: {"id","type","data"}.
// OpenCode emits frames as `data: {json}\n\n` (plus `: heartbeat` comments);
// the discriminator is the inner "type" field (e.g. "session.text.delta").
type Event struct {
	ID   string          `json:"id"`
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// SessionID returns the sessionID embedded in the event data ("" if absent,
// e.g. for the initial server.connected frame).
func (e Event) SessionID() string {
	var v struct {
		SessionID string `json:"sessionID"`
	}
	_ = json.Unmarshal(e.Data, &v)
	return v.SessionID
}

// String decodes a named string field from the event data.
func (e Event) String(key string) string {
	var v map[string]json.RawMessage
	if json.Unmarshal(e.Data, &v) != nil {
		return ""
	}
	var s string
	if raw, ok := v[key]; ok {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

// Raw decodes the event data into a caller-provided struct.
func (e Event) Raw(out any) error { return json.Unmarshal(e.Data, out) }

// StreamHandler is invoked for every event; return true to stop the stream.
type StreamHandler func(Event) bool

// Subscribe opens GET /api/event (global SSE) and dispatches each event to
// handler. onReady (optional) is called once the HTTP 200 response is
// received — i.e. the stream is established — so callers can post a prompt
// without missing early events. The stream lives until the handler returns
// true, ctx is cancelled, or the connection ends.
func (c *Client) Subscribe(ctx context.Context, onReady func(), handler StreamHandler) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/api/event", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Cache-Control", "no-cache")
	if c.pass != "" {
		req.SetBasicAuth(c.user, c.pass)
	}
	// Reuse the (proxy-free) transport; no client Timeout: stream lifetime is
	// governed entirely by ctx.
	streamClient := &http.Client{Transport: c.transport}
	resp, err := streamClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b := make([]byte, 512)
		n, _ := resp.Body.Read(b)
		return fmt.Errorf("SSE subscribe -> HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b[:n])))
	}
	if onReady != nil {
		onReady()
	}

	reader := bufio.NewReader(resp.Body)
	var data strings.Builder
	eventName := ""
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			if ctx.Err() != nil {
				return nil // normal cancellation after completion
			}
			return err
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			if data.Len() > 0 {
				var ev Event
				if json.Unmarshal([]byte(data.String()), &ev) == nil {
					if ev.Type == "" {
						ev.Type = eventName
					}
					if handler != nil && handler(ev) {
						return nil
					}
				}
			}
			data.Reset()
			eventName = ""
		case strings.HasPrefix(line, ":"):
			// comment / heartbeat — ignore
		case strings.HasPrefix(line, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n') // SSE joins multiple data: lines with \n
			}
			data.WriteString(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		case strings.HasPrefix(line, "event:"):
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		default:
			// id:, retry:, etc. — ignored; the type lives in the JSON data.
		}
	}
}
