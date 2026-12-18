// Package server HTTP 路由 + SSE + 静态托管（对应 app/server.py 路由 1:1）。
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"xiaoman/internal/cliagent"
	"xiaoman/internal/config"
	"xiaoman/internal/db"
	"xiaoman/internal/dingtalk"
	"xiaoman/internal/dispatcher"
	"xiaoman/internal/events"
	"xiaoman/internal/iolayers"
	"xiaoman/internal/notebook"
	"xiaoman/internal/pipeline"
	"xiaoman/internal/quota"
	"xiaoman/internal/scheduler"
	"xiaoman/internal/settings"
	"xiaoman/internal/taskqueue"
	"xiaoman/internal/wechat"
)

// Server 聚合配置/DB/事件总线/调度员/引擎/队列/调度器/渠道。
type Server struct {
	cfg        *config.Config
	database   *db.DB
	bus        *events.Bus
	disp       *dispatcher.Dispatcher
	engine     *cliagent.Engine
	queue      *taskqueue.Queue
	sched      *scheduler.Scheduler
	dingtalkCh *dingtalk.Channel
	wechatCh   *wechat.Channel
	pl         *pipeline.Pipeline
	notebook   *notebook.Store
	startedAt  time.Time
}

// New 构造 Server。
func New(cfg *config.Config, database *db.DB, bus *events.Bus, disp *dispatcher.Dispatcher,
	engine *cliagent.Engine, queue *taskqueue.Queue, sched *scheduler.Scheduler,
	dingtalkCh *dingtalk.Channel, wechatCh *wechat.Channel, pl *pipeline.Pipeline) *Server {
	return &Server{
		cfg: cfg, database: database, bus: bus, disp: disp, engine: engine,
		queue: queue, sched: sched, dingtalkCh: dingtalkCh, wechatCh: wechatCh, pl: pl,
		notebook:  notebook.NewStore(cfg.NotebookDir),
		startedAt: time.Now(),
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	// 管理面板/状态类接口均为实时数据，禁止浏览器缓存旧响应。
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func errJSON(w http.ResponseWriter, code int, msg string) {
	// detail 对齐 FastAPI 的 {"detail": ...}；error 兼容既有调用方。
	writeJSON(w, code, map[string]any{"ok": false, "detail": msg, "error": msg})
}

// Handler 返回路由表（Go 1.22+ method patterns）。
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// 静态资源与首页
	fs := http.FileServer(http.Dir(s.cfg.StaticDir))
	mux.Handle("/", s.serveStatic(fs))
	mux.HandleFunc("/settings", s.handleSettingsRedirect)
	mux.HandleFunc("/index.html", func(w http.ResponseWriter, _ *http.Request) {
		http.ServeFile(w, nil, filepath.Join(s.cfg.StaticDir, "index.html"))
	})
	// 小满记事本页面（/notebook；同文件亦以 /notebook.html 静态可达）
	mux.HandleFunc("/notebook", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		http.ServeFile(w, r, filepath.Join(s.cfg.StaticDir, "notebook.html"))
	})

	// 基础 API
	mux.HandleFunc("/api/health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "time": db.Now()})
	})
	mux.HandleFunc("GET /api/agents", s.handleAgents)
	mux.HandleFunc("GET /api/quota", s.handleQuotaGet)
	mux.HandleFunc("POST /api/quota/cleanup", s.handleQuotaCleanup)
	mux.HandleFunc("/api/events", s.handleEvents)
	mux.HandleFunc("GET /api/history", s.handleHistory)
	mux.HandleFunc("GET /api/messages", s.handleMessages)
	mux.HandleFunc("GET /api/stream", s.handleStream)
	mux.HandleFunc("POST /api/tasks", s.handleTaskCreate)
	mux.HandleFunc("POST /api/tasks/upload", s.handleTaskUpload)
	mux.HandleFunc("GET /api/tasks/unfinished", s.handleUnfinishedTasks)
	mux.HandleFunc("GET /api/tasks/{task_id}", s.handleTaskDetail)
	mux.HandleFunc("DELETE /api/tasks/{task_id}", s.handleTaskCancel)
	mux.HandleFunc("GET /api/tasks", s.handleTaskList)

	// 小满记事本（以主题为单位聚合事项全过程）
	mux.HandleFunc("POST /api/notebook/entry", s.handleNotebookEntryCreate)
	mux.HandleFunc("GET /api/notebook/topics", s.handleNotebookTopicList)
	mux.HandleFunc("GET /api/notebook/topic", s.handleNotebookTopicDetail)
	mux.HandleFunc("POST /api/notebook/topic", s.handleNotebookTopicUpdate)
	mux.HandleFunc("POST /api/notebook/topic/archive", s.handleNotebookTopicArchive)
	mux.HandleFunc("POST /api/notebook/topic/restore", s.handleNotebookTopicRestore)
	mux.HandleFunc("DELETE /api/notebook/topic", s.handleNotebookTopicDelete)

	// 小满生活提醒与待办（由小满判断后写入，具时效性）
	mux.HandleFunc("GET /api/reminders", s.handleRemindersList)
	mux.HandleFunc("POST /api/reminders", s.handleReminderCreate)
	mux.HandleFunc("POST /api/reminders/{id}/done", s.handleReminderDone)
	mux.HandleFunc("DELETE /api/reminders/{id}", s.handleReminderDelete)

	// Agent session 管理
	mux.HandleFunc("GET /api/agent_sessions", s.handleAgentSessionsList)
	mux.HandleFunc("POST /api/agent_sessions/stop", s.handleAgentSessionStop)
	mux.HandleFunc("GET /api/agent_sessions/{session_row_id}", s.handleAgentSessionGet)
	mux.HandleFunc("POST /api/agent_sessions/{session_row_id}/close", s.handleAgentSessionClose)

	// 附件下载
	mux.HandleFunc("GET /files/{token}", s.handleFileDownload)

	// 设置
	mux.HandleFunc("GET /api/settings", s.handleSettingsGet)
	mux.HandleFunc("POST /api/settings", s.handleSettingsSave)
	mux.HandleFunc("POST /api/settings/test/dingtalk", s.handleSettingsTestDingtalk)
	mux.HandleFunc("POST /api/settings/test/llm", s.handleSettingsTestLLM)

	// 渠道状态与回调
	mux.HandleFunc("GET /api/dingtalk/status", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.dingtalkCh.Status())
	})
	mux.HandleFunc("POST /api/dingtalk/callback", s.handleDingtalkCallback)
	mux.HandleFunc("GET /api/wechat/status", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.wechatCh.Status())
	})
	mux.HandleFunc("POST /api/wechat/callback", s.handleWechatCallback)
	mux.HandleFunc("GET /api/wechat/qrcode", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.wechatCh.QRCodeStatus())
	})
	mux.HandleFunc("POST /api/wechat/qrcode/refresh", s.handleWechatQRRefresh)

	// 管理面板（/admin）
	mux.Handle("/admin", s.adminHandler())
	mux.Handle("/admin/", s.adminHandler())
	return mux
}

