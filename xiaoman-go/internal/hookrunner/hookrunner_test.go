package hookrunner

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestCompletionProxyKeepsLocalCallbacksDirect(t *testing.T) {
	proxy, err := url.Parse("http://127.0.0.1:9999")
	if err != nil {
		t.Fatal(err)
	}
	choose := completionProxy(func(*http.Request) (*url.URL, error) { return proxy, nil })
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, addr := range addrs {
		local, ok := addr.(*net.IPNet)
		if !ok {
			continue
		}
		req, err := http.NewRequest(http.MethodPost, "http://"+net.JoinHostPort(local.IP.String(), "8058")+"/api/events", nil)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := choose(req); err != nil || got != nil {
			t.Errorf("local address %s must bypass the proxy, got %v, %v", local.IP, got, err)
		}
	}
	req, _ := http.NewRequest(http.MethodPost, "https://hooks.example.com/api/events", nil)
	if got, err := choose(req); err != nil || got != proxy {
		t.Errorf("external callback must keep proxy selection, got %v, %v", got, err)
	}
}

func TestPostCompletionEventForOpenCodeAndCodex(t *testing.T) {
	seen := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var event struct {
			Name    string `json:"event_name"`
			Payload struct {
				Agent  string `json:"agent"`
				Status string `json:"status"`
			} `json:"payload"`
		}
		if req.Method != http.MethodPost || req.URL.Path != "/api/events" ||
			json.NewDecoder(req.Body).Decode(&event) != nil || event.Name != "agent_completed" || event.Payload.Status != "done" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		seen <- event.Payload.Agent
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	for _, agent := range []string{"opcnode", "codex"} {
		body := BuildEventBody(&Meta{RunID: 1, Payload: map[string]any{"agent": agent}}, "done", 0, "", 1, "ok")
		if ok, err := PostEvent(server.URL+"/api/events", body, 1, 0, nil); !ok {
			t.Fatalf("%s completion delivery failed: %s", agent, err)
		}
		if got := <-seen; got != agent {
			t.Fatalf("expected completion for %s, got %s", agent, got)
		}
	}
}

// 事件源头必须携带 CLI session id：payload.cli_session_id + content [session: ...]
func TestBuildEventBodyCarriesCLISessionID(t *testing.T) {
	meta := &Meta{
		RunID: 42, SessionID: "default",
		CLISessionID: "123e4567-e89b-12d3-a456-426614174000",
		LogPath:      "/tmp/run.log", ExitPath: "/tmp/run.exit.json",
		Payload: map[string]any{
			"agent": "codex", "label": "Codex CLI", "task": "写个快排", "task_id": "t1",
		},
	}
	body := BuildEventBody(meta, "done", 0, "", 1500, "执行输出")
	payload, ok := body["payload"].(map[string]any)
	if !ok {
		t.Fatalf("payload 缺失: %v", body)
	}
	if sid, _ := payload["cli_session_id"].(string); sid != meta.CLISessionID {
		t.Fatalf("payload.cli_session_id=%q, 期望 %q", sid, meta.CLISessionID)
	}
	content, _ := body["content"].(string)
	if !strings.Contains(content, "[session: "+meta.CLISessionID+"]") {
		t.Fatalf("content 未带 [session: ...]: %q", content)
	}
	// 共享会话 id（hub 侧）与 agent 会话 id 互不覆盖
	if body["session_id"] != "default" {
		t.Fatalf("session_id=%v, 期望 default", body["session_id"])
	}
}

// 无 session id 时不得伪造：payload 不写该键、content 不带 [session: ...]
func TestBuildEventBodyWithoutCLISessionID(t *testing.T) {
	meta := &Meta{
		RunID: 43, SessionID: "default",
		Payload: map[string]any{"agent": "codebuddy", "label": "CodeBuddy"},
	}
	body := BuildEventBody(meta, "done", 0, "", 10, "ok")
	payload, _ := body["payload"].(map[string]any)
	if _, ok := payload["cli_session_id"]; ok {
		t.Fatalf("无 CLISessionID 时不应写 cli_session_id: %v", payload)
	}
	if strings.Contains(body["content"].(string), "[session:") {
		t.Fatalf("无 id 时 content 不应含 [session: ...]: %q", body["content"])
	}
}

// codex notify / app-server 风格的 thread_id 别名：payload 已带 cli_session_id 时
// 应原样保留（不覆盖派发时写入的值——meta.CLISessionID 为权威来源）
func TestBuildEventBodyKeepsExistingPayloadSessionID(t *testing.T) {
	meta := &Meta{
		RunID: 44, SessionID: "default",
		CLISessionID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		Payload:      map[string]any{"agent": "codex"},
	}
	body := BuildEventBody(meta, "done", 0, "", 10, "ok")
	payload, _ := body["payload"].(map[string]any)
	if sid, _ := payload["cli_session_id"].(string); sid != meta.CLISessionID {
		t.Fatalf("payload.cli_session_id=%q, 期望 %q", sid, meta.CLISessionID)
	}
}
