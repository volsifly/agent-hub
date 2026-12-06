package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
	"xiaoman/internal/events"
)

// 手工投递带 session_id 的 webhook payload：事件文本带出 [session: ...]，
// 且事件 payload 携带该 id（台账/会话表由 pipeline.FinalizeRunFromEvent 落库）。
func TestPushEventCarriesAgentSessionID(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "events.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}
	captured := make(chan events.Event, 4)
	bus := events.NewBus(8)
	bus.Start(func(_ context.Context, e events.Event) { captured <- e })
	t.Cleanup(bus.Stop)
	s := &Server{cfg: &config.Config{SharedSessionID: "default"}, database: database, bus: bus}

	post := func(payload map[string]any) map[string]any {
		t.Helper()
		body, _ := json.Marshal(map[string]any{
			"event_name": "agent_completed",
			"content":    "Codex CLI 任务结束：status=done",
			"channel":    "agent_hook",
			"payload":    payload,
		})
		w := httptest.NewRecorder()
		s.pushEvent(w, httptest.NewRequest(http.MethodPost, "/api/events", bytes.NewReader(body)))
		if w.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", w.Code, w.Body)
		}
		var resp map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp
	}

	const sid = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	resp := post(map[string]any{"run_id": 1, "status": "done", "cli_session_id": sid})
	if resp["cli_session_id"] != sid {
		t.Fatalf("响应 cli_session_id=%v, 期望 %s", resp["cli_session_id"], sid)
	}
	select {
	case e := <-captured:
		if got, _ := e.Payload["cli_session_id"].(string); got != sid {
			t.Fatalf("事件 payload.cli_session_id=%v, 期望 %s", e.Payload["cli_session_id"], sid)
		}
		if desc := e.Describe(); !strings.Contains(desc, "[session: "+sid+"]") {
			t.Fatalf("事件描述未带 [session: ...]: %q", desc)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("事件未投递到总线")
	}

	// codex notify / app-server 的 thread_id 别名：归一化为 cli_session_id
	resp = post(map[string]any{"run_id": 2, "status": "done", "thread_id": "thread-xyz"})
	if resp["cli_session_id"] != "thread-xyz" {
		t.Fatalf("thread_id 别名未归一: %v", resp["cli_session_id"])
	}
	e := <-captured
	if got, _ := e.Payload["cli_session_id"].(string); got != "thread-xyz" {
		t.Fatalf("归一化后事件 payload.cli_session_id=%v", e.Payload["cli_session_id"])
	}

	// payload 无 id：不伪造，响应为空串（服务端后续走兜底扫描）
	resp = post(map[string]any{"run_id": 3, "status": "done"})
	if resp["cli_session_id"] != "" {
		t.Fatalf("无 id 时响应 cli_session_id 应为空: %v", resp["cli_session_id"])
	}
	<-captured
}