// serveStatic 静态文件兜底：目录/404 时回退 index.html（前端单页刷新场景）。
func (s *Server) serveStatic(fs http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" || r.URL.Path == "/index.html" {
			w.Header().Set("Cache-Control", "no-store")
			http.ServeFile(w, r, filepath.Join(s.cfg.StaticDir, "index.html"))
			return
		}
		full := filepath.Join(s.cfg.StaticDir, filepath.Clean("/"+r.URL.Path))
		if st, err := os.Stat(full); err != nil || st.IsDir() {
			// 保留 index.html 兜底（前端单页刷新场景），但留下明确告警，
			// 避免静态资源缺失被 200 回退掩盖成难排查的"页面内容不对"。
			log.Printf("[static] 静态资源缺失 path=%s static_dir=%s，已回退 index.html", r.URL.Path, s.cfg.StaticDir)
			w.Header().Set("Cache-Control", "no-store")
			http.ServeFile(w, r, filepath.Join(s.cfg.StaticDir, "index.html"))
			return
		}
		fs.ServeHTTP(w, r)
	})
}

func (s *Server) handleSettingsRedirect(w http.ResponseWriter, r *http.Request) {
	// /settings → /admin#settings（对应 Python 版 RedirectResponse）
	target := "/admin"
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	target += "#settings"
	http.Redirect(w, r, target, http.StatusTemporaryRedirect)
}

// ---------- /api/agents ----------

func (s *Server) handleAgents(w http.ResponseWriter, _ *http.Request) {
	specs := s.cfg.AgentSpecs()
	names := make([]string, 0, len(specs))
	for name := range specs {
		names = append(names, name)
	}
	sortStrings(names)
	agents := make([]map[string]any, 0, len(names))
	for _, name := range names {
		spec := specs[name]
		agents = append(agents, map[string]any{
			"name": name, "label": spec.Label, "description": spec.Description,
			"enabled": s.cfg.AgentEnabled(name),
		})
	}
	var exts []string
	for e := range s.cfg.UploadAllowedExts {
		exts = append(exts, e)
	}
	sortStrings(exts)
	writeJSON(w, http.StatusOK, map[string]any{
		"agents":          agents,
		"llm_configured":  s.cfg.LLMConfigured(),
		"llm_model":       orNilStr(s.cfg.LLMModel),
		"timeout_seconds": s.cfg.CLITimeoutSeconds,
		// 上传限制（前端上传按钮据此提示/预校验，实际校验以后端为准）
		"upload_max_mb":       s.cfg.MaxUploadMB,
		"upload_allowed_exts": exts,
	})
}

func orNilStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func sortStrings(ss []string) {
	for i := 1; i < len(ss); i++ {
		for j := i; j > 0 && ss[j-1] > ss[j]; j-- {
			ss[j-1], ss[j] = ss[j], ss[j-1]
		}
	}
}

// ---------- /api/quota ----------

func (s *Server) handleQuotaGet(w http.ResponseWriter, _ *http.Request) {
	snapshot := quota.GetQuotaSnapshot(false)
	glm, _ := snapshot["glm"].(map[string]any)
	codex, _ := snapshot["codex"].(map[string]any)
	collectedAt, _ := snapshot["collected_at"].(int64)
	available := snapshot != nil && (glm != nil || codex != nil)
	writeJSON(w, http.StatusOK, map[string]any{
		"glm": glm, "codex": codex,
		"collected_at": nilIfZero(collectedAt), "available": available,
	})
}

