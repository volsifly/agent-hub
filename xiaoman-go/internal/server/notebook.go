// notebook.go 小满记事本 API v2（纯 markdown 文件存储，挂在既有 HTTP 服务上）：
//
//	POST   /api/notebook/entry        追加一条结果总结（topic_key 不存在则自动建档；
//	                                  kind/status/agent/task_id 等旧字段接受但忽略）
//	GET    /api/notebook/topics       主题列表（keyword 搜索 + limit，updated_at 倒序）
//	GET    /api/notebook/topic?key=   单主题 markdown 原文
//	POST   /api/notebook/topic        更新主题标题（status 兼容接受但忽略）
//	DELETE /api/notebook/topic?key=   删除主题文件
//
// 权威存储是 data/notebook/<topic_key>.md；旧 notebook_topics/notebook_entries
// 表仅作只读存档保留在库中，本组接口不再读写它们。
package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"xiaoman/internal/notebook"
)

// notebookStore 取记事本存储（懒创建，避免直接构造 Server 的测试路径 nil panic）。
func (s *Server) notebookStore() *notebook.Store {
	if s.notebook == nil {
		s.notebook = notebook.NewStore(s.cfg.NotebookDir)
	}
	return s.notebook
}

// notebookTopicView 主题出参（md 文件元信息：标题/路径/更新时间/最新一句结论）。
func notebookTopicView(t notebook.Topic) map[string]any {
	return map[string]any{
		"topic_key":  t.Key,
		"title":      t.Title,
		"path":       t.Path,
		"updated_at": t.UpdatedAt,
		"latest":     t.Latest,
	}
}

// handleNotebookEntryCreate POST /api/notebook/entry
// 追加一条带时间戳的结果总结；topic_key 不存在时自动建档（title 可选，缺省用 key）。
// 兼容旧版：kind/status/agent/task_id/actor 接受但忽略；summary 缺省取 content。
func (s *Server) handleNotebookEntryCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TopicKey string `json:"topic_key"`
		Title    string `json:"title"`
		Summary  string `json:"summary"`
		Content  string `json:"content"` // 旧字段别名，等价 summary
		Kind     string `json:"kind"` // 以下旧字段兼容接受，不再参与存储
		Status   string `json:"status"`
		Agent    string `json:"agent"`
		TaskID   string `json:"task_id"`
		Actor    string `json:"actor"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errJSON(w, 400, "请求体必须是 JSON")
		return
	}
	if strings.TrimSpace(req.TopicKey) == "" {
		errJSON(w, 400, "topic_key 不能为空（同一事项用同一 topic_key 归档）")
		return
	}
	summary := strings.TrimSpace(req.Summary)
	if summary == "" {
		summary = strings.TrimSpace(req.Content)
	}
	if summary == "" {
		errJSON(w, 400, "summary 不能为空（结果总结正文）")
		return
	}
	tp, err := s.notebookStore().Append(req.TopicKey, req.Title, summary)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "topic": notebookTopicView(*tp)})
}

// handleNotebookTopicList GET /api/notebook/topics?keyword=&limit=
// （keyword 兼容别名 q；按更新时间倒序返回主题元信息）
func (s *Server) handleNotebookTopicList(w http.ResponseWriter, r *http.Request) {
	keyword := strings.TrimSpace(r.URL.Query().Get("keyword"))
	if keyword == "" {
		keyword = strings.TrimSpace(r.URL.Query().Get("q"))
	}
	limit := clampInt(queryInt(r, "limit", 50), 1, 200)
	topics, err := s.notebookStore().List(keyword, limit)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	views := make([]map[string]any, 0, len(topics))
	for _, t := range topics {
		views = append(views, notebookTopicView(t))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"total_shown": len(views), "limit": limit,
		"keyword": keyword, "topics": views,
	})
}

// handleNotebookTopicDetail GET /api/notebook/topic?key=xxx（单主题 markdown 原文）
func (s *Server) handleNotebookTopicDetail(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	if key == "" {
		errJSON(w, 400, "key 不能为空（用法：/api/notebook/topic?key=xxx）")
		return
	}
	tp, md, err := s.notebookStore().Get(key)
	if errors.Is(err, notebook.ErrNotFound) {
		errJSON(w, 404, "主题不存在："+key)
		return
	}
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "topic": notebookTopicView(*tp), "markdown": md,
	})
}

// handleNotebookTopicUpdate POST /api/notebook/topic（更新主题标题；status 兼容接受但忽略）
func (s *Server) handleNotebookTopicUpdate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TopicKey string  `json:"topic_key"`
		Key      string  `json:"key"` // 兼容别名
		Title    *string `json:"title"`
		Status   *string `json:"status"` // 兼容接受，忽略
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errJSON(w, 400, "请求体必须是 JSON")
		return
	}
	key := strings.TrimSpace(req.TopicKey)
	if key == "" {
		key = strings.TrimSpace(req.Key)
	}
	if key == "" {
		errJSON(w, 400, "topic_key 不能为空")
		return
	}
	store := s.notebookStore()
	var tp *notebook.Topic
	var err error
	if req.Title != nil && strings.TrimSpace(*req.Title) != "" {
		tp, err = store.SetTitle(key, *req.Title)
	} else {
		// 未提供有效 title：仅校验主题存在（旧 status 字段忽略，不再报错）
		tp, _, err = store.Get(key)
	}
	if errors.Is(err, notebook.ErrNotFound) {
		errJSON(w, 404, "主题不存在："+key)
		return
	}
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "topic": notebookTopicView(*tp)})
}

// handleNotebookTopicDelete DELETE /api/notebook/topic?key=xxx（删除主题 md 文件）
func (s *Server) handleNotebookTopicDelete(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	if key == "" {
		errJSON(w, 400, "key 不能为空（用法：/api/notebook/topic?key=xxx）")
		return
	}
	deleted, err := s.notebookStore().Delete(key)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if !deleted {
		errJSON(w, 404, "主题不存在："+key)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": true, "topic_key": key})
}
