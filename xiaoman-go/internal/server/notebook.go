// notebook.go 小满记事本 API（挂在既有 HTTP 服务上）：
//
//	GET   /api/notebook/topics            主题列表（status/q/limit 过滤，updated_at 倒序）
//	POST  /api/notebook/topics            建主题（按 key upsert，同 key 不重复建档）
//	GET   /api/notebook/topics/{id}       主题详情 + 完整时间线
//	PATCH /api/notebook/topics/{id}       改标题/状态/标签/摘要
//	POST  /api/notebook/topics/{id}/entries  追加条目
package server

import (
	"encoding/json"
	"net/http"
	"strconv"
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
		"id": t.ID, "key": t.Key, "title": t.Title, "status": t.Status,
		"tags": t.Tags, "summary": t.Summary,
		"created_at": t.CreatedAt, "updated_at": t.UpdatedAt,
		"entry_count": t.EntryCount,
		"last_entry": map[string]any{
			"created_at": t.LastEntryAt, "entry_type": t.LastEntryType,
			"content": t.LastEntryContent,
		},
	}
}

// notebookPathID 解析路径里的主题 id。
func notebookPathID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// handleNotebookTopicList GET /api/notebook/topics?status=&q=&limit=
func (s *Server) handleNotebookTopicList(w http.ResponseWriter, r *http.Request) {
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status != "" && !db.NotebookStatuses[status] {
		errJSON(w, 400, "status 不合法（可选 active/done/paused/dropped）")
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	limit := clampInt(queryInt(r, "limit", 50), 1, 200)
	topics, err := s.database.ListNotebookTopics(status, q, limit)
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
		"status": status, "q": q, "topics": views,
	})
}

// handleNotebookTopicCreate POST /api/notebook/topics（按 key upsert）
func (s *Server) handleNotebookTopicCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key     string `json:"key"`
		Title   string `json:"title"`
		Status  string `json:"status"`
		Tags    string `json:"tags"`
		Summary string `json:"summary"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errJSON(w, 400, "请求体必须是 JSON")
		return
	}
	req.Key = strings.TrimSpace(req.Key)
	if req.Key == "" {
		errJSON(w, 400, "key 不能为空（同一事项用同一 key upsert，不重复建档）")
		return
	}
	if req.Status != "" && !db.NotebookStatuses[req.Status] {
		errJSON(w, 400, "status 不合法（可选 active/done/paused/dropped）")
		return
	}
	topic, err := s.database.UpsertNotebookTopicByKey(req.Key, db.NotebookTopicUpdate{
		Title:   nbStrPtr(req.Title),
		Status:  nbStrPtr(req.Status),
		Tags:    nbStrPtr(req.Tags),
		Summary: nbStrPtr(req.Summary),
	})
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "topic": notebookTopicView(*topic)})
}

// handleNotebookTopicDetail GET /api/notebook/topics/{id}（详情 + 时间线）
func (s *Server) handleNotebookTopicDetail(w http.ResponseWriter, r *http.Request) {
	id, ok := notebookPathID(r)
	if !ok {
		errJSON(w, 400, "topic id 不合法")
		return
	}
	topic, err := s.database.GetNotebookTopicByID(id)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if topic == nil {
		errJSON(w, 404, "主题不存在")
		return
	}
	entries, err := s.database.ListNotebookEntries(id, 1000)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if entries == nil {
		entries = []db.NotebookEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"topic": notebookTopicView(*topic), "entries": entries,
	})
}

// handleNotebookTopicPatch PATCH /api/notebook/topics/{id}（改标题/状态/标签/摘要）
func (s *Server) handleNotebookTopicPatch(w http.ResponseWriter, r *http.Request) {
	id, ok := notebookPathID(r)
	if !ok {
		errJSON(w, 400, "topic id 不合法")
		return
	}
	var req struct {
		Title   *string `json:"title"`
		Status  *string `json:"status"`
		Tags    *string `json:"tags"`
		Summary *string `json:"summary"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errJSON(w, 400, "请求体必须是 JSON")
		return
	}
	if req.Status != nil {
		st := strings.TrimSpace(*req.Status)
		if st != "" && !db.NotebookStatuses[st] {
			errJSON(w, 400, "status 不合法（可选 active/done/paused/dropped）")
			return
		}
	}
	topic, err := s.database.UpdateNotebookTopicByID(id, db.NotebookTopicUpdate{
		Title: req.Title, Status: req.Status, Tags: req.Tags, Summary: req.Summary,
	})
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if topic == nil {
		errJSON(w, 404, "主题不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "topic": notebookTopicView(*topic)})
}

// handleNotebookEntryCreate POST /api/notebook/topics/{id}/entries（追加条目）
func (s *Server) handleNotebookEntryCreate(w http.ResponseWriter, r *http.Request) {
	id, ok := notebookPathID(r)
	if !ok {
		errJSON(w, 400, "topic id 不合法")
		return
	}
	var req struct {
		Channel   string `json:"channel"`
		EntryType string `json:"entry_type"`
		Content   string `json:"content"`
		Refs      string `json:"refs"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errJSON(w, 400, "请求体必须是 JSON")
		return
	}
	if strings.TrimSpace(req.Content) == "" {
		errJSON(w, 400, "content 不能为空")
		return
	}
	if req.EntryType == "" {
		req.EntryType = "note"
	}
	if !db.NotebookEntryTypes[req.EntryType] {
		errJSON(w, 400, "entry_type 不合法（可选 request/decision/dispatch/progress/result/interrupt/note）")
		return
	}
	topic, err := s.database.GetNotebookTopicByID(id)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if topic == nil {
		errJSON(w, 404, "主题不存在")
		return
	}
	entry, err := s.database.InsertNotebookEntry(id, req.Channel, req.EntryType, req.Content, req.Refs)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "entry": entry})
}