func nilIfZero(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func (s *Server) handleQuotaCleanup(w http.ResponseWriter, r *http.Request) {
	vacuum := r.URL.Query().Get("vacuum") == "true" || r.URL.Query().Get("vacuum") == "1"
	writeJSON(w, http.StatusOK, quota.CleanupExpired(s.database, vacuum))
}

// ---------- /api/events ----------

type eventPushRequest struct {
	Type      string `json:"type"`
	EventName string `json:"event_name"`
	Channel   string `json:"channel"`
	Source    string `json:"source"`
	Content   string `json:"content"`
	Timestamp any    `json:"timestamp"`
	// 顶层会话/线程 id：hook 转发脚本（codex 官方 hooks stdin 载荷）把它同时写在
	// payload.session_id 与请求体顶层；payload 解析不到时从顶层兜底补收。
	SessionID string         `json:"session_id"`
	ThreadID  string         `json:"thread_id"`
	Payload   map[string]any `json:"payload"`
	Metadata  map[string]any `json:"metadata"`
}

// agentCompletionEventNames agent 完成通知的事件名约定：命中即映射为 task_completed。
var agentCompletionEventNames = map[string]bool{
	"task_completed": true, "agent_completed": true, "agent_done": true,
	"agent_finish": true, "agent_finished": true, "agent_hook": true,
	"hook_completed": true,
}

// normalizeTimestamp timestamp 接受 epoch 秒或 ISO 字符串，统一转本地 ISO。
func normalizeTimestamp(value any) string {
	switch v := value.(type) {
	case float64:
		if v > 0 {
			return time.Unix(int64(v), 0).Format("2006-01-02T15:04:05")
		}
	case string:
		if strings.TrimSpace(v) != "" {
			if t, err := time.Parse("2006-01-02T15:04:05", strings.TrimSpace(v)); err == nil {
				return t.Format("2006-01-02T15:04:05")
			}
			if t, err := time.Parse(time.RFC3339, strings.TrimSpace(v)); err == nil {
				return t.Local().Format("2006-01-02T15:04:05")
			}
		}
	}
	return db.Now()
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		s.pushEvent(w, r)
	case http.MethodGet:
		s.listEvents(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		errJSON(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

// agentSessionIDOf 从事件 payload 提取 agent 侧会话 id（codex thread/rollout uuid、
// ACP session id、codebuddy 会话 id 等）。别名统一归一到 cli_session_id 字段：
// 优先级 cli_session_id > thread_id > thread-id > agent_session_id > session_id。
// session_id 兜底收录 codex 官方 hooks（Stop/Interrupt/PermissionRequest）stdin
// 载荷里的会话 id——hook 转发脚本把它放在 payload.session_id。
func agentSessionIDOf(payload map[string]any) string {
	for _, key := range []string{"cli_session_id", "thread_id", "thread-id", "agent_session_id", "session_id"} {
		if v, ok := payload[key].(string); ok {
			if s := strings.TrimSpace(v); s != "" && s != "default" {
				return s
			}
		}
	}
	return ""
}

// hookLikeEvent 是否 agent hook 类事件（完成回报 / 生命周期 hook）：
// 顶层 session_id/thread_id 兜底仅对这类事件生效。
func hookLikeEvent(channel, source string) bool {
	return strings.Contains(source, "hook") || strings.Contains(channel, "hook") ||
		channel == "codex" || channel == "zcode"
}

func (s *Server) pushEvent(w http.ResponseWriter, r *http.Request) {
	var req eventPushRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errJSON(w, 400, "请求体必须是 JSON")
		return
	}
	eventName := strings.TrimSpace(req.EventName)
	content := strings.TrimSpace(req.Content)
	channel := strings.TrimSpace(req.Channel)
	if channel == "" {
		channel = "api"
	}
	eventType := strings.TrimSpace(req.Type)
	if eventType == "" {
		eventType = events.TypeSystem
	}
	source := strings.TrimSpace(req.Source)
	// 所有事件都汇入共享会话；渠道来源仍用 channel 显式标识
	sessionID := s.cfg.SharedSessionID
	// agent 侧会话 id：直接从 payload 解析（源头回报），服务端不再回查会话文件
	agentSessionID := agentSessionIDOf(orEmptyMap(req.Payload))
	// 兜底：payload 解析不到时从请求体顶层补收（hook 转发脚本同时写在顶层），
	// 避免会话标识丢失。仅对 agent hook 类事件生效，防止把渠道会话 id 误当 CLI 会话 id。
	if agentSessionID == "" && hookLikeEvent(channel, source) {
		for _, cand := range []string{req.ThreadID, req.SessionID} {
			if s := strings.TrimSpace(cand); s != "" && s != "default" {
				agentSessionID = s
				break
			}
		}
	}

	if eventName == "" {
		errJSON(w, 400, "event_name 不能为空")
		return
	}
	if len([]rune(eventName)) > 100 {
		errJSON(w, 400, "event_name 超长（≤100 字符）")
		return
	}
	if content == "" {
		errJSON(w, 400, "content 不能为空")
		return
	}
	if len([]rune(content)) > 20000 {
		errJSON(w, 400, "content 超长（≤20000 字符）")
		return
	}
	if len([]rune(channel)) > 40 || len([]rune(eventType)) > 40 ||
		len([]rune(source)) > 120 || len([]rune(sessionID)) > 120 {
		errJSON(w, 400, "channel/type/source/session_id 超长")
		return
	}
	if req.Type != "" && !allowedEventTypes[eventType] {
		errJSON(w, 400, fmt.Sprintf(
			"不支持的 type：%s（可选 user_message/task_completed/email/system）", eventType))
		return
	}

	createdAt := normalizeTimestamp(req.Timestamp)
	// 事件名约定路由：未显式指定 type（或默认 system）时，agent 完成通知类
	// 事件名自动映射为 task_completed，走任务完成汇报链路
	if eventType == "" || eventType == events.TypeSystem {
		if agentCompletionEventNames[strings.ToLower(eventName)] {
			eventType = events.TypeTaskCompleted
		}
	}
	metadata := map[string]any{}
	if req.Payload != nil {
		metadata["payload"] = req.Payload
	}
	if req.Metadata != nil {
		metadata["metadata"] = req.Metadata
	}
	metaJSON, _ := json.Marshal(metadata)

	// 1. 接收即落库（event_logs，含 event_name/content/channel，可查可审计）。
	// 源头自带的 agent 会话 id 一并落列（cli_session_id），台账可按会话追踪。
	eventID, err := s.database.InsertEventLog(eventName, eventType, channel,
		content, source, sessionID, string(metaJSON), createdAt, agentSessionID)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	// codex 生命周期 hook（Stop/Interrupt/PermissionRequest 等非完成回报事件）
	// 自带 session_id：直接登记进复用表，外部 TUI 会话后续可凭该 id 续接，
	// 不再依赖 profile_scan 扫文件猜测归属。
	if agentSessionID != "" && eventType != events.TypeTaskCompleted {
		s.registerHookSession(channel, source, agentSessionID, orEmptyMap(req.Payload))
	}

	// 2. 转成内部 Event 走既有事件总线（pipeline.HandleEvent 消费）。
	// payload 扁平且键恒定：event_id/event_name/content/channel/source/timestamp +
	// payload/metadata（原始 dict 原样存放，空则空 dict）。
	payloadOut := map[string]any{
		"event_id": eventID, "event_name": eventName,
		"channel": channel, "source": source, "content": content,
		"timestamp": createdAt,
		"payload":   orEmptyMap(req.Payload), "metadata": orEmptyMap(req.Metadata),
	}
	// 源头会话 id 提升到事件顶层：汇报/播报/描述统一可读（task_completed
	// 分支会再用 hook 载荷覆写一次，别名归一逻辑一致）。
	if agentSessionID != "" {
		if cur, _ := payloadOut["cli_session_id"].(string); cur == "" {
			payloadOut["cli_session_id"] = agentSessionID
		}
	}
	if eventType == events.TypeTaskCompleted {
		// agent hook 完成通知：payload 字段提升到事件顶层，供完成汇报链路直接读取
		hook := orEmptyMap(req.Payload)
		// 别名归一：codex notify/app-server 的 thread_id 统一映射为 cli_session_id，
		// 台账（agent_runs）与复用表（agent_sessions）据此直接落库，免回查会话文件
		if sid := agentSessionIDOf(hook); sid != "" {
			hook["cli_session_id"] = sid
			agentSessionID = sid
		}
		out := ""
		if v, ok := hook["output"].(string); ok {
			out = v
		} else if v, ok := hook["output_tail"].(string); ok {
			out = v
		}
		r := []rune(out)
		if len(r) > 3000 {
			out = string(r[len(r)-3000:])
		}
		if _, ok := hook["output_tail"]; !ok {
			hook["output_tail"] = out
		}
		if _, ok := hook["output"]; !ok {
			hook["output"] = out
		}
		if _, ok := hook["agent"]; !ok {
			hook["agent"] = source
		}
		if _, ok := hook["task_id"]; !ok {
			hook["task_id"] = ""
		}
		if _, ok := hook["duration_ms"]; !ok {
			hook["duration_ms"] = 0 // describe() 会做 /1000，缺省兜 0 防 nil
		}
		for k, v := range hook {
			payloadOut[k] = v
		}
	}
	if err := s.bus.Emit(events.Event{
		Type: eventType, SessionID: sessionID, Name: eventName,
		Channel: channel, Source: source, Content: content,
		EventID: eventID, Payload: payloadOut, Metadata: orEmptyMap(req.Metadata),
	}); err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	fmt.Printf("[events] 外部事件已接收 id=%d name=%s channel=%s session=%s cli_session=%s\n",
		eventID, eventName, channel, sessionID, agentSessionID)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "event_id": eventID, "status": "accepted",
		"type": eventType, "channel": channel, "session_id": sessionID,
		"cli_session_id": agentSessionID,
		"received_at":    createdAt,
	})
}

var allowedEventTypes = map[string]bool{
	events.TypeUserMessage: true, events.TypeTaskCompleted: true,
	events.TypeEmail: true, events.TypeSystem: true,
}

// registerHookSession 把 hook 事件自带的 agent 会话 id 登记进复用表（best-effort）。
// 仅登记可识别的 CLI agent（codex hook 默认 agent=codex）；失败只记日志，
// 不影响事件主链路。
func (s *Server) registerHookSession(channel, source, cliSessionID string, payload map[string]any) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Printf("[events] hook session 登记异常（忽略）: %v\n", r)
		}
	}()
	agent, _ := payload["agent"].(string)
	if agent == "" {
		agent, _ = payload["hook_agent"].(string)
	}
	if agent == "" && (channel == "codex" || strings.Contains(source, "codex")) {
		agent = "codex"
	}
	agent = strings.ToLower(strings.TrimSpace(agent))
	if agent == "" {
		return
	}
	if _, ok := s.cfg.AgentSpecs()[agent]; !ok {
		return // 未知 agent：不登记，避免垃圾行
	}
	cwd, _ := payload["cwd"].(string)
	id, action, err := s.database.UpsertHookSession(agent, cliSessionID, cwd)
	if err != nil {
		fmt.Printf("[events] hook session 登记失败（忽略）agent=%s session=%s: %v\n",
			agent, cliSessionID, err)
		return
	}
	fmt.Printf("[events] hook 事件登记 agent 会话 id（%s）: agent=%s session=%s row=%d cwd=%s\n",
		action, agent, cliSessionID, id, cwd)
}

