// Package httpclient implements a minimal HTTP transport for a resident
// OpenCode `serve` server (HTTP API under /api/*), as a low-risk alternative
// to the per-task `opencode acp` subprocess used by internal/acp/acp.go.
//
// It is intentionally standalone: it does NOT change internal/acp's existing
// Connect/Run logic, does NOT change the dispatcher's default agent routing,
// and is not wired into any production path. It exists only to validate
// feasibility against the running service (OpenCode v2.2.7).
//
// Capability mapping (ACP over stdio -> OpenCode HTTP API):
//
//	initialize                 -> GET  /api/info (version + capabilities)
//	session/new (+ cwd)        -> POST /api/session (optional location.directory)
//	session/load (resume)      -> reuse an existing id; GET /api/session/{id}
//	session/set_config_option  -> POST /api/session/{id}/model (no readback envelope)
//	session/prompt             -> POST /api/session/{id}/prompt (async; returns inbox item)
//	session/update stream      -> GET  /api/event (SSE), notably:
//	    agent_message_chunk     -> session.text.delta
//	    agent_thought_chunk     -> session.reasoning.delta
//	    tool_call / update      -> session.tool.input.started / session.tool.called / .success
//	    usage_update            -> session.usage.updated (+ message.tokens/cost, session.step.ended)
//	session/cancel             -> POST /api/session/{id}/interrupt
//	session/request_permission -> permission.asked (SSE) + POST /api/session/{id}/permission/{req}/reply
//	stopReason / usage         -> session.execution.succeeded + message.finish/tokens/cost
//	agent exit / error         -> HTTP status + session.execution.failed / .interrupted
//
// Auth: HTTP Basic, user "opencode", password from OPENCODE_SERVER_PASSWORD.
package httpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Config holds connection details for a resident OpenCode HTTP server.
type Config struct {
	BaseURL   string            // e.g. http://192.168.27.4:49400
	User      string            // HTTP Basic user; OpenCode defaults to "opencode"
	Password  string            // HTTP Basic password
	Timeout   time.Duration     // per-request timeout for non-streaming calls
	Transport http.RoundTripper // optional; nil => direct connection (no proxy)
}

// Client is a thin JSON-over-HTTP client for the /api/* surface.
type Client struct {
	base, user, pass string
	http             *http.Client
	transport        http.RoundTripper
}

// New constructs a Client. It never fails; validation happens on first call.
func New(cfg Config) *Client {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = "http://127.0.0.1:49400"
	}
	user := cfg.User
	if user == "" {
		user = "opencode"
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	transport := cfg.Transport
	if transport == nil {
		// The resident service is on the local LAN. This host often has an
		// HTTP_PROXY set whose NO_PROXY does not cover it (curl needs
		// --noproxy '*' too), so connect directly by default.
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.Proxy = nil
		transport = t
	}
	return &Client{
		base: base, user: user, pass: cfg.Password,
		http:      &http.Client{Transport: transport, Timeout: timeout},
		transport: transport,
	}
}

// do performs a JSON request and transparently unwraps the {"data": ...}
// envelope used by the OpenCode HttpApi. A bare array/object also works.
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.pass != "" {
		req.SetBasicAuth(c.user, c.pass)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %s %s -> %d: %s", method, path, resp.StatusCode, truncate(string(raw), 300))
	}
	if out == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal(raw, &env) == nil && len(env.Data) > 0 {
		return json.Unmarshal(env.Data, out)
	}
	return json.Unmarshal(raw, out)
}

// Info is the /api/info payload (server version, pid, host).
type Info struct {
	Version  string   `json:"version"`
	PID      int      `json:"pid"`
	Hostname string   `json:"hostname"`
	URLs     []string `json:"urls"`
}

// Info returns server version/capabilities (equivalent of ACP initialize).
func (c *Client) Info(ctx context.Context) (Info, error) {
	var v Info
	err := c.do(ctx, http.MethodGet, "/api/info", nil, &v)
	return v, err
}

// DefaultModel is a trimmed /api/model/default payload.
type DefaultModel struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerID"`
	Name       string `json:"name"`
}

// DefaultModel returns the configured default model.
func (c *Client) DefaultModel(ctx context.Context) (DefaultModel, error) {
	var v DefaultModel
	err := c.do(ctx, http.MethodGet, "/api/model/default", nil, &v)
	return v, err
}

// Session is a trimmed /api/session object.
type Session struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Directory string `json:"directory"`
}

// CreateSession creates a new session (equivalent of ACP session/new).
// An optional absolute directory maps to ACP's per-task cwd.
func (c *Client) CreateSession(ctx context.Context, title, directory string) (Session, error) {
	body := map[string]any{"title": title}
	if directory != "" {
		body["location"] = map[string]string{"directory": directory}
	}
	var s Session
	err := c.do(ctx, http.MethodPost, "/api/session", body, &s)
	return s, err
}

// Prompt enqueues a user prompt (equivalent of ACP session/prompt). It is
// asynchronous: results arrive as SSE events on /api/event.
func (c *Client) Prompt(ctx context.Context, sessionID, text string) error {
	return c.do(ctx, http.MethodPost,
		"/api/session/"+url.PathEscape(sessionID)+"/prompt",
		map[string]any{"text": text}, nil)
}

// Interrupt aborts in-flight work (equivalent of ACP session/cancel).
func (c *Client) Interrupt(ctx context.Context, sessionID string) error {
	return c.do(ctx, http.MethodPost,
		"/api/session/"+url.PathEscape(sessionID)+"/interrupt", nil, nil)
}

// SwitchModel sets the session model (equivalent of ACP session/set_config_option).
func (c *Client) SwitchModel(ctx context.Context, sessionID, providerID, modelID string) error {
	return c.do(ctx, http.MethodPost,
		"/api/session/"+url.PathEscape(sessionID)+"/model",
		map[string]any{"model": map[string]string{"providerID": providerID, "id": modelID}}, nil)
}

// DeleteSession removes a session (used by the POC to clean up after itself).
func (c *Client) DeleteSession(ctx context.Context, sessionID string) error {
	return c.do(ctx, http.MethodDelete,
		"/api/session/"+url.PathEscape(sessionID), nil, nil)
}

// ReplyPermission answers a permission.asked event. decision is one of
// "once", "always", "reject" ("always" mirrors ACP's auto allow_always).
func (c *Client) ReplyPermission(ctx context.Context, sessionID, requestID, decision string) error {
	return c.do(ctx, http.MethodPost,
		"/api/session/"+url.PathEscape(sessionID)+"/permission/"+url.PathEscape(requestID)+"/reply",
		map[string]any{"decision": decision}, nil)
}

// Message is a trimmed message object from /api/session/{id}/message.
type Message struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Finish  string          `json:"finish"`
	Tokens  json.RawMessage `json:"tokens"`
	Cost    json.RawMessage `json:"cost"`
	Content json.RawMessage `json:"content"`
}

// Messages returns the authoritative message list (final text, tokens, cost,
// stopReason) independent of the SSE stream.
func (c *Client) Messages(ctx context.Context, sessionID string) ([]Message, error) {
	var ms []Message
	err := c.do(ctx, http.MethodGet,
		"/api/session/"+url.PathEscape(sessionID)+"/message", nil, &ms)
	return ms, err
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}
