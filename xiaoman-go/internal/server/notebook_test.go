// notebook_test.go 小满记事本 API v2 测试（纯 markdown 存储）：
// 覆盖 建档+追加→列表/搜索→markdown 读取→改标题→删除，以及
// 旧字段（kind/status/agent/task_id）兼容接受不报错、入参校验与 404 兜底。
package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xiaoman/internal/config"
)

func newNotebookTestServer(t *testing.T) http.Handler {
	t.Helper()
	// 不再依赖 DB：只注入配置（md 目录指向临时路径）
	s := &Server{cfg: &config.Config{
		SharedSessionID: "default",
		StaticDir:       t.TempDir(),
		NotebookDir:     filepath.Join(t.TempDir(), "notebook"),
	}}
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

	// 1. 追加首条总结：只带 topic_key/summary（不带 kind/status）→ 必须成功
	code, resp := notebookDo(t, h, http.MethodPost, "/api/notebook/entry", map[string]any{
		"topic_key": "agent-hub-ui-redesign", "title": "agent-hub UI 改版",
		"summary": "用户要求把问答页改成浅色卡片风格，已派发诊断。",
	})
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("first entry: code=%d resp=%v", code, resp)
	}
	topic := resp["topic"].(map[string]any)
	if topic["topic_key"] != "agent-hub-ui-redesign" || topic["title"] != "agent-hub UI 改版" {
		t.Fatalf("topic fields wrong: %v", topic)
	}
	firstPath := topic["path"].(string)
	if filepath.Base(firstPath) != "agent-hub-ui-redesign.md" {
		t.Fatalf("unexpected md path: %s", firstPath)
	}

	// 2. 带旧字段（kind/status/agent/task_id/actor）+ content 别名 → 必须接受且不报参数错误
	code, resp = notebookDo(t, h, http.MethodPost, "/api/notebook/entry", map[string]any{
		"topic_key": "agent-hub-ui-redesign", "kind": "result", "status": "done",
		"agent": "codex", "task_id": "task-abc", "actor": "xiaoman",
		"content": "改版完成并上线，验收通过。",
	})
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("legacy-field entry should be accepted: code=%d resp=%v", code, resp)
	}

	// 3. 落盘断言：可选 YAML frontmatter 后是 # 标题、## 时间戳和正文。
	mdBytes, err := os.ReadFile(firstPath)
	if err != nil {
		t.Fatalf("md file should exist: %v", err)
	}
	md := string(mdBytes)
	body := md
	if header, ok := strings.CutPrefix(md, "---\n"); ok {
		if _, rest, closed := strings.Cut(header, "\n---\n"); closed {
			body = rest
		}
	}
	if !strings.HasPrefix(body, "# agent-hub UI 改版\n") {
		t.Fatalf("md should start with title line, got:\n%s", md)
	}
	if strings.Count(md, "## ") != 2 {
		t.Fatalf("expected 2 timestamp sections, md:\n%s", md)
	}
	if !strings.Contains(md, "验收通过") || !strings.Contains(md, "浅色卡片") {
		t.Fatalf("md should contain both summaries, md:\n%s", md)
	}
	// 写入侧倒序：后写入的「验收通过」必须在先写入的「浅色卡片」之前
	if strings.Index(md, "验收通过") > strings.Index(md, "浅色卡片") {
		t.Fatalf("newest entry should appear before older entry in md:\n%s", md)
	}

	// 4. 列表：最新一句结论 + 更新时间
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topics?limit=50", nil)
	if code != http.StatusOK {
		t.Fatalf("list topics: code=%d resp=%v", code, resp)
	}
	list := resp["topics"].([]any)
	if len(list) != 1 {
		t.Fatalf("expected 1 topic in list, got %d", len(list))
	}
	view := list[0].(map[string]any)
	if view["entry_count"] != nil || view["last_entry"] != nil {
		t.Fatalf("v2 view should not expose legacy entry fields: %v", view)
	}
	if view["status"] != "done" {
		t.Fatalf("expected topic status done, got: %v", view["status"])
	}
	if !strings.Contains(view["latest"].(string), "验收通过") {
		t.Fatalf("latest should be newest summary line: %v", view["latest"])
	}
	if view["updated_at"] == "" || view["path"] == "" {
		t.Fatalf("updated_at/path required: %v", view)
	}

	// 4b. keyword 命中与未命中
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topics?keyword=UI", nil)
	if code != http.StatusOK || len(resp["topics"].([]any)) != 1 {
		t.Fatalf("search keyword=UI: code=%d resp=%v", code, resp)
	}
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topics?q=不存在的关键词", nil)
	if code != http.StatusOK || len(resp["topics"].([]any)) != 0 {
		t.Fatalf("search q=none: code=%d resp=%v", code, resp)
	}

	// 5. 单主题 markdown 原文
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topic?key=agent-hub-ui-redesign", nil)
	if code != http.StatusOK {
		t.Fatalf("topic detail: code=%d resp=%v", code, resp)
	}
	if resp["markdown"].(string) != md {
		t.Fatal("detail markdown should match file content")
	}

	// 6. 更新标题；仅带 status（旧字段）不再报错
	code, resp = notebookDo(t, h, http.MethodPost, "/api/notebook/topic", map[string]any{
		"topic_key": "agent-hub-ui-redesign", "title": "agent-hub UI 改版（已上线）", "status": "已完成",
	})
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("update topic: code=%d resp=%v", code, resp)
	}
	if resp["topic"].(map[string]any)["title"] != "agent-hub UI 改版（已上线）" {
		t.Fatalf("title not updated: %v", resp)
	}
	code, resp = notebookDo(t, h, http.MethodPost, "/api/notebook/topic", map[string]any{
		"topic_key": "agent-hub-ui-redesign", "status": "已完成",
	})
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("status-only update should be accepted(no-op): code=%d resp=%v", code, resp)
	}

	// 7. 删除主题
	code, resp = notebookDo(t, h, http.MethodDelete, "/api/notebook/topic?key=agent-hub-ui-redesign", nil)
	if code != http.StatusOK || resp["deleted"] != true {
		t.Fatalf("delete topic: code=%d resp=%v", code, resp)
	}
	if _, err := os.Stat(firstPath); !os.IsNotExist(err) {
		t.Fatalf("md file should be removed, err=%v", err)
	}
	code, _ = notebookDo(t, h, http.MethodGet, "/api/notebook/topic?key=agent-hub-ui-redesign", nil)
	if code != http.StatusNotFound {
		t.Fatalf("deleted topic should 404, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodDelete, "/api/notebook/topic?key=agent-hub-ui-redesign", nil)
	if code != http.StatusNotFound {
		t.Fatalf("delete missing topic should 404, got %d", code)
	}

	// 8. 入参校验 / 404 兜底
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/entry", map[string]any{"topic_key": " ", "summary": "x"})
	if code != http.StatusBadRequest {
		t.Fatalf("empty topic_key should 400, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/entry", map[string]any{"topic_key": "k"})
	if code != http.StatusBadRequest {
		t.Fatalf("missing summary/content should 400, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/entry", map[string]any{"topic_key": "k", "summary": "  "})
	if code != http.StatusBadRequest {
		t.Fatalf("blank summary should 400, got %d", code)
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
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/topic", map[string]any{"topic_key": "no-such", "title": "x"})
	if code != http.StatusNotFound {
		t.Fatalf("rename missing topic should 404, got %d", code)
	}
}

// TestNotebookArchiveAPIFlow 归档 API 闭环：建档 → 归档 → 默认列表隐藏 →
// archived=true 可见 → 归档态追加（内容完整且仍归档）→ 恢复 → 默认列表重新可见。
func TestNotebookArchiveAPIFlow(t *testing.T) {
	h := newNotebookTestServer(t)

	// 1. 建档
	code, resp := notebookDo(t, h, http.MethodPost, "/api/notebook/entry", map[string]any{
		"topic_key": "archive-flow-test", "title": "归档闭环测试", "summary": "第一版结论",
	})
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("create topic: code=%d resp=%v", code, resp)
	}

	// 2. 归档
	code, resp = notebookDo(t, h, http.MethodPost, "/api/notebook/topic/archive", map[string]any{"topic_key": "archive-flow-test"})
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("archive: code=%d resp=%v", code, resp)
	}
	if resp["topic"].(map[string]any)["archived"] != true {
		t.Fatalf("archived flag should be true: %v", resp)
	}

	// 3. 默认列表看不到；计数正确
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topics", nil)
	if code != http.StatusOK {
		t.Fatalf("default list: code=%d resp=%v", code, resp)
	}
	if got := len(resp["topics"].([]any)); got != 0 {
		t.Fatalf("default list should hide archived topic, got %d: %v", got, resp)
	}
	if resp["archived_count"].(float64) != 1 || resp["active_count"].(float64) != 0 {
		t.Fatalf("counts wrong: %v", resp)
	}

	// 4. archived=true 能看到（按更新时间倒序的原样元信息）
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topics?archived=true&keyword=归档", nil)
	if code != http.StatusOK {
		t.Fatalf("archived list: code=%d resp=%v", code, resp)
	}
	list := resp["topics"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["topic_key"] != "archive-flow-test" {
		t.Fatalf("archived list should contain topic: %v", resp)
	}
	if list[0].(map[string]any)["archived"] != true {
		t.Fatalf("archived list item should be marked: %v", list[0])
	}

	// 5. 归档态追加：允许、内容完整、仍处归档态（不自动恢复）
	code, resp = notebookDo(t, h, http.MethodPost, "/api/notebook/entry", map[string]any{
		"topic_key": "archive-flow-test", "summary": "归档后追加的结论",
	})
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("append to archived: code=%d resp=%v", code, resp)
	}
	if resp["topic"].(map[string]any)["archived"] != true {
		t.Fatalf("append must keep archived state: %v", resp)
	}
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topic?key=archive-flow-test", nil)
	if code != http.StatusOK {
		t.Fatalf("get archived detail: code=%d resp=%v", code, resp)
	}
	md := resp["markdown"].(string)
	if !strings.Contains(md, "第一版结论") || !strings.Contains(md, "归档后追加的结论") {
		t.Fatalf("content lost after archive+append:\n%s", md)
	}
	// 默认列表仍隐藏（追加不自动恢复）
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topics", nil)
	if len(resp["topics"].([]any)) != 0 {
		t.Fatalf("append must not unarchive: %v", resp)
	}

	// 6. 恢复：默认列表重新可见
	code, resp = notebookDo(t, h, http.MethodPost, "/api/notebook/topic/restore", map[string]any{"topic_key": "archive-flow-test"})
	if code != http.StatusOK || resp["ok"] != true {
		t.Fatalf("restore: code=%d resp=%v", code, resp)
	}
	if resp["topic"].(map[string]any)["archived"] != false {
		t.Fatalf("restored topic archived flag should be false: %v", resp)
	}
	code, resp = notebookDo(t, h, http.MethodGet, "/api/notebook/topics", nil)
	list = resp["topics"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["topic_key"] != "archive-flow-test" {
		t.Fatalf("default list should show restored topic: %v", resp)
	}

	// 7. 边界：归档/恢复不存在的主题 404；缺 topic_key 400
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/topic/archive", map[string]any{"topic_key": "no-such"})
	if code != http.StatusNotFound {
		t.Fatalf("archive missing should 404, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/topic/restore", map[string]any{"topic_key": "no-such"})
	if code != http.StatusNotFound {
		t.Fatalf("restore missing should 404, got %d", code)
	}
	code, _ = notebookDo(t, h, http.MethodPost, "/api/notebook/topic/archive", map[string]any{})
	if code != http.StatusBadRequest {
		t.Fatalf("archive without key should 400, got %d", code)
	}
}

func TestNotebookHTTPListHidesTaskRefs(t *testing.T) {
	h := newNotebookTestServer(t)
	code, out := notebookDo(t, h, http.MethodPost, "/api/notebook/entry", map[string]string{"topic_key": "demo", "summary": "可见正文"})
	if code != http.StatusOK {
		t.Fatal(code, out)
	}
	dir := filepath.Dir(out["topic"].(map[string]any)["path"].(string))
	if err := os.WriteFile(filepath.Join(dir, ".task-index.json"), []byte(`{"demo":["secret-session"]}`), 0600); err != nil {
		t.Fatal(err)
	}
	code, out = notebookDo(t, h, http.MethodGet, "/api/notebook/topics", nil)
	b, err := json.Marshal(out)
	if err != nil || code != http.StatusOK || !bytes.Contains(b, []byte("demo")) || bytes.Contains(b, []byte("secret-session")) || bytes.Contains(b, []byte(".task-index")) {
		t.Fatal(code, out, err)
	}
}

func TestNotebookTopicDetailRelations(t *testing.T) {
	nbDir := filepath.Join(t.TempDir(), "notebook")
	s := &Server{cfg: &config.Config{
		SharedSessionID: "default",
		StaticDir:       t.TempDir(),
		NotebookDir:     nbDir,
	}}
	h := s.Handler()

	// 写入一个带 task_ref 和 ## 结论 块的 V2 主题
	_, err := s.notebookStore().Write(
		"rel-topic",
		"关联测试主题",
		"## 结论\n> 这是精简结论第一行。\n\n## 关键进展\n- 2026-12-23 完成联调\n",
		"in_progress",
		"rewrite",
		"task-ref-001",
	)
	if err != nil {
		t.Fatalf("write rel-topic: %v", err)
	}
	// 写入一个无 task_ref 的主题
	_, err = s.notebookStore().Write(
		"plain-topic",
		"无关联主题",
		"## 结论\n暂无关联任务。\n",
		"done",
		"rewrite",
		"",
	)
	if err != nil {
		t.Fatalf("write plain-topic: %v", err)
	}

	// 1. 列表接口绝不暴露 related_tasks 或 task_ref
	code, listResp := notebookDo(t, h, http.MethodGet, "/api/notebook/topics?limit=50", nil)
	if code != http.StatusOK {
		t.Fatalf("list topics failed: %d %v", code, listResp)
	}
	rawList, _ := json.Marshal(listResp)
	if strings.Contains(string(rawList), "task-ref-001") || strings.Contains(string(rawList), "related_tasks") {
		t.Fatalf("list response must not expose task index: %s", string(rawList))
	}

	// 2. 有 task_ref 的主题详情返回 related_tasks + meta + conclusion
	code, detailResp := notebookDo(t, h, http.MethodGet, "/api/notebook/topic?key=rel-topic", nil)
	if code != http.StatusOK || detailResp["ok"] != true {
		t.Fatalf("detail rel-topic failed: %d %v", code, detailResp)
	}
	if got := detailResp["conclusion"]; got != "这是精简结论第一行。" {
		t.Fatalf("unexpected conclusion: %q", got)
	}
	tasks, ok := detailResp["related_tasks"].([]any)
	if !ok || len(tasks) != 1 {
		t.Fatalf("expected 1 related_task, got: %#v", detailResp["related_tasks"])
	}
	first := tasks[0].(map[string]any)
	if first["ref"] != "task-ref-001" {
		t.Fatalf("unexpected task ref: %#v", first)
	}

	// 3. 无 task_ref 的主题详情返回空列表
	code, emptyResp := notebookDo(t, h, http.MethodGet, "/api/notebook/topic?key=plain-topic", nil)
	if code != http.StatusOK || emptyResp["ok"] != true {
		t.Fatalf("detail plain-topic failed: %d %v", code, emptyResp)
	}
	emptyTasks, ok := emptyResp["related_tasks"].([]any)
	if !ok || len(emptyTasks) != 0 {
		t.Fatalf("expected 0 related_tasks, got: %#v", emptyResp["related_tasks"])
	}
}