func (s *Server) listEvents(w http.ResponseWriter, r *http.Request) {
	limit := clampInt(queryInt(r, "limit", 50), 1, 200)
	eventName := r.URL.Query().Get("event_name")
	rows, err := s.database.ListEventLogs(limit, eventName)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if rows == nil {
		rows = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"total_shown": len(rows), "limit": limit,
		"event_name": eventName, "events": rows,
	})
}

// ---------- /api/history /api/messages ----------

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	sessionID := queryDefault(r, "session_id", s.cfg.SharedSessionID)
	q := r.URL.Query()
	if !q.Has("limit") && !q.Has("before_id") {
		msgs, err := s.database.GetHistory(sessionID, 100)
		if err != nil {
			errJSON(w, 500, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"session_id": sessionID, "messages": s.withAttachments(msgs),
		})
		return
	}
	var beforeID *int64
	if q.Has("before_id") {
		id, err := strconv.ParseInt(q.Get("before_id"), 10, 64)
		if err != nil {
			errJSON(w, 400, "before_id 必须是整数")
			return
		}
		beforeID = &id
	}
	limit := clampInt(queryInt(r, "limit", 30), 1, 500)
	msgs, hasMore, err := s.database.GetHistoryPage(sessionID, limit, beforeID)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	var nextBeforeID *int64
	if hasMore {
		nextBeforeID = &msgs[0].ID
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id": sessionID, "messages": s.withAttachments(msgs),
		"has_more": hasMore, "next_before_id": nextBeforeID,
	})
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	sessionID := queryDefault(r, "session_id", s.cfg.SharedSessionID)
	afterID := int64(queryInt(r, "after_id", 0))
	limit := clampInt(queryInt(r, "limit", 50), 1, 200)
	msgs, err := s.database.GetMessagesAfter(afterID, sessionID, limit)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"session_id": sessionID, "after_id": afterID, "messages": s.withAttachments(msgs),
	})
}

