package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"xiaoman/internal/cliagent"
	"xiaoman/internal/config"
	"xiaoman/internal/db"
	"xiaoman/internal/dispatcher"
	"xiaoman/internal/events"
	"xiaoman/internal/pipeline"
	"xiaoman/internal/scheduler"
	"xiaoman/internal/taskqueue"
)

// 端到端（本机回环，不触达外部服务）：
// webhook payload 带 cli_session_id → /api/events → 事件总线 → pipeline 落账
// → agent_runs.cli_session_id 与 agent_sessions 复用表均带上该 id。
func TestWebhookEventFinalizesRunWithSessionID(t *testing.T) {
	tmp := t.TempDir()
	database, err := db.Open(filepath.Join(tmp, "it.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}
	cfg := config.Load()
	cfg.TaskRunsDir = filepath.Join(tmp, "task_runs")
	cfg.WorkspaceDir = filepath.Join(tmp, "ws")
	cfg.LLMAPIKey = "" // 测试不依赖外部 LLM：走模板汇报路径
	cfg.LLMModel = ""

	bus := events.NewBus(16)
	engine := cliagent.New(cfg, database, bus)
	queue := taskqueue.New(cfg, database, engine)
	sched := scheduler.New(cfg, database)
	disp := dispatcher.New(context.Background(), cfg, database, engine, sched)
	pl := pipeline.New(cfg, database, disp, engine, queue)
	bus.Start(pl.HandleEvent)
	t.Cleanup(bus.Stop)
	s := &Server{cfg: cfg, database: database, bus: bus}

	runID, err := database.InsertRun("default", 0, "codex", "验证 session id 链路",
		"prompt", "cmd", "/tmp", nil, false, "running", "conversation:default")
	if err != nil {
		t.Fatal(err)
	}
	const sid = "dedededd-1111-2222-3333-444455556666"
	body, _ := json.Marshal(map[string]any{
		"event_name": "agent_completed",
		"content":    "Codex CLI 任务结束：status=done exit_code=0 run_id=" + itoa(runID),
		"channel":    "agent_hook",
		"payload": map[string]any{
			"run_id": runID, "status": "done", "exit_code": 0, "duration_ms": 5,
			"output": "任务完成输出", "cli_session_id": sid, "agent": "codex",
		},
	})
	w := httptest.NewRecorder()
	s.pushEvent(w, httptest.NewRequest(http.MethodPost, "/api/events", bytes.NewReader(body)))
	if w.Code != http.StatusOK {
		t.Fatalf("webhook 状态码=%d body=%s", w.Code, w.Body)
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["cli_session_id"] != sid {
		t.Fatalf("响应未带回 session id: %v", resp)
	}

	// 台账落库是异步（事件总线）——轮询等待
	deadline := time.Now().Add(5 * time.Second)
	for {
		row, err := database.GetRun(runID)
		if err != nil {
			t.Fatal(err)
		}
		if row != nil && row.CLISessionID != nil && *row.CLISessionID == sid {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("agent_runs 未落 session id（最后状态 %+v）", row)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// 会话复用表同样带 id（同一 session 多次事件据此归组/复用）
	sessions, err := database.ListAgentSessions("", "", "", 50)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, sess := range sessions {
		if sess.CLISessionID != nil && *sess.CLISessionID == sid {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("agent_sessions 未登记 session id %s（rows=%d）", sid, len(sessions))
	}
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [24]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