// event_logs 落库内容同样带出 agent 会话 id（可审计）。
func TestPushEventLogsAgentSessionID(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "events2.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}
	captured := make(chan events.Event, 4)
	bus := events.NewBus(8)
	bus.Start(func(_ context.Context, e events.Event) { captured <- e })
	t.Cleanup(bus.Stop)
	s := &Server{cfg: &config.Config{SharedSessionID: "default"}, database: database, bus: bus}

	body, _ := json.Marshal(map[string]any{
		"event_name": "agent_completed", "content": "done",
		"payload": map[string]any{"run_id": 9, "status": "done",
			"cli_session_id": "cccccccc-dddd-eeee-ffff-000000000000"},
	})
	w := httptest.NewRecorder()
	s.pushEvent(w, httptest.NewRequest(http.MethodPost, "/api/events", bytes.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d", w.Code)
	}
	<-captured
	rows, err := database.ListEventLogs(10, "agent_completed")
	if err != nil || len(rows) == 0 {
		t.Fatalf("event_logs 查询失败: %v", err)
	}
	metaJSON, _ := json.Marshal(rows[0]["metadata"])
	if !strings.Contains(string(metaJSON), "cccccccc-dddd-eeee-ffff-000000000000") {
		t.Fatalf("event_logs.metadata 未含 session id: %s", metaJSON)
	}
}

// codex 生命周期 hook（Stop/Interrupt/PermissionRequest）：session_id 在
// payload.session_id（转发自 codex hooks stdin）。服务端要能解析、落 event_logs、
// 并把该会话登记进复用表（外部 TUI 会话可凭事件 session_id 直接续接）。
func TestPushCodexHookEventRegistersSession(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "events3.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}
	captured := make(chan events.Event, 4)
	bus := events.NewBus(8)
	bus.Start(func(_ context.Context, e events.Event) { captured <- e })
	t.Cleanup(bus.Stop)
	cfg := &config.Config{SharedSessionID: "default"}
	s := &Server{cfg: cfg, database: database, bus: bus}

	const sid = "01a1d80f-e5b4-71f0-b37c-eccb785e3a09"
	body, _ := json.Marshal(map[string]any{
		"event_name": "Codex 回合结束",
		"content":    "Codex 回合结束\n工作目录：/tmp/opencode/codex-probe",
		"type":       "system",
		"channel":    "codex",
		"source":     "codex-hook",
		"payload": map[string]any{
			"session_id":      sid,
			"turn_id":         "turn-1",
			"hook_event_name": "Stop",
			"agent":           "codex",
			"cwd":             "/tmp/opencode/codex-probe",
		},
	})
	w := httptest.NewRecorder()
	s.pushEvent(w, httptest.NewRequest(http.MethodPost, "/api/events", bytes.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body)
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["cli_session_id"] != sid {
		t.Fatalf("响应 cli_session_id=%v，期望 %s", resp["cli_session_id"], sid)
	}
	e := <-captured
	if got, _ := e.Payload["cli_session_id"].(string); got != sid {
		t.Fatalf("事件顶层 cli_session_id=%v，期望 %s", e.Payload["cli_session_id"], sid)
	}
	// event_logs 落列
	rows, err := database.ListEventLogs(10, "Codex 回合结束")
	if err != nil || len(rows) == 0 {
		t.Fatalf("event_logs 查询失败: %v", err)
	}
	if got, _ := rows[0]["cli_session_id"].(string); got != sid {
		t.Fatalf("event_logs.cli_session_id=%v，期望 %s", rows[0]["cli_session_id"], sid)
	}
	// 复用表登记（source=event_hook），后续派发可凭该 id 续接
	sessions, err := database.ListAgentSessions("", "", "event_hook", 50)
	if err != nil || len(sessions) == 0 {
		t.Fatalf("event_hook session 未登记: %v", err)
	}
	if sessions[0].CLISessionID == nil || *sessions[0].CLISessionID != sid {
		t.Fatalf("登记的 cli_session_id=%v，期望 %s", sessions[0].CLISessionID, sid)
	}
}

// 老版转发脚本/部分事件源只把会话 id 写在请求体顶层（session_id/thread_id）：
// payload 解析不到时从顶层兜底补收，事件仍要带会话标识并登记复用表；
// 非 hook 类事件的顶层 session_id 不应被当成 CLI 会话 id。
func TestPushHookEventFallsBackToTopLevelSessionID(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "events4.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}
	captured := make(chan events.Event, 4)
	bus := events.NewBus(8)
	bus.Start(func(_ context.Context, e events.Event) { captured <- e })
	t.Cleanup(bus.Stop)
	cfg := &config.Config{SharedSessionID: "default"}
	s := &Server{cfg: cfg, database: database, bus: bus}

	const sid = "01a1e229-6c11-7491-ad62-6d98540295b8"
	body, _ := json.Marshal(map[string]any{
		"event_name": "Codex 任务中断",
		"content":    "Codex 任务中断\n工作目录：/tmp/opencode/codex-probe",
		"type":       "system",
		"channel":    "codex",
		"source":     "codex-hook",
		"thread_id":  sid,
		"payload": map[string]any{
			"hook_event_name": "Interrupt",
			"agent":           "codex",
			"cwd":             "/tmp/opencode/codex-probe",
		},
	})
	w := httptest.NewRecorder()
	s.pushEvent(w, httptest.NewRequest(http.MethodPost, "/api/events", bytes.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body)
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["cli_session_id"] != sid {
		t.Fatalf("顶层 thread_id 兜底失败: cli_session_id=%v", resp["cli_session_id"])
	}
	e := <-captured
	if got, _ := e.Payload["cli_session_id"].(string); got != sid {
		t.Fatalf("事件顶层 cli_session_id=%v，期望 %s", e.Payload["cli_session_id"], sid)
	}
	if desc := e.Describe(); !strings.Contains(desc, "[session: "+sid+"]") {
		t.Fatalf("系统事件描述未带会话: %q", desc)
	}
	sessions, err := database.ListAgentSessions("", "", "event_hook", 50)
	if err != nil || len(sessions) == 0 {
		t.Fatalf("event_hook session 未登记: %v", err)
	}

	// 非 hook 事件：顶层 session_id 不应被当成 CLI 会话 id
	body2, _ := json.Marshal(map[string]any{
		"event_name": "某通知", "content": "普通通知", "channel": "dingtalk",
		"session_id": "should-not-become-cli-session",
	})
	w2 := httptest.NewRecorder()
	s.pushEvent(w2, httptest.NewRequest(http.MethodPost, "/api/events", bytes.NewReader(body2)))
	if w2.Code != http.StatusOK {
		t.Fatalf("status2=%d", w2.Code)
	}
	<-captured
	var resp2 map[string]any
	_ = json.Unmarshal(w2.Body.Bytes(), &resp2)
	if resp2["cli_session_id"] != "" {
		t.Fatalf("非 hook 事件不应兜底顶层 session_id: %v", resp2["cli_session_id"])
	}
}
