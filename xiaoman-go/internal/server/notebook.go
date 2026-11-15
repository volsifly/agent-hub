// notebook.go 小满记事本 API（挂在既有 HTTP 服务上，沿用现有 JSON 风格）：
//
//	POST   /api/notebook/entry        追加一条时间线条目（topic_key 不存在则自动建档）
//	GET    /api/notebook/topics       主题列表（status 过滤 + keyword 搜索，updated_at 倒序）
//	GET    /api/notebook/topic?key=   单主题全量时间线
//	POST   /api/notebook/topic        更新主题标题/状态（按 topic_key）
//	DELETE /api/notebook/topic?key=   删除主题（连同全部条目）
package server

import (
	"encoding/json"
	"net/http"
	"strings"

	"xiaoman/internal/db"
)

// nbStrPtr 非空字符串转指针（空串 → nil = 未提供/保留原值）。
func nbStrPtr(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

// notebookTopicView 主题出参（含条目数与最新条目摘要）。
func notebookTopicView(t db.NotebookTopic) map[string]any {
	return map[string]any{
		"id": t.ID, "topic_key": t.TopicKey, "title": t.Title,
		"status": t.Status, "created_at": t.CreatedAt, "updated_at": t.UpdatedAt,
		"entry_count": t.EntryCount,
		"last_entry": map[string]any{
			"ts": t.LastEntryAt, "kind": t.LastEntryKind, "content": t.LastEntryContent,
		},
	}
}

// normalizeActor actor 归一：只允许 user / xiaoman（空缺省 user）。
func normalizeActor(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "user", true
	}
	if s == "user" || s == "xiaoman" {
		return s, true
	}
	return s, false
}

// handleNotebookEntryCreate POST /api/notebook/entry
// 追加一条时间线条目；topic_key 不存在时自动建档（title 可选，缺省用 key）。
// 可选 status 同步更新主题状态（如事项收尾置「已完成」）。
func (s *Server) handleNotebookEntryCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TopicKey string `json:"topic_key"`
		Title    string `json:"title"`
		Kind     string `json:"kind"`
		Content  string `json:"content"`
		TaskID   string `json:"task_id"`
		Agent    string `json:"agent"`
		Actor    string `json:"actor"`
		Status   string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errJSON(w, 400, "请求体必须是 JSON")
		return
	}
	req.TopicKey = strings.TrimSpace(req.TopicKey)
	if req.TopicKey == "" {
		errJSON(w, 400, "topic_key 不能为空（同一事项用同一 topic_key 归档）")
		return
	}
	kind, ok := db.NormalizeNotebookKind(req.Kind)
	if !ok {
		errJSON(w, 400, "kind 不合法（可选 需求/派发/进展/结果/中断/恢复/备注，英文别名亦可）")
		return
	}
	if strings.TrimSpace(req.Content) == "" {
		errJSON(w, 400, "content 不能为空")
		return
	}
	actor, ok := normalizeActor(req.Actor)
	if !ok {
		errJSON(w, 400, "actor 不合法（可选 user/xiaoman）")
		return
	}
	status := ""
	if req.Status != "" {
		st, ok := db.NormalizeNotebookStatus(req.Status)
		if !ok {
			errJSON(w, 400, "status 不合法（可选 进行中/已完成/已中断/已搁置，英文别名亦可）")
			return
		}
		status = st
	}
	// 自动建档：同 key upsert；title/status 仅在提供时覆盖
	topic, err := s.database.UpsertNotebookTopicByKey(req.TopicKey, db.NotebookTopicUpdate{
		Title: nbStrPtr(req.Title), Status: nbStrPtr(status),
	})
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	entry, err := s.database.InsertNotebookEntry(topic.ID, kind, req.Content, req.TaskID, req.Agent, actor)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "topic": notebookTopicView(*topic), "entry": entry,
	})
}

// handleNotebookTopicList GET /api/notebook/topics?status=&keyword=&limit=
// （keyword 兼容别名 q；支持状态过滤与标题/key 关键词搜索）
func (s *Server) handleNotebookTopicList(w http.ResponseWriter, r *http.Request) {
	status := ""
	if raw := strings.TrimSpace(r.URL.Query().Get("status")); raw != "" {
		st, ok := db.NormalizeNotebookStatus(raw)
		if !ok {
			errJSON(w, 400, "status 不合法（可选 进行中/已完成/已中断/已搁置，英文别名亦可）")
			return
		}
		status = st
	}
	keyword := strings.TrimSpace(r.URL.Query().Get("keyword"))
	if keyword == "" {
		keyword = strings.TrimSpace(r.URL.Query().Get("q"))
	}
	limit := clampInt(queryInt(r, "limit", 50), 1, 200)
	topics, err := s.database.ListNotebookTopics(status, keyword, limit)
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
		"status": status, "keyword": keyword, "topics": views,
	})
}

// handleNotebookTopicDetail GET /api/notebook/topic?key=xxx（单主题全量时间线，旧→新）
func (s *Server) handleNotebookTopicDetail(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	if key == "" {
		errJSON(w, 400, "key 不能为空（用法：/api/notebook/topic?key=xxx）")
		return
	}
	topic, err := s.database.GetNotebookTopicByKey(key)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if topic == nil {
		errJSON(w, 404, "主题不存在："+key)
		return
	}
	entries, err := s.database.ListNotebookEntries(topic.ID, 1000)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if entries == nil {
		entries = []db.NotebookEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "topic": notebookTopicView(*topic), "entries": entries,
	})
}

// handleNotebookTopicUpdate POST /api/notebook/topic（更新主题标题/状态，PATCH 语义）
func (s *Server) handleNotebookTopicUpdate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TopicKey string  `json:"topic_key"`
		Key      string  `json:"key"` // 兼容别名
		Title    *string `json:"title"`
		Status   *string `json:"status"`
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
	status := ""
	if req.Status != nil {
		st, ok := db.NormalizeNotebookStatus(*req.Status)
		if !ok {
			errJSON(w, 400, "status 不合法（可选 进行中/已完成/已中断/已搁置，英文别名亦可）")
			return
		}
		status = st
	}
	if req.Title == nil && req.Status == nil {
		errJSON(w, 400, "title / status 至少提供一项")
		return
	}
	topic, err := s.database.UpdateNotebookTopicByKey(key, db.NotebookTopicUpdate{
		Title: nbStrPtr(derefStr(req.Title)), Status: nbStrPtr(status),
	})
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if topic == nil {
		errJSON(w, 404, "主题不存在："+key)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "topic": notebookTopicView(*topic)})
}

// handleNotebookTopicDelete DELETE /api/notebook/topic?key=xxx（删除主题连同条目）
func (s *Server) handleNotebookTopicDelete(w http.ResponseWriter, r *http.Request) {
	key := strings.TrimSpace(r.URL.Query().Get("key"))
	if key == "" {
		errJSON(w, 400, "key 不能为空（用法：/api/notebook/topic?key=xxx）")
		return
	}
	deleted, err := s.database.DeleteNotebookTopic(key)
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

// derefStr 指针字符串解引用（nil → 空串）。
func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
