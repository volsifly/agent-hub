// notebook.go 小满记事本 API v2（纯 markdown 文件存储，挂在既有 HTTP 服务上）：
//
//	POST   /api/notebook/entry              追加一条结果总结（topic_key 不存在则自动建档；
//	                                        kind/status/agent/task_id 等旧字段接受但忽略）
//	GET    /api/notebook/topics             主题列表（keyword 搜索 + limit，updated_at 倒序；
//	                                        archived=true 列归档区；响应带 active_count/archived_count）
//	GET    /api/notebook/topic?key=         单主题 markdown 原文（归档主题同样可读）
//	POST   /api/notebook/topic              更新主题标题（status 兼容接受但忽略）
//	POST   /api/notebook/topic/archive      归档主题（md 移入 archive/ 子目录，默认列表隐藏）
//	POST   /api/notebook/topic/restore      恢复主题（md 移回主目录，回到默认列表）
//	DELETE /api/notebook/topic?key=         删除主题文件
//
// 权威存储是 data/notebook/<topic_key>.md（归档态在 data/notebook/archive/ 下同名文件）；
// 旧 notebook_topics/notebook_entries 表仅作只读存档保留在库中，本组接口不再读写它们。
package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"

	"xiaoman/internal/db"
	"xiaoman/internal/notebook"
)

// notebookStore 取记事本存储（懒创建，避免直接构造 Server 的测试路径 nil panic）。
func (s *Server) notebookStore() *notebook.Store {
	if s.notebook == nil {
		s.notebook = notebook.NewStore(s.cfg.NotebookDir)
	}
	return s.notebook
}

// notebookTopicView 主题出参（md 文件元信息：标题/路径/更新时间/最新一句结论/归档态）。
func notebookTopicView(t notebook.Topic) map[string]any {
	return map[string]any{
		"topic_key":  t.Key,
		"title":      t.Title,
		"path":       t.Path,
		"updated_at": t.UpdatedAt,
		"latest":     t.Latest,
		"status":     t.Status,
		"archived":   t.Archived,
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
		Kind     string `json:"kind"`    // 以下旧字段兼容接受，不再参与存储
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
	if strings.TrimSpace(req.Status) != "" {
		if updated, serr := s.notebookStore().SetStatus(req.TopicKey, req.Status); serr == nil && updated != nil {
			tp = updated
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "topic": notebookTopicView(*tp)})
}

// handleNotebookTopicList GET /api/notebook/topics?keyword=&limit=&archived=
// （keyword 兼容别名 q；按更新时间倒序返回主题元信息；archived=true 列归档区，
// 默认只列未归档主题。响应附 active_count/archived_count 供页面计数展示）
func (s *Server) handleNotebookTopicList(w http.ResponseWriter, r *http.Request) {
	keyword := strings.TrimSpace(r.URL.Query().Get("keyword"))
	if keyword == "" {
		keyword = strings.TrimSpace(r.URL.Query().Get("q"))
	}
	limit := clampInt(queryInt(r, "limit", 50), 1, 200)
	onlyArchived := queryBool(r, "archived")
	var topics []notebook.Topic
	var err error
	if onlyArchived {
		topics, err = s.notebookStore().ListArchived(keyword, limit)
	} else {
		topics, err = s.notebookStore().List(keyword, limit)
	}
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	views := make([]map[string]any, 0, len(topics))
	for _, t := range topics {
		views = append(views, notebookTopicView(t))
	}
	activeCount, archivedCount, cerr := s.notebookStore().Counts()
	if cerr != nil {
		errJSON(w, 500, cerr.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"total_shown": len(views), "limit": limit,
		"keyword": keyword, "archived": onlyArchived,
		"active_count": activeCount, "archived_count": archivedCount,
		"topics": views,
	})
}

// handleNotebookTopicDetail GET /api/notebook/topic?key=xxx（单主题详情：元信息 + 结论摘要 + 关联任务 + 关联数据）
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
	relatedTasks, meta := s.buildNotebookRelations(tp.Key)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"topic":         notebookTopicView(*tp),
		"markdown":      md,
		"conclusion":    extractNotebookConclusion(md),
		"related_tasks": relatedTasks,
		"meta":          meta,
	})
}

