// Command opencode-http-poc runs ONE real HTTP round-trip against a resident
// OpenCode `serve` server to validate the HTTP transport. It is a standalone
// POC: it does not touch internal/acp/acp.go, does not change default agent
// routing, and is not wired into any production path.
//
// Usage:
//
//	OPENCODE_HTTP_BASE=http://192.168.27.4:49400 \
//	OPENCODE_SERVER_PASSWORD=... \
//	go run ./cmd/opencode-http-poc
//
// It creates one throwaway session, subscribes to /api/event (SSE), sends a
// tiny "只回复 PONG" prompt, prints streamed assistant text + tool names +
// usage, reads back the authoritative message, then deletes the throwaway
// session (pass -keep to retain it). No pre-existing session is modified.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"xiaoman/internal/acp/httpclient"
)

func main() {
	base := flag.String("base", envDefault("OPENCODE_HTTP_BASE", "http://192.168.27.4:49400"), "OpenCode serve base URL")
	user := flag.String("user", envDefault("OPENCODE_HTTP_USER", "opencode"), "HTTP Basic user")
	pass := flag.String("password", os.Getenv("OPENCODE_SERVER_PASSWORD"), "HTTP Basic password (env OPENCODE_SERVER_PASSWORD)")
	prompt := flag.String("prompt", "只回复 PONG，不要调用任何工具，不要输出其他内容。", "prompt text (kept tiny to avoid quota)")
	timeout := flag.Duration("timeout", 60*time.Second, "overall timeout")
	keep := flag.Bool("keep", false, "keep the throwaway POC session (default: delete it)")
	flag.Parse()

	c := httpclient.New(httpclient.Config{BaseURL: *base, User: *user, Password: *pass})
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	fmt.Printf("[poc] target=%s user=%s\n", *base, *user)

	info, err := c.Info(ctx)
	if err != nil {
		fatal("GET /api/info", err)
	}
	fmt.Printf("[poc] server version=%s pid=%d host=%s\n", info.Version, info.PID, info.Hostname)

	if dm, err := c.DefaultModel(ctx); err == nil {
		fmt.Printf("[poc] default model=%s/%s (%s)\n", dm.ProviderID, dm.ID, dm.Name)
	}

	sess, err := c.CreateSession(ctx, "agent-hub httpclient POC", "")
	if err != nil {
		fatal("POST /api/session", err)
	}
	sid := sess.ID
	fmt.Printf("[poc] session created id=%s\n", sid)
	if !*keep {
		defer func() {
			dctx, dcancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer dcancel()
			if err := c.DeleteSession(dctx, sid); err != nil {
				fmt.Printf("[poc] cleanup: delete session failed: %v\n", err)
			} else {
				fmt.Printf("[poc] cleanup: deleted throwaway session %s\n", sid)
			}
		}()
	}

	streamCtx, streamCancel := context.WithCancel(ctx)
	defer streamCancel()

	ready := make(chan struct{})
	done := make(chan string, 1)
	var once sync.Once
	finish := func(reason string) { once.Do(func() { done <- reason }) }

	var mu sync.Mutex
	var textParts strings.Builder
	var toolNames []string
	var reasoningChars int
	var finishReason, usage string

	go func() {
		err := c.Subscribe(streamCtx, func() { close(ready) }, func(ev httpclient.Event) bool {
			if ev.Type == "server.connected" {
				fmt.Println("[sse] connected")
				return false
			}
			if ev.SessionID() != sid {
				return false // global stream: ignore other sessions
			}
			mu.Lock()
			defer mu.Unlock()
			switch ev.Type {
			case "session.text.delta":
				d := ev.String("delta")
				textParts.WriteString(d)
				fmt.Print(d)
			case "session.reasoning.delta":
				reasoningChars += len([]rune(ev.String("delta")))
			case "session.tool.input.started":
				name := ev.String("name")
				toolNames = append(toolNames, name)
				fmt.Printf("\n[tool] name=%s callID=%s\n", name, ev.String("id"))
			case "session.tool.called":
				fmt.Printf("[tool-call] id=%s (executed)\n", ev.String("id"))
			case "session.usage.updated":
				b, _ := json.Marshal(ev.Data)
				usage = string(b)
			case "session.step.ended":
				finishReason = ev.String("finish")
				fmt.Printf("\n[step.ended] finish=%s\n", finishReason)
				if finishReason != "" && finishReason != "tool-calls" {
					finish("step.ended:" + finishReason)
					return true
				}
			case "session.execution.started":
				fmt.Println("\n[execution] started")
			case "session.execution.succeeded":
				fmt.Println("[execution] succeeded")
				finish("execution.succeeded")
				return true
			case "session.execution.failed":
				fmt.Println("[execution] failed")
				finish("execution.failed")
				return true
			case "session.execution.interrupted":
				fmt.Println("[execution] interrupted")
				finish("execution.interrupted")
				return true
			case "permission.asked":
				rid := ev.String("id")
				fmt.Printf("[permission] auto-allow id=%s action=%s\n", rid, ev.String("action"))
				_ = c.ReplyPermission(streamCtx, sid, rid, "always")
			}
			return false
		})
		if err != nil {
			if streamCtx.Err() == nil {
				finish("sse-error:" + err.Error())
			}
		} else {
			finish("stream-ended")
		}
	}()

	// Wait until the SSE stream is established before prompting, so no early
	// text/tool events are missed.
	select {
	case <-ready:
	case reason := <-done:
		fatal("SSE ended before ready", fmt.Errorf("%s", reason))
	case <-ctx.Done():
		fatal("waiting for SSE", ctx.Err())
	}

	fmt.Printf("\n[poc] sending prompt: %q\n", *prompt)
	if err := c.Prompt(ctx, sid, *prompt); err != nil {
		fatal("POST /api/session/{id}/prompt", err)
	}

	select {
	case reason := <-done:
		fmt.Printf("\n[poc] stream finished: %s\n", reason)
	case <-ctx.Done():
		fmt.Printf("\n[poc] timeout waiting for completion: %v\n", ctx.Err())
	}
	streamCancel()

	// Authoritative readback, independent of the SSE stream.
	if msgs, err := c.Messages(ctx, sid); err != nil {
		fmt.Printf("[poc] messages readback failed: %v\n", err)
	} else {
		for _, m := range msgs {
			if m.Type != "assistant" {
				continue
			}
			var parts []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			}
			_ = json.Unmarshal(m.Content, &parts)
			var txt strings.Builder
			for _, p := range parts {
				if p.Type == "text" {
					txt.WriteString(p.Text)
				}
			}
			fmt.Printf("[poc] assistant final text=%q\n", truncate(txt.String(), 300))
			fmt.Printf("[poc] finish=%s tokens=%s cost=%s\n", m.Finish, string(m.Tokens), string(m.Cost))
		}
	}

	mu.Lock()
	sText := textParts.String()
	sTools := append([]string(nil), toolNames...)
	sReasoning := reasoningChars
	sFinish := finishReason
	sUsage := usage
	mu.Unlock()

	fmt.Println()
	fmt.Println("[poc] ==== SUMMARY ====")
	fmt.Printf("[poc] streamed text   : %q\n", truncate(sText, 300))
	fmt.Printf("[poc] tool names      : %v\n", sTools)
	fmt.Printf("[poc] reasoning chars : %d\n", sReasoning)
	fmt.Printf("[poc] finishReason    : %s\n", sFinish)
	fmt.Printf("[poc] usage (SSE)     : %s\n", sUsage)
	fmt.Println("[poc] ==== END ====")
}

func envDefault(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func fatal(step string, err error) {
	fmt.Printf("[poc] FATAL %s: %v\n", step, err)
	os.Exit(1)
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}
