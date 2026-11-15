// notebook_test.go 小满记事本 API 测试：5 个接口走完整路由，
// 覆盖 建档+追加→列表/搜索→时间线→更新状态→删除，以及入参校验与 404 兜底。
package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
)

func newNotebookTestServer(t *testing.T) http.Handler {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "notebook.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &config.Config{SharedSessionID: "default", StaticDir: t.TempDir()}, database: database}
	return s.Handler()
}

func notebookDo(t *testing.T, h http.Handler, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var reader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out map[string]any
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s %s: 解析响应失败：%v（body=%s）", method, path, err, rec.Body)
		}
	}
	return rec.Code, out
}

func TestNotebookAPIFullFlow(t *testing.T) {
	h := newNotebookTestServer(t)

	// 1. 追加首条条目：topic_key 不存在 → 自动建档（title 缺省用 key）
	code, resp := notebookDo(t, h, http.MethodPost, "/api/notebook/entry", map[string]any{
		"topic_key": "agent-hub-ui-redesign", "title": "agent-hub UI 改版",
		"kind": "需求", "content": "用户要求把问答页改成浅色卡片风格", "actor": "user",
	})
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("first entry: code=%d resp=%v", code, resp)
	}
	topic := resp["topic"].(map[string]any)
	if topic["topic_key"] != "agent-hub-ui-redesign" || topic["status"] != "进行中" {
		t.Fatalf("topic fields wrong: %v", topic)
	}
	if topic["title"] != "agent-hub UI 改版" {
		t.Fatalf("title should be persisted: %v", topic)
	}
	entry := resp["entry"].(map[string]any)
	if entry["kind"] != "需求" || entry["actor"] != "user" {
		t.Fatalf("entry fields wrong: %v", entry)
	}

	// 2. 同 key 继续追加（自动复用同一主题），覆盖英文别名 kind / 关联字段 / 状态推进
	more := []map[string]any{
		{"topic_key": "agent-hub-ui-redesign", "kind": "dispatch",
			"content": "派发给 codex 实施改造", "task_id": "task-abc", "agent": "codex", "actor": "xiaoman"},
		{"topic_key": "agent-hub-ui-redesign", "kind": "interrupt",
			"content": "用户临时叫停，先改回车发送问题", "actor": "user", "status": "已中断"},
		{"topic_key": "agent-hub-ui-redesign", "kind": "resume", "content": "恢复开发", "actor": "xiaoman"},
		{"topic_key": "agent-hub-ui-redesign", "kind": "result",
			"content": "改版完成并上线，验收通过", "actor": "xiaoman", "status": "done"},
	}
	for i, e := range more {
		code, resp = notebookDo(t, h, http.MethodPost, "/api/notebook/entry", e)
		if code != http.StatusOK || resp["ok"] != true {
			t.Fatalf("append entry %d: code=%d resp=%v", i, code, resp)
		}
	}
	// 状态随最后一条推进为 已完成（英文别名 done 归一）
	final := resp["topic"].(map[string]any)
	if final["status"] != "已完成" {
		t.Fatalf("status should normalize to 已完成: %v", final)
	}

	// 3. 列表：条目数与最新条目摘要正确
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topics?limit=50", nil)
	if code != http.StatusOK {
		t.Fatalf("list topics: code=%d resp=%v", code, resp)
	}
	list := resp["topics"].([]any)
	if len(list) != 1 {
		t.Fatalf("expected 1 topic in list, got %d", len(list))
	}
	view := list[0].(map[string]any)
	if view["entry_count"].(float64) != float64(len(more)+1) {
		t.Fatalf("entry_count=%v, want %d", view["entry_count"], len(more)+1)
	}
	last := view["last_entry"].(map[string]any)
	if last["kind"] != "结果" {
		t.Fatalf("last_entry kind should be 结果: %v", last)
	}
	if view["updated_at"] != last["ts"] {
		t.Fatalf("updated_at(%v) should track last entry(%v)", view["updated_at"], last["ts"])
	}

	// 3b. 状态过滤（中文与英文别名）与关键词搜索
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topics?status=已完成", nil)
	if code != http.StatusOK || len(resp["topics"].([]any)) != 1 {
		t.Fatalf("filter status=已完成: code=%d resp=%v", code, resp)
	}
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topics?status=active", nil)
	if code != http.StatusOK || len(resp["topics"].([]any)) != 0 {
		t.Fatalf("filter status=active should be empty: code=%d resp=%v", code, resp)
	}
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topics?keyword=UI", nil)
	if code != http.StatusOK || len(resp["topics"].([]any)) != 1 {
		t.Fatalf("search keyword=UI: code=%d resp=%v", code, resp)
	}
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topics?q=不存在的关键词", nil)
	if code != http.StatusOK || len(resp["topics"].([]any)) != 0 {
		t.Fatalf("search q=none: code=%d resp=%v", code, resp)
	}

	// 4. 单主题全量时间线（旧→新）
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topic?key=agent-hub-ui-redesign", nil)
	if code != http.StatusOK {
		t.Fatalf("topic detail: code=%d resp=%v", code, resp)
	}
	timeline := resp["entries"].([]any)
	if len(timeline) != len(more)+1 {
		t.Fatalf("timeline length=%d, want %d", len(timeline), len(more)+1)
	}
	wantKinds := []any{"需求", "派发", "中断", "恢复", "结果"}
	for i, raw := range timeline {
		e := raw.(map[string]any)
		if e["kind"] != wantKinds[i] {
			t.Fatalf("timeline order broken at %d: %v", i, e)
		}
	}
	if timeline[1].(map[string]any)["task_id"] != "task-abc" {
		t.Fatal("task_id should be stored")
	}
	if timeline[1].(map[string]any)["agent"] != "codex" {
		t.Fatal("agent should be stored")
	}

	// 5. 更新主题标题/状态（POST /api/notebook/topic）
	code, resp = notebookDo(t, h, http.MethodPost, "/api/notebook/topic", map[string]any{
		"topic_key": "agent-hub-ui-redesign", "title": "agent-hub UI 改版（已上线）", "status": "已完成",
	})
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("update topic: code=%d resp=%v", code, resp)
	}
	if resp["topic"].(map[string]any)["title"] != "agent-hub UI 改版（已上线）" {
		t.Fatalf("title not updated: %v", resp)
	}

	// 6. 删除主题（连同条目）
	code, resp = notebookDo(t, h, http.MethodDelete, "/api/notebook/topic?key=agent-hub-ui-redesign", nil)
	if code != http.StatusOK || resp["deleted"] != true {
		t.Fatalf("delete topic: code=%d resp=%v", code, resp)
	}
	code, _ = notebookDo(t, h, http.MethodGet, "/api/notebook/topic?key=agent-hub-ui-redesign", nil)
	if code != http.StatusNotFound {
		t.Fatalf("deleted topic should 404, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodDelete, "/api/notebook/topic?key=agent-hub-ui-redesign", nil)
	if code != http.StatusNotFound {
		t.Fatalf("delete missing topic should 404, got %d", code)
	}

	// 7. 入参校验 / 404 兜底
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/entry", map[string]any{"topic_key": " ", "kind": "备注", "content": "x"})
	if code != http.StatusBadRequest {
		t.Fatalf("empty topic_key should 400, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/entry", map[string]any{"topic_key": "k", "kind": "bogus", "content": "x"})
	if code != http.StatusBadRequest {
		t.Fatalf("invalid kind should 400, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/entry", map[string]any{"topic_key": "k", "kind": "备注", "content": "  "})
	if code != http.StatusBadRequest {
		t.Fatalf("empty content should 400, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/entry", map[string]any{"topic_key": "k", "kind": "备注", "content": "x", "actor": "robot"})
	if code != http.StatusBadRequest {
		t.Fatalf("invalid actor should 400, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/entry", map[string]any{"topic_key": "k", "kind": "备注", "content": "x", "status": "bogus"})
	if code != http.StatusBadRequest {
		t.Fatalf("invalid status should 400, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodGet, "/api/notebook/topic", nil)
	if code != http.StatusBadRequest {
		t.Fatalf("detail without key should 400, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodGet, "/api/notebook/topic?key=no-such", nil)
	if code != http.StatusNotFound {
		t.Fatalf("missing topic detail should 404, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/topic", map[string]any{"topic_key": "no-such", "status": "已完成"})
	if code != http.StatusNotFound {
		t.Fatalf("update missing topic should 404, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/topic", map[string]any{"topic_key": "x"})
	if code != http.StatusBadRequest {
		t.Fatalf("update without title/status should 400, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodGet, "/api/notebook/topics?status=bogus", nil)
	if code != http.StatusBadRequest {
		t.Fatalf("invalid status filter should 400, got %d", code)
	}
}
