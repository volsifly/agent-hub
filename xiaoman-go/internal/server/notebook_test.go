// notebook_test.go 小满记事本 API 测试：5 个接口走完整路由（含方法与路径参数），
// 覆盖建主题→追加多条不同类型条目→列表/详情聚合→PATCH 状态，以及入参校验。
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

	// 1. 建主题（POST /api/notebook/topics，按 key upsert）
	code, resp := notebookDo(t, h, http.MethodPost, "/api/notebook/topics", map[string]any{
		"key": "agent-hub-ui-redesign", "title": "agent-hub UI 改版",
		"tags": "frontend", "summary": "主界面视觉与交互升级",
	})
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("create topic: code=%d resp=%v", code, resp)
	}
	topic := resp["topic"].(map[string]any)
	id := int64(topic["id"].(float64))
	if topic["key"] != "agent-hub-ui-redesign" || topic["status"] != "active" {
		t.Fatalf("topic fields wrong: %v", topic)
	}

	// 1b. 同 key 再次 POST 不重复建档（upsert 语义）
	code, resp = notebookDo(t, h, http.MethodPost, "/api/notebook/topics", map[string]any{
		"key": "agent-hub-ui-redesign", "title": "agent-hub UI 改版（改）",
	})
	if code != http.StatusOK {
		t.Fatalf("upsert topic: code=%d resp=%v", code, resp)
	}
	if int64(resp["topic"].(map[string]any)["id"].(float64)) != id {
		t.Fatal("same key should reuse the same topic id")
	}

	// 2. 追加多条不同 entry_type 的条目
	entries := []map[string]any{
		{"entry_type": "request", "content": "用户要求把问答页改成浅色卡片风格", "channel": "web"},
		{"entry_type": "decision", "content": "沿用现有 CSS 变量，不引入外部 CDN", "channel": "web"},
		{"entry_type": "dispatch", "content": "派发给 codex 实施改造", "channel": "web", "refs": "task_id=task-abc"},
		{"entry_type": "interrupt", "content": "用户临时叫停，先改回车发送问题", "channel": "dingtalk"},
		{"entry_type": "result", "content": "改版完成并上线，验收通过", "channel": "agent_hook", "refs": "commit sha=abc1234"},
	}
	for i, e := range entries {
		code, resp = notebookDo(t, h, http.MethodPost, "/api/notebook/topics/"+intToStr(id)+"/entries", e)
		if code != http.StatusOK || resp["ok"] != true {
			t.Fatalf("append entry %d: code=%d resp=%v", i, code, resp)
		}
		entry := resp["entry"].(map[string]any)
		if entry["entry_type"] != e["entry_type"] || entry["content"] != e["content"] {
			t.Fatalf("entry %d mismatch: %v", i, entry)
		}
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
	if view["entry_count"].(float64) != float64(len(entries)) {
		t.Fatalf("entry_count=%v, want %d", view["entry_count"], len(entries))
	}
	last := view["last_entry"].(map[string]any)
	if last["entry_type"] != "result" {
		t.Fatalf("last_entry should be result: %v", last)
	}
	if view["updated_at"] != last["created_at"] {
		t.Fatalf("updated_at(%v) should track last entry(%v)", view["updated_at"], last["created_at"])
	}

	// 3b. 状态过滤与关键词搜索
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topics?status=done", nil)
	if code != http.StatusOK || len(resp["topics"].([]any)) != 0 {
		t.Fatalf("filter status=done should be empty: code=%d resp=%v", code, resp)
	}
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topics?q=UI", nil)
	if code != http.StatusOK || len(resp["topics"].([]any)) != 1 {
		t.Fatalf("search q=UI: code=%d resp=%v", code, resp)
	}

	// 4. 详情 + 完整时间线（旧→新）
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topics/"+intToStr(id), nil)
	if code != http.StatusOK {
		t.Fatalf("topic detail: code=%d resp=%v", code, resp)
	}
	timeline := resp["entries"].([]any)
	if len(timeline) != len(entries) {
		t.Fatalf("timeline length=%d, want %d", len(timeline), len(entries))
	}
	for i, raw := range timeline {
		e := raw.(map[string]any)
		if e["entry_type"] != entries[i]["entry_type"] {
			t.Fatalf("timeline order broken at %d: %v", i, e)
		}
	}
	if timeline[3].(map[string]any)["refs"] != "" {
		t.Fatal("refs should default to empty string")
	}
	if timeline[4].(map[string]any)["refs"] != "commit sha=abc1234" {
		t.Fatal("refs should be stored verbatim")
	}

	// 5. PATCH 改状态/摘要
	code, resp = notebookDo(t, h, http.MethodPatch, "/api/notebook/topics/"+intToStr(id), map[string]any{
		"status": "done", "summary": "已上线，验收通过",
	})
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("patch topic: code=%d resp=%v", code, resp)
	}
	if resp["topic"].(map[string]any)["status"] != "done" {
		t.Fatalf("patched status wrong: %v", resp)
	}
	// PATCH 后 status=done 过滤应命中
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topics?status=done", nil)
	if code != http.StatusOK || len(resp["topics"].([]any)) != 1 {
		t.Fatalf("filter status=done after patch: code=%d resp=%v", code, resp)
	}

	// 6. 404 / 400 兜底
	code, _ = notebookDo(t, h, http.MethodGet, "/api/notebook/topics/99999", nil)
	if code != http.StatusNotFound {
		t.Fatalf("missing topic detail should 404, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/topics", map[string]any{"key": ""})
	if code != http.StatusBadRequest {
		t.Fatalf("empty key should 400, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/topics", map[string]any{"key": "k", "status": "bogus"})
	if code != http.StatusBadRequest {
		t.Fatalf("invalid status should 400, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/topics/"+intToStr(id)+"/entries",
		map[string]any{"entry_type": "bogus", "content": "x"})
	if code != http.StatusBadRequest {
		t.Fatalf("invalid entry_type should 400, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/topics/"+intToStr(id)+"/entries",
		map[string]any{"entry_type": "note", "content": "  "})
	if code != http.StatusBadRequest {
		t.Fatalf("empty content should 400, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/topics/99999/entries",
		map[string]any{"entry_type": "note", "content": "x"})
	if code != http.StatusNotFound {
		t.Fatalf("entry on missing topic should 404, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodPatch, "/api/notebook/topics/99999", map[string]any{"status": "done"})
	if code != http.StatusNotFound {
		t.Fatalf("patch missing topic should 404, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodGet, "/api/notebook/topics/not-a-number", nil)
	if code != http.StatusBadRequest {
		t.Fatalf("bad id should 400, got %d", code)
	}
}

// intToStr 避免 fmt 导入只为一个转换。
func intToStr(v int64) string {
	return json.Number(fmtInt(v)).String()
}

func fmtInt(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