// withAttachments 每条消息附 attachments 列表与 runs（输出层 + 执行记录关联）。
func (s *Server) withAttachments(msgs []db.Message) []map[string]any {
	out := make([]map[string]any, 0, len(msgs))
	for _, m := range msgs {
		atts, err := s.database.AttachmentsForMessage(m.ID)
		if err != nil || atts == nil {
			atts = []db.Attachment{}
		}
		attViews := make([]map[string]any, 0, len(atts))
		for i := range atts {
			attViews = append(attViews, (&atts[i]).ToAPI())
		}
		runs, _ := s.database.GetRunsForMessage(m.ID)
		runMaps := make([]map[string]any, 0, len(runs))
		for i := range runs {
			runMaps = append(runMaps, db.RunToMap(&runs[i]))
		}
		var agentName any
		if m.AgentName != nil {
			agentName = *m.AgentName
		}
		out = append(out, map[string]any{
			"id": m.ID, "session_id": m.SessionID, "role": m.Role,
			"agent_name": agentName, "content": m.Content,
			"channel": m.Channel, "created_at": m.CreatedAt,
			"attachments": attViews, "runs": runMaps,
		})
	}
	return out
}

// ---------- /api/tasks ----------

func (s *Server) handleTaskCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SessionID   string `json:"session_id"`
		Content     string `json:"content"`
		CallbackURL string `json:"callback_url"`
		Channel     string `json:"channel"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, 400, map[string]any{"error": "请求体必须是 JSON"})
		return
	}
	content := strings.TrimSpace(req.Content)
	if content == "" {
		writeJSON(w, 400, map[string]any{"error": "消息不能为空"})
		return
	}
	channel := strings.TrimSpace(req.Channel)
	if channel == "" {
		channel = "web"
	}
	// 小满的设计：所有渠道共享同一会话；渠道来源用 channel 显式标识
	task, err := s.queue.CreateTask(s.cfg.SharedSessionID, content, req.CallbackURL, nil, channel)
	if err != nil {
		writeJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, s.taskView(task))
}

// handleTaskUpload Web 输入侧（multipart/form-data）：文本 + 附件上传。
func (s *Server) handleTaskUpload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeJSON(w, 400, map[string]any{"error": "multipart/form-data 解析失败"})
		return
	}
	sessionID := r.FormValue("session_id")
	if sessionID == "" {
		sessionID = "default"
	}
	content := strings.TrimSpace(r.FormValue("content"))
	callbackURL := r.FormValue("callback_url")
	channel := strings.TrimSpace(r.FormValue("channel"))
	if channel == "" {
		channel = "web"
	}
	files := r.MultipartForm.File["files"]
	if content == "" && len(files) == 0 {
		writeJSON(w, 400, map[string]any{"error": "消息与附件至少提供一项"})
		return
	}
	var tokens []string
	for _, fh := range files {
		f, err := fh.Open()
		if err != nil {
			writeJSON(w, 400, map[string]any{"error": fmt.Sprintf("%s: %v", fh.Filename, err)})
			return
		}
		data, err := ioReadAll(f)
		f.Close()
		if err != nil {
			writeJSON(w, 400, map[string]any{"error": fmt.Sprintf("%s: %v", fh.Filename, err)})
			return
		}
		att, err := iolayers.SaveUpload(s.database, data, fh.Filename, channel,
			fh.Header.Get("Content-Type"), "")
		if err != nil {
			writeJSON(w, 400, map[string]any{"error": fmt.Sprintf("%s: %v", fh.Filename, err)})
			return
		}
		tokens = append(tokens, att.Token)
	}
	task, err := s.queue.CreateTask(sessionID, content, callbackURL, tokens, channel)
	if err != nil {
		writeJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	view := s.taskView(task)
	view["attachment_tokens"] = tokens
	writeJSON(w, http.StatusAccepted, view)
}

func (s *Server) handleTaskList(w http.ResponseWriter, r *http.Request) {
	sessionID := r.URL.Query().Get("session_id")
	limit := clampInt(queryInt(r, "limit", 50), 1, 200)
	offset := maxInt(queryInt(r, "offset", 0), 0)
	rows, err := s.database.ListTasks(sessionID, limit, offset, "")
	if err != nil {
		writeJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	views := make([]map[string]any, 0, len(rows))
	for _, t := range rows {
		views = append(views, s.taskView(t))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"total_shown": len(views), "limit": limit, "offset": offset,
		"session_id": sessionID, "tasks": views,
	})
}

func (s *Server) handleUnfinishedTasks(w http.ResponseWriter, r *http.Request) {
	sessionID := r.URL.Query().Get("session_id")
	rows, err := s.database.UnfinishedTasks(sessionID)
	if err != nil {
		writeJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	views := make([]map[string]any, 0, len(rows))
	for _, t := range rows {
		views = append(views, s.taskView(t))
	}
	writeJSON(w, http.StatusOK, map[string]any{"session_id": sessionID, "tasks": views})
}

func (s *Server) handleTaskDetail(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("task_id")
	task, err := s.database.GetTask(id)
	if err != nil || task.ID == "" {
		writeJSON(w, 404, map[string]any{"error": "任务不存在"})
		return
	}
	writeJSON(w, http.StatusOK, s.taskView(task))
}

func (s *Server) handleTaskCancel(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("task_id")
	row, stoppingRuns, err := s.queue.CancelTask(id)
	if err != nil {
		writeJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	if row == nil || row.ID == "" {
		writeJSON(w, 404, map[string]any{"error": "任务不存在"})
		return
	}
	view := s.taskView(*row)
	if stoppingRuns == nil {
		stoppingRuns = []int64{}
	}
	view["stopping_runs"] = stoppingRuns
	writeJSON(w, http.StatusOK, view)
}

// taskView 任务出参（对应 _task_view；附上本次尝试的 agent_runs）。
func (s *Server) taskView(t db.Task) map[string]any {
	var runs []map[string]any
	if t.MessageID != nil {
		if rs, err := s.database.GetRunsForMessage(*t.MessageID); err == nil {
			runs = make([]map[string]any, 0, len(rs))
			for i := range rs {
				m := db.RunToMap(&rs[i])
				m["output_summary"] = truncateRunes(stringValue(m["output"]), 300)
				runs = append(runs, m)
			}
		}
	}
	if runs == nil {
		runs = []map[string]any{}
	}
	var sessionKey any
	if t.SessionKey != nil {
		sessionKey = *t.SessionKey
	}
	return map[string]any{
		"id": t.ID, "session_id": t.SessionID, "content": t.Content,
		"status": t.Status, "attempts": t.Attempts, "max_attempts": t.MaxAttempts,
		"message_id": t.MessageID, "reply_message_id": t.ReplyMessageID,
		"result": t.Result, "error": t.Error, "callback_url": t.CallbackURL,
		"created_at": t.CreatedAt, "updated_at": t.UpdatedAt,
		"started_at": t.StartedAt, "finished_at": t.FinishedAt,
		"duration_ms": t.DurationMs, "session_key": sessionKey, "channel": t.Channel,
		"runs": runs,
	}
}

// ---------- /api/agent_sessions ----------

func (s *Server) handleAgentSessionsList(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	agent := r.URL.Query().Get("agent")
	limit := clampInt(queryInt(r, "limit", 50), 1, 200)
	rows, err := s.database.ListAgentSessions(status, agent, "", limit)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if rows == nil {
		rows = []db.AgentSession{}
	}
	sessions := make([]db.AgentSession, 0, len(rows))
	sessions = append(sessions, rows...)
	writeJSON(w, http.StatusOK, map[string]any{
		"total_shown": len(sessions), "limit": limit,
		"status": status, "agent": agent, "sessions": sessions,
	})
}

func (s *Server) handleAgentSessionGet(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("session_row_id"), 10, 64)
	if err != nil {
		errJSON(w, 400, "session id 不合法")
		return
	}
	row, err := s.database.GetAgentSession(id)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if row == nil {
		writeJSON(w, 404, map[string]any{"error": "session 不存在"})
		return
	}
	writeJSON(w, http.StatusOK, row)
}

func (s *Server) handleAgentSessionClose(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("session_row_id"), 10, 64)
	if err != nil {
		errJSON(w, 400, "session id 不合法")
		return
	}
	row, err := s.database.CloseAgentSession(id, "closed_by_api")
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if row == nil {
		writeJSON(w, 404, map[string]any{"error": "session 不存在"})
		return
	}
	writeJSON(w, http.StatusOK, row)
}

func (s *Server) handleAgentSessionStop(w http.ResponseWriter, r *http.Request) {
	var req struct {
		CLISessionID string `json:"cli_session_id"`
		Reason       string `json:"reason"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.CLISessionID == "" {
		errJSON(w, 400, "cli_session_id 不能为空")
		return
	}
	reason := req.Reason
	if reason == "" {
		reason = "用户变更内容，已停止"
	}
	stopped := s.engine.StopCLISession(req.CLISessionID, reason, true)
	if stopped == nil {
		stopped = []int64{}
	}
	var stoppingRunIDs []int64
	if rows, err := s.database.RunningRunsByCLISession(req.CLISessionID); err == nil {
		for i := range rows {
			if rows[i].Status == "stopping" {
				stoppingRunIDs = append(stoppingRunIDs, rows[i].ID)
			}
		}
	}
	if stoppingRunIDs == nil {
		stoppingRunIDs = []int64{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"cli_session_id": req.CLISessionID, "stopped_run_ids": stopped,
		"stopped": len(stopped) > 0, "reason": reason,
		"stopping_run_ids": stoppingRunIDs,
	})
}