// buildNotebookRelations 仅在单主题详情时读取隐藏任务索引并从台账补全关联任务与元数据。
func (s *Server) buildNotebookRelations(topicKey string) ([]db.NotebookTaskRecord, map[string]any) {
	refs, err := s.notebookStore().TaskRefs(topicKey)
	if err != nil {
		refs = nil
	}
	tasks := make([]db.NotebookTaskRecord, 0, len(refs))
	var workspaces, sessionKeys, channels, outputPaths []string
	addUnique := func(dst *[]string, val string) {
		val = strings.TrimSpace(val)
		if val == "" {
			return
		}
		for _, exist := range *dst {
			if exist == val {
				return
			}
		}
		*dst = append(*dst, val)
	}
	for _, ref := range refs {
		var rec db.NotebookTaskRecord
		if s.database != nil {
			rec = s.database.ResolveNotebookTaskRef(ref)
		} else {
			rec = db.NotebookTaskRecord{Ref: ref, SourceType: "unmatched"}
		}
		tasks = append(tasks, rec)
		addUnique(&workspaces, rec.Workspace)
		addUnique(&sessionKeys, rec.SessionKey)
		addUnique(&channels, rec.Channel)
		addUnique(&outputPaths, rec.OutputPath)
	}
	// 相关任务按时间从最近到最久排序（无时间戳的排在后面）
	sort.SliceStable(tasks, func(i, j int) bool {
		ti, tj := strings.TrimSpace(tasks[i].Time), strings.TrimSpace(tasks[j].Time)
		if ti == tj {
			return false
		}
		if ti == "" {
			return false
		}
		if tj == "" {
			return true
		}
		return ti > tj
	})
	if workspaces == nil {
		workspaces = []string{}
	}
	if sessionKeys == nil {
		sessionKeys = []string{}
	}
	if channels == nil {
		channels = []string{}
	}
	if outputPaths == nil {
		outputPaths = []string{}
	}
	meta := map[string]any{
		"task_count":   len(tasks),
		"workspaces":   workspaces,
		"session_keys": sessionKeys,
		"channels":     channels,
		"output_paths": outputPaths,
	}
	return tasks, meta
}

// extractNotebookConclusion 提取 V2 笔记中的「## 结论」块摘要（最多 3 行），不铺开全文。
func extractNotebookConclusion(md string) string {
	norm := strings.ReplaceAll(strings.ReplaceAll(md, "\r\n", "\n"), "\r", "\n")
	_, after, ok := strings.Cut(norm, "\n## 结论")
	if !ok {
		if strings.HasPrefix(norm, "## 结论") {
			after = strings.TrimPrefix(norm, "## 结论")
		} else {
			return ""
		}
	}
	_, body, _ := strings.Cut(after, "\n")
	var lines []string
	for _, raw := range strings.Split(body, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "# ") {
			break
		}
		if line == "" {
			continue
		}
		line = strings.TrimSpace(strings.TrimPrefix(line, ">"))
		if line != "" {
			lines = append(lines, line)
			if len(lines) >= 3 {
				break
			}
		}
	}
	return strings.Join(lines, "\n")
}

// handleNotebookTopicUpdate POST /api/notebook/topic（支持更新正文 content、标题 title、状态 status）
func (s *Server) handleNotebookTopicUpdate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		TopicKey string  `json:"topic_key"`
		Key      string  `json:"key"` // 兼容别名
		Title    *string `json:"title"`
		Content  *string `json:"content"`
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
	store := s.notebookStore()
	var tp *notebook.Topic
	var content string
	var err error
	if req.Content != nil {
		tp, content, err = store.SetContent(key, *req.Content)
		if err != nil {
			if errors.Is(err, notebook.ErrNotFound) {
				errJSON(w, 404, "主题不存在："+key)
				return
			}
			errJSON(w, 500, err.Error())
			return
		}
	}
	if req.Title != nil && strings.TrimSpace(*req.Title) != "" {
		tp, err = store.SetTitle(key, *req.Title)
		if err != nil {
			if errors.Is(err, notebook.ErrNotFound) {
				errJSON(w, 404, "主题不存在："+key)
				return
			}
			errJSON(w, 500, err.Error())
			return
		}
	}
	if req.Status != nil && notebook.NormalizeStatus(*req.Status) != "" {
		tp, err = store.SetStatus(key, *req.Status)
		if err != nil {
			if errors.Is(err, notebook.ErrNotFound) {
				errJSON(w, 404, "主题不存在："+key)
				return
			}
			errJSON(w, 500, err.Error())
			return
		}
	}
	if tp == nil {
		tp, content, err = store.Get(key)
		if errors.Is(err, notebook.ErrNotFound) {
			errJSON(w, 404, "主题不存在："+key)
			return
		}
		if err != nil {
			errJSON(w, 500, err.Error())
			return
		}
	} else if content == "" {
		_, content, _ = store.Get(key)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "topic": notebookTopicView(*tp), "content": content})
}

// handleNotebookTopicArchive POST /api/notebook/topic/archive（body: {"topic_key":...}）
// 归档主题：md 文件移入 archive/ 子目录，默认列表不再返回；不删除不改写内容。
// 已归档主题重复归档幂等成功。
func (s *Server) handleNotebookTopicArchive(w http.ResponseWriter, r *http.Request) {
	s.notebookTopicArchiveAction(w, r, true)
}

// handleNotebookTopicRestore POST /api/notebook/topic/restore（body: {"topic_key":...}）
// 恢复主题：md 文件移回主目录，回到默认列表。未归档主题幂等成功。
func (s *Server) handleNotebookTopicRestore(w http.ResponseWriter, r *http.Request) {
	s.notebookTopicArchiveAction(w, r, false)
}

// notebookTopicArchiveAction 归档/恢复共用入口（仅方向不同）。
func (s *Server) notebookTopicArchiveAction(w http.ResponseWriter, r *http.Request, archive bool) {
	var req struct {
		TopicKey string `json:"topic_key"`
		Key      string `json:"key"` // 兼容别名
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
	var (
		tp  *notebook.Topic
		err error
	)
	if archive {
		tp, err = s.notebookStore().Archive(key)
	} else {
		tp, err = s.notebookStore().Restore(key)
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
