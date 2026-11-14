package httpclient

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestSubscribeParsesTextAndToolName feeds a canned, real-shaped OpenCode SSE
// stream through the actual Subscribe parser and asserts we can reconstruct
// streamed assistant text, extract tool call names, and detect completion —
// without any network traffic or model quota.
func TestSubscribeParsesTextAndToolName(t *testing.T) {
	// Each line is its own SSE frame terminated by a blank line (\n\n),
	// matching the real server: `data: {json}\n\n` and `: heartbeat\n\n`.
	var fb strings.Builder
	for _, line := range []string{
		`data: {"id":"evt_1","type":"server.connected","data":{}}`,
		`: heartbeat`,
		`data: {"id":"evt_2","type":"session.text.delta","data":{"sessionID":"ses_x","ordinal":0,"delta":"PO"}}`,
		`data: {"id":"evt_3","type":"session.text.delta","data":{"sessionID":"ses_x","ordinal":1,"delta":"NG"}}`,
		`data: {"id":"evt_4","type":"session.tool.input.started","data":{"sessionID":"ses_x","assistantMessageID":"msg_1","id":"call_1","name":"read"}}`,
		`data: {"id":"evt_5","type":"session.tool.called","data":{"sessionID":"ses_x","assistantMessageID":"msg_1","id":"call_1","input":{},"executed":true}}`,
		`data: {"id":"evt_6","type":"session.execution.succeeded","data":{"sessionID":"ses_x"}}`,
	} {
		fb.WriteString(line)
		fb.WriteString("\n\n")
	}
	frames := fb.String()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, frames)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
	defer srv.Close()

	c := New(Config{BaseURL: srv.URL, User: "opencode", Password: "test"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var text strings.Builder
	var tools []string
	var connected, done bool
	err := c.Subscribe(ctx, nil, func(ev Event) bool {
		if ev.Type == "server.connected" {
			connected = true
			return false
		}
		if ev.SessionID() != "ses_x" {
			return false
		}
		switch ev.Type {
		case "session.text.delta":
			text.WriteString(ev.String("delta"))
		case "session.tool.input.started":
			tools = append(tools, ev.String("name"))
		case "session.execution.succeeded":
			done = true
			return true
		}
		return false
	})
	if err != nil {
		t.Fatalf("Subscribe returned error: %v", err)
	}
	if !connected {
		t.Fatal("server.connected frame not observed")
	}
	if text.String() != "PONG" {
		t.Fatalf("streamed text = %q, want PONG", text.String())
	}
	if len(tools) != 1 || tools[0] != "read" {
		t.Fatalf("tool names = %v, want [read]", tools)
	}
	if !done {
		t.Fatal("terminal session.execution.succeeded event not observed")
	}
}

// TestEventAccessors covers the envelope helpers used by the POC driver.
func TestEventAccessors(t *testing.T) {
	ev := Event{Type: "session.tool.input.started", Data: []byte(`{"sessionID":"ses_1","name":"bash","id":"c1"}`)}
	if ev.SessionID() != "ses_1" {
		t.Fatalf("SessionID = %q, want ses_1", ev.SessionID())
	}
	if ev.String("name") != "bash" {
		t.Fatalf("String(name) = %q, want bash", ev.String("name"))
	}
	var v struct {
		Name string `json:"name"`
	}
	if err := ev.Raw(&v); err != nil || v.Name != "bash" {
		t.Fatalf("Raw failed: %v, %+v", err, v)
	}
}