// ---------- 设置 ----------

func (s *Server) handleSettingsGet(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"settings":                 settings.PublicView(),
		"llm_configured":           s.cfg.LLMConfigured(),
		"dingtalk_channel_enabled": s.cfg.DingtalkChannelEnabled(),
	})
}

func (s *Server) handleSettingsSave(w http.ResponseWriter, r *http.Request) {
	var payload map[string]any
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
		errJSON(w, 400, "请求体必须是 JSON")
		return
	}
	errors := settings.Save(payload)
	if len(errors) > 0 {
		writeJSON(w, 400, map[string]any{"error": "校验失败", "errors": errors})
		return
	}
	// 钉钉或 LLM 相关字段变化时即时生效（无需重启服务）
	touched := settings.Flatten(payload)
	touchedDingtalk := false
	touchedLLM := false
	for k := range touched {
		if strings.HasPrefix(k, "dingtalk.") {
			touchedDingtalk = true
		}
		if strings.HasPrefix(k, "llm.") {
			touchedLLM = true
		}
	}
	if touchedDingtalk {
		s.restartDingtalkChannel()
	}
	if touchedLLM && s.disp != nil {
		if err := s.disp.ReloadModel(context.Background()); err != nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": true, "settings": settings.PublicView(),
				"dingtalk_channel_enabled": s.cfg.DingtalkChannelEnabled(),
				"warning":                  "配置已保存，但模型重载失败：" + err.Error(),
			})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "settings": settings.PublicView(),
		"dingtalk_channel_enabled": s.cfg.DingtalkChannelEnabled(),
	})
}

// restartDingtalkChannel 钉钉配置变更后重连通道（stop → 重置 enabled → start）。
func (s *Server) restartDingtalkChannel() {
	s.dingtalkCh.Stop()
	s.dingtalkCh.ResetEnabled()
	if err := s.dingtalkCh.Start(); err != nil {
		fmt.Printf("[dingtalk] 通道重连失败（配置已保存）: %v\n", err)
	}
}

func (s *Server) handleSettingsTestDingtalk(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	appKey := strFromBody(body, "app_key")
	if appKey == "" {
		appKey = s.cfg.DingtalkAppKey
	}
	appSecret := strFromBody(body, "app_secret")
	if appSecret == "" {
		appSecret = s.cfg.DingtalkAppSecret
	}
	if appKey == "" || appSecret == "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "message": "app_key / app_secret 未填写（留空时用已保存值，当前也没有）"})
		return
	}
	tokenURL := fmt.Sprintf("%s/gettoken?appkey=%s&appsecret=%s",
		s.cfg.DingtalkOAPIBase, queryEscape(appKey), queryEscape(appSecret))
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(tokenURL)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": "连接失败：" + err.Error()})
		return
	}
	defer resp.Body.Close()
	var data map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&data)
	if resp.StatusCode == 200 && data["access_token"] != nil && data["access_token"] != "" {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "message": "钉钉凭据有效（gettoken 成功）"})
		return
	}
	errmsg := ""
	if v, ok := data["errmsg"].(string); ok {
		errmsg = v
	} else if v, ok := data["message"].(string); ok {
		errmsg = v
	}
	if errmsg == "" {
		errmsg = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": false, "message": "gettoken 失败：" + errmsg})
}

func strFromBody(body map[string]any, key string) string {
	if body == nil {
		return ""
	}
	s, _ := body[key].(string)
	return strings.TrimSpace(s)
}

func (s *Server) handleSettingsTestLLM(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	baseURL := strFromBody(body, "base_url")
	if baseURL == "" {
		baseURL = s.cfg.EffectiveLLMBaseURL()
	}
	apiKey := strFromBody(body, "api_key")
	if apiKey == "" {
		apiKey = s.cfg.LLMAPIKey
	}
	model := strFromBody(body, "model")
	if model == "" {
		model = s.cfg.LLMModel
	}
	if apiKey == "" || model == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "message": "api_key / model 未配置"})
		return
	}
	proxyEnabled := s.cfg.LLMProxyEnabled
	if v, ok := body["proxy_enabled"].(bool); ok {
		proxyEnabled = v
	}
	proxyType := strFromBody(body, "proxy_type")
	if proxyType == "" {
		proxyType = s.cfg.LLMProxyType
	}
	proxyHost := strFromBody(body, "proxy_host")
	if _, exists := body["proxy_host"]; !exists {
		proxyHost = s.cfg.LLMProxyHost
	}
	proxyPort := s.cfg.LLMProxyPort
	if v, ok := body["proxy_port"]; ok && v != nil {
		switch t := v.(type) {
		case float64:
			proxyPort = int(t)
		case int:
			proxyPort = t
		}
	}
	proxyUsername := strFromBody(body, "proxy_username")
	if _, exists := body["proxy_username"]; !exists {
		proxyUsername = s.cfg.LLMProxyUsername
	}
	proxyPassword := strFromBody(body, "proxy_password")
	if proxyPassword == "" {
		proxyPassword = s.cfg.LLMProxyPassword
	}
	client, err := config.NewLLMHTTPClientWithProxy(
		10*time.Second, proxyEnabled, proxyType, proxyHost, proxyPort, proxyUsername, proxyPassword,
	)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": false, "message": "代理配置无效：" + err.Error()})
		return
	}
	if baseURL != "" {
		// 只探测可达性，404/401 也算通
		resp, err := client.Get(baseURL)
		if err != nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok": false, "message": "端点不可达：" + err.Error()})
			return
		}
		resp.Body.Close()
		proxyNote := ""
		if proxyEnabled {
			proxyNote = fmt.Sprintf("（经 %s://%s:%d 代理）", strings.ToLower(proxyType), proxyHost, proxyPort)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"message": fmt.Sprintf("端点可达（HTTP %d）%s；api_key/model 已填，保存后调度即用", resp.StatusCode, proxyNote)})
		return
	}
	// deepseek/dashscope 官方 provider 无需 base_url
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "message": "api_key/model 已填（官方 provider，无需 base_url）"})
}

// ---------- 渠道回调 ----------

func (s *Server) handleDingtalkCallback(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		errJSON(w, 400, "请求体必须是 JSON")
		return
	}
	result := s.dingtalkCh.HandleHTTPCallback(body)
	if errMsg, ok := result["error"].(string); ok && errMsg != "" {
		writeJSON(w, 400, result)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleWechatCallback(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		errJSON(w, 400, "请求体必须是 JSON")
		return
	}
	result := s.wechatCh.HandleHTTPCallback(body)
	if errMsg, ok := result["error"].(string); ok && errMsg != "" {
		writeJSON(w, 400, result)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Server) handleWechatQRRefresh(w http.ResponseWriter, _ *http.Request) {
	result := s.wechatCh.RefreshQRCode()
	if ok, _ := result["ok"].(bool); !ok {
		writeJSON(w, 400, result)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

// ---------- 附件下载 ----------

func (s *Server) handleFileDownload(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	att, err := s.database.GetAttachmentByToken(token)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if att == nil {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "附件不存在"})
		return
	}
	if st, ferr := os.Stat(att.LocalPath); ferr != nil || st.IsDir() {
		writeJSON(w, http.StatusGone, map[string]any{"error": "附件文件已不存在"})
		return
	}
	w.Header().Set("Content-Type", att.Mime)
	w.Header().Set("Content-Disposition",
		fmt.Sprintf("attachment; filename*=UTF-8''%s", queryEscape(att.OrigName)))
	http.ServeFile(w, r, att.LocalPath)
}

// Stop 等待后台任务退出（占位；优雅关闭由 main 统一协调）。
func (s *Server) Stop() {}
