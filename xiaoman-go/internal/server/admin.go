// admin.go 管理面板（/admin；对应 app/admin.py 的路由子集，行为对齐）。
//
// 板块：系统概览 / 任务台账（过滤/详情/重试/取消）/ 执行记录 / 定时任务 CRUD /
// 运行日志（logs 目录尾部查看）/ Skill 管理（data/skills 查看+编辑）/
// 记忆管理（memory.md、AGENTS.md 编辑）/ 工作区台账（workspaces 表只读分页）。
//
// 安全约束：只读/写白名单目录（logs/、data/skills、memory.md、AGENTS.md），
// resolve 后前缀校验防目录穿越；覆盖写之前落 .bak.<时间戳> 备份；可选访问令牌
// AGENT_HUB_ADMIN_TOKEN（X-Admin-Token 头或 ?token= 参数）。
package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"xiaoman/internal/agentprofiles"
	"xiaoman/internal/cliagent"
	"xiaoman/internal/config"
	"xiaoman/internal/db"
	"xiaoman/internal/scheduler"
)

const (
	logTailMaxLines = 800
	logMaxReadBytes = 512 * 1024
	editMaxBytes    = 512 * 1024
)

func adminToken() string { return strings.TrimSpace(osGetenv("AGENT_HUB_ADMIN_TOKEN")) }

func osGetenv(key string) string { return os.Getenv(key) }

func (s *Server) checkAdminToken(w http.ResponseWriter, r *http.Request) bool {
	token := adminToken()
	if token == "" {
		return true
	}
	provided := r.Header.Get("X-Admin-Token")
	if provided == "" {
		provided = r.URL.Query().Get("token")
	}
	if provided != token {
		errJSON(w, 401, "admin token 无效")
		return false
	}
	return true
}

func (s *Server) adminHandler() http.Handler {
	mux := http.NewServeMux()
	guard := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !s.checkAdminToken(w, r) {
				return
			}
			next(w, r)
		}
	}
	// 管理页 HTML（单文件原生 HTML/JS/CSS，已迁入 Go 版 static 目录）
	adminHTML := filepath.Join(s.cfg.StaticDir, "admin.html")
	page := func(w http.ResponseWriter, r *http.Request) {
		if _, err := os.Stat(adminHTML); err != nil {
			log.Printf("[admin] admin.html 缺失: %s（%v）", adminHTML, err)
		}
		http.ServeFile(w, r, adminHTML)
	}
	mux.HandleFunc("GET /admin", guard(page))
	mux.HandleFunc("GET /admin/api/learning", guard(s.learningView))
	mux.HandleFunc("POST /admin/api/learning", guard(s.learningAction))
	mux.HandleFunc("GET /admin/", func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/admin")
		if path == "" || path == "/" {
			guard(page)(w, r)
			return
		}
		if strings.HasPrefix(path, "/api/") {
			http.NotFound(w, r)
			return
		}
		// 静态资源（admin.html 的内联 JS 无额外资源；其余 404）
		http.NotFound(w, r)
	})
	mux.HandleFunc("GET /admin/api/agents", guard(s.adminAgents))
	mux.HandleFunc("PUT /admin/api/agents/{name}/runtime", guard(s.adminRuntime))
	mux.HandleFunc("POST /admin/api/agents/{name}/runtime/{action}", guard(s.adminRuntime))
	mux.HandleFunc("PUT /admin/api/agents/{name}", guard(s.adminAgentUpdate))
	mux.HandleFunc("GET /admin/api/channels", guard(s.adminChannels))
	mux.HandleFunc("GET /admin/api/overview", guard(s.adminOverview))
	mux.HandleFunc("GET /admin/api/tasks", guard(s.adminListTasks))
	mux.HandleFunc("GET /admin/api/tasks/{task_id}", guard(s.adminGetTask))
	mux.HandleFunc("POST /admin/api/tasks/{task_id}/retry", guard(s.adminRetryTask))
	mux.HandleFunc("POST /admin/api/tasks/{task_id}/cancel", guard(s.adminCancelTask))
	mux.HandleFunc("GET /admin/api/runs", guard(s.adminListRuns))
	mux.HandleFunc("GET /admin/api/runs/{run_id}", guard(s.adminGetRun))
	mux.HandleFunc("GET /admin/api/workspaces", guard(s.adminListWorkspaces))
	mux.HandleFunc("POST /admin/api/workspaces", guard(s.adminCreateWorkspace))
	mux.HandleFunc("GET /admin/api/workspaces/{key}", guard(s.adminGetWorkspace))
	mux.HandleFunc("PUT /admin/api/workspaces/{key}", guard(s.adminUpdateWorkspace))
	mux.HandleFunc("PATCH /admin/api/workspaces/{key}", guard(s.adminUpdateWorkspace))
	mux.HandleFunc("DELETE /admin/api/workspaces/{key}", guard(s.adminDeleteWorkspace))
	// 目录浏览（新增工作区选路径）+ 摘要一键刷新（异步 agent 生成，写回 summary）
	mux.HandleFunc("GET /admin/api/fs/dirs", guard(s.adminListDirs))
	mux.HandleFunc("POST /admin/api/workspaces/{key}/refresh_summary", guard(s.adminRefreshWorkspaceSummary))
	mux.HandleFunc("GET /admin/api/workspaces/{key}/refresh_summary", guard(s.adminWorkspaceSummaryStatus))
	mux.HandleFunc("GET /admin/api/schedules", guard(s.adminListSchedules))
	mux.HandleFunc("POST /admin/api/schedules", guard(s.adminCreateSchedule))
	mux.HandleFunc("POST /admin/api/schedules/{job_id}/update", guard(s.adminUpdateSchedule))
	mux.HandleFunc("POST /admin/api/schedules/{job_id}/run", guard(s.adminRunSchedule))
	mux.HandleFunc("DELETE /admin/api/schedules/{job_id}", guard(s.adminDeleteSchedule))
	mux.HandleFunc("GET /admin/api/schedules/{job_id}/runs", guard(s.adminScheduleRuns))
	mux.HandleFunc("GET /admin/api/logs", guard(s.adminListLogs))
	mux.HandleFunc("GET /admin/api/logs/view", guard(s.adminViewLog))
	mux.HandleFunc("GET /admin/api/skills", guard(s.adminListSkills))
	mux.HandleFunc("GET /admin/api/skills/view", guard(s.adminViewSkill))
	mux.HandleFunc("POST /admin/api/skills/save", guard(s.adminSaveSkill))
	mux.HandleFunc("GET /admin/api/memory", guard(s.adminGetMemory))
	mux.HandleFunc("POST /admin/api/memory/save", guard(s.adminSaveMemory))
	return mux
}

// backupFile 覆盖前备份：同目录 <name>.bak.<YYYYmmdd-HHMMSS>。
func backupFile(path string) string {
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	bak := fmt.Sprintf("%s.bak.%s", path, time.Now().Format("20060102-150405"))
	if data, err := os.ReadFile(path); err == nil {
		_ = os.WriteFile(bak, data, 0o644)
		return bak
	}
	return ""
}

// ---------- agents ----------

func (s *Server) adminAgents(w http.ResponseWriter, _ *http.Request) {
	specs := s.cfg.AgentSpecs()
	names := make([]string, 0, len(specs))
	for name := range specs {
		names = append(names, name)
	}
	sortStrings(names)
	agents := make([]map[string]any, 0, len(names))
	for _, name := range names {
		spec := specs[name]
		executable := ""
		if len(spec.Argv) > 0 {
			executable = spec.Argv[0]
		}
		// ACP agent 的 argv[0] 是 xiaoman 自身，真正探测的是底层 agent 命令。
		switch name {
		case "opcnode":
			executable = "opencode"
		case "omp":
			executable = "omp"
		case "antigravity":
			executable = "agy"
		}
		runtime := cliagent.RuntimeInfo(s.cfg, name)
		found := execLookPath(executable)
		if runtime != nil {
			found = runtime["path"] != ""
		}
		health := "未找到可执行命令"
		if found {
			health = "命令可执行，登录状态未检测"
		}
		agentType := "CLI"
		if config.IsACPAgent(name) {
			agentType = "ACP"
		}
		agents = append(agents, map[string]any{
			"name": name, "label": spec.Label, "type": agentType,
			"enabled": s.cfg.AgentEnabled(name), "available": found, "health": health, "runtime": runtime,
			"info": s.cfg.AgentInfo(name), "default_info": spec.Description,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"agents": agents})
}

func (s *Server) adminAgentUpdate(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var payload struct {
		Enabled *bool   `json:"enabled"`
		Info    *string `json:"info"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || (payload.Enabled == nil && payload.Info == nil) {
		errJSON(w, 400, "至少需要提供 enabled（布尔值）或 info（字符串）")
		return
	}
	if _, exists := s.cfg.AgentSpecs()[name]; !exists {
		errJSON(w, 400, "未知 agent 或无效配置")
		return
	}
	if errors := settingsSaveAgent(name, payload.Enabled, payload.Info); len(errors) > 0 {
		for _, msg := range errors {
			errJSON(w, 400, msg)
			return
		}
		errJSON(w, 400, "未知 agent 或无效配置")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name": name, "enabled": s.cfg.AgentEnabled(name), "info": s.cfg.AgentInfo(name)})
}

func (s *Server) adminChannels(w http.ResponseWriter, _ *http.Request) {
	dtStatus := s.dingtalkCh.Status()
	bindingsFile := filepath.Join(s.cfg.DataDir, "dingtalk_bindings.json")
	_, bindErr := os.Stat(bindingsFile)

	ws := s.wechatCh.Status()
	ilink := s.cfg.WechatTransport == "ilink"
	connected, _ := ws["ilink_connected"].(bool)
	if !connected {
		connected, _ = ws["connected"].(bool)
	}
	qrURL, _ := ws["qr_url"].(string)
	loginStatus, _ := ws["login_status"].(string)
	if loginStatus == "" {
		loginStatus = "idle"
	}
	qrNote := ""
	switch {
	case !s.cfg.WechatEnabled:
		qrNote = "微信通道被显式关闭（WECHAT_ENABLED=0 或 WECHAT_TRANSPORT=none）。去掉该设置并重启即恢复默认启用。"
	case ilink:
		qrNote = "后端可直接生成登录二维码（GET /api/wechat/qrcode）：用手机微信扫码或点开链接完成授权；二维码过期可点刷新。"
	default:
		qrNote = "当前接入层 " + s.cfg.WechatTransport + " 不需要后端二维码；改用 WECHAT_TRANSPORT=ilink 可由后端生成并展示扫码二维码。"
	}
	// 微信接入链路磁盘/环境检测（对齐 Python _wechat_install_state）
	npmRoot := filepath.Join(s.cfg.BaseDir, ".local", "npm", "node_modules", "@tencent-weixin")
	cliDir := filepath.Join(npmRoot, "openclaw-weixin-cli")
	pluginDir := filepath.Join(npmRoot, "openclaw-weixin")
	dirExists := func(p string) bool {
		st, err := os.Stat(p)
		return err == nil && st.IsDir()
	}
	wechatOut := map[string]any{}
	for k, v := range ws {
		wechatOut[k] = v
	}
	wechatOut["cli_installed"] = dirExists(cliDir)
	wechatOut["plugin_installed"] = dirExists(pluginDir)
	wechatOut["openclaw_host"] = execLookPath("openclaw")
	wechatOut["openclaw_host_required"] = s.cfg.WechatTransport == "openclaw"
	wechatOut["ilink_protocol"] = ilink
	wechatOut["qr_ready"] = ilink && s.cfg.WechatEnabled
	wechatOut["qr_note"] = qrNote
	wechatOut["media_dir_used"] = dirExists(s.cfg.WechatMediaDir)
	wechatOut["callback_endpoint"] = "/api/wechat/callback"
	wechatOut["qr_endpoint"] = "/api/wechat/qrcode"
	qrMessage := "请用手机微信扫描二维码完成授权（后端无法代扫）"
	if connected {
		qrMessage = "已扫码登录，长轮询收发中"
	}
	wechatOut["qr"] = map[string]any{
		"supported": ilink, "url": orNilStr(qrURL),
		"login_status": loginStatus, "ilink_connected": connected,
		"message": qrMessage,
	}
	wechatOut["env"] = map[string]any{
		"WECHAT_ENABLED": s.cfg.WechatEnabled, "WECHAT_TRANSPORT": s.cfg.WechatTransport,
		"webhook_configured": s.cfg.WechatWebhookURL != "",
		"callback_token_set": s.cfg.WechatCallbackToken != "",
		"ilink_state_dir":    s.cfg.WechatILinkStateDir,
	}
	wechatOut["setup_steps"] = []string{
		"① 无需任何环境变量：默认 WECHAT_ENABLED=1 / WECHAT_TRANSPORT=ilink，服务启动即自动拉起",
		"② 打开 GET /api/wechat/qrcode（或本卡片二维码位），用手机微信扫码 / 点开链接完成授权——后端无法代扫",
		"③ 二维码过期：点「刷新二维码」或 POST /api/wechat/qrcode/refresh",
		"④ 观察 GET /api/wechat/status：ilink_connected=true 即已在线；入站消息自动进调度员任务队列",
		"⑤ 可选：bot_token / 游标持久化在 AGENT_HUB_WECHAT_ILINK_STATE_DIR（默认 data/wechat，权限 0600）",
		"⑥ 若要关闭微信：显式设 WECHAT_ENABLED=0 或 WECHAT_TRANSPORT=none 并重启",
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"dingtalk": map[string]any{
			"enabled":          s.cfg.DingtalkChannelEnabled(),
			"credentials_ok":   s.cfg.DingtalkConfigured(),
			"stream_mode":      true,
			"bindings_file":    bindingsFile,
			"bindings_present": bindErr == nil,
			"status":           dtStatus,
		},
		"wechat":     wechatOut,
		"checked_at": time.Now().Format("2006-01-02 15:04:05"),
	})
}

// ---------- overview ----------

func (s *Server) adminOverview(w http.ResponseWriter, _ *http.Request) {
	taskCounts, _ := s.database.CountTasksByStatus()
	runCounts, _ := s.database.CountRunsByStatus()
	events, _ := s.database.ListEventLogs(10, "")
	if events == nil {
		events = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		// service.runtime 标识当前运行时版本。
		"service": map[string]any{
			"pid":            os.Getpid(),
			"uptime_seconds": int(time.Since(s.startedAt).Seconds()),
			"runtime":        runtime.Version(),
			"host":           s.cfg.Host,
			"port":           s.cfg.Port,
			"db_path":        s.cfg.DBPath,
		},
		"llm": map[string]any{
			"provider":   s.cfg.LLMProvider,
			"model":      orModel(s.cfg.LLMModel),
			"configured": s.cfg.LLMConfigured(),
			"base_url":   s.cfg.LLMBaseURL,
		},
		"queue": map[string]any{
			"workers":      maxInt(s.cfg.TaskWorkers, 1),
			"max_attempts": s.cfg.TaskMaxAttempts,
			"backlog":      s.queue.QueueBacklog(),
		},
		"tasks_by_status": taskCounts,
		"runs_by_status":  runCounts,
		"channels": map[string]any{
			"dingtalk_enabled":    s.cfg.DingtalkChannelEnabled(),
			"completion_hook_url": s.cfg.AgentHubCallbackURL,
		},
		"agents":        enabledAgents(s.cfg),
		"skills_dir":    s.cfg.CustomSkillsDir,
		"logs_dir":      s.logsDir(),
		"recent_events": events,
	})
}

func orModel(model string) string {
	if strings.TrimSpace(model) == "" {
		return "（未配置）"
	}
	return model
}

func enabledAgents(cfg *config.Config) []string {
	var out []string
	for _, name := range []string{"codex", "claude", "codebuddy", "opcnode", "omp", "mock"} {
		if _, exists := cfg.AgentSpecs()[name]; exists && cfg.AgentEnabled(name) {
			out = append(out, name)
		}
	}
	return out
}

// ---------- tasks / runs ----------

func (s *Server) adminListTasks(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	limit := clampInt(queryInt(r, "limit", 50), 1, 200)
	offset := maxInt(queryInt(r, "offset", 0), 0)
	rows, err := s.database.ListTasks("", limit, offset, status)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	views := make([]map[string]any, 0, len(rows))
	for _, t := range rows {
		views = append(views, s.taskView(t))
	}
	byStatus, _ := s.database.CountTasksByStatus()
	writeJSON(w, http.StatusOK, map[string]any{
		"tasks": views, "count": len(views), "by_status": byStatus,
		"total_shown": len(views), "limit": limit, "offset": offset})
}

func (s *Server) adminGetTask(w http.ResponseWriter, r *http.Request) {
	task, err := s.database.GetTask(r.PathValue("task_id"))
	if err != nil || task.ID == "" {
		errJSON(w, 404, "任务不存在")
		return
	}
	writeJSON(w, http.StatusOK, s.taskView(task))
}

func (s *Server) adminRetryTask(w http.ResponseWriter, r *http.Request) {
	row, err := s.queue.RetryTask(r.PathValue("task_id"))
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if row == nil {
		errJSON(w, 404, "任务不存在")
		return
	}
	writeJSON(w, http.StatusOK, s.taskView(*row))
}

func (s *Server) adminCancelTask(w http.ResponseWriter, r *http.Request) {
	row, stoppingRuns, err := s.queue.CancelTask(r.PathValue("task_id"))
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if row == nil || row.ID == "" {
		errJSON(w, 404, "任务不存在")
		return
	}
	if stoppingRuns == nil {
		stoppingRuns = []int64{}
	}
	view := s.taskView(*row)
	view["stopping_runs"] = stoppingRuns
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) adminListRuns(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	limit := clampInt(queryInt(r, "limit", 50), 1, 200)
	rows, err := s.database.ListRuns(status, limit)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	out := make([]map[string]any, 0, len(rows))
	for i := range rows {
		m := db.RunToMap(&rows[i])
		m["output_summary"] = truncateRunes(stringValue(m["output"]), 300)
		out = append(out, m)
	}
	byStatus, _ := s.database.CountRunsByStatus()
	writeJSON(w, http.StatusOK, map[string]any{
		"runs": out, "count": len(out), "by_status": byStatus,
		"total_shown": len(out), "limit": limit})
}

func stringValue(v any) string {
	s, _ := v.(string)
	return s
}

func (s *Server) adminGetRun(w http.ResponseWriter, r *http.Request) {
	id := parseID(w, r.PathValue("run_id"))
	if id < 0 {
		return
	}
	run, err := s.database.GetRun(id)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if run == nil {
		errJSON(w, 404, "执行记录不存在")
		return
	}
	writeJSON(w, http.StatusOK, db.RunToMap(run))
}

func parseID(w http.ResponseWriter, raw string) int64 {
	var n int64
	if _, err := fmt.Sscanf(raw, "%d", &n); err != nil || n <= 0 {
		errJSON(w, 400, "id 不合法")
		return -1
	}
	return n
}

// ---------- workspaces（工作区台账 CRUD） ----------

// workspaceView 管理页出参：展示字段（名称/路径/用途摘要/常用 agent/最近任务/
// 更新时间）+ path_exists（路径当前是否存在，前端据此标注 ⚠）。
// task_desc 全文不进列表出参，由 GET /admin/api/workspaces/{key} 详情返回。
func workspaceView(w db.Workspace) map[string]any {
	_, err := os.Stat(w.Path)
	return map[string]any{
		"id": w.ID, "name": w.Name, "path": w.Path,
		"summary": w.Summary, "agents": w.Agents,
		"last_task": w.LastTask, "updated_at": w.UpdatedAt,
		"path_exists": err == nil,
	}
}

// workspacePayload 工作区新增/编辑入参。指针字段：未传 = 保留原值（PATCH 语义）；
// 传了（含空串）= 覆盖。name/path 必填且校验；task_desc 全文可编辑。
type workspacePayload struct {
	Name     *string `json:"name"`
	Path     *string `json:"path"`
	Summary  *string `json:"summary"`
	Agents   *string `json:"agents"`
	LastTask *string `json:"last_task"`
	TaskDesc *string `json:"task_desc"`
}

func (p *workspacePayload) toWrite() db.WorkspaceWrite {
	w := db.WorkspaceWrite{}
	if p.Name != nil {
		w.Name = strings.TrimSpace(*p.Name)
	}
	w.Path = p.Path
	w.Summary = p.Summary
	w.Agents = p.Agents
	w.LastTask = p.LastTask
	w.TaskDesc = p.TaskDesc
	return w
}

// resolveWorkspaceKey 按 {key} 定位工作区：纯数字按 id，否则按名称。
// 找不到 / 出错时已写好响应并返回 nil。
func (s *Server) resolveWorkspaceKey(w http.ResponseWriter, key string) *db.Workspace {
	key = strings.TrimSpace(key)
	if key == "" {
		errJSON(w, 400, "缺少工作区 id 或名称")
		return nil
	}
	var row *db.Workspace
	var err error
	if id, convErr := strconv.ParseInt(key, 10, 64); convErr == nil {
		row, err = s.database.GetWorkspaceByID(id)
	} else {
		row, err = s.database.GetWorkspaceByName(key)
	}
	if err != nil {
		errJSON(w, 500, err.Error())
		return nil
	}
	if row == nil {
		errJSON(w, 404, "工作区不存在："+key)
		return nil
	}
	return row
}

// pathWarnings 保存后告警：path 当前不存在或不可访问（允许保存，但界面明确标注）。
func pathWarnings(row db.Workspace) []string {
	out := []string{}
	if _, err := os.Stat(row.Path); err != nil {
		out = append(out, "path 当前不存在或不可访问："+row.Path+
			"（已按绝对路径保存；目录创建后即可正常使用）")
	}
	return out
}

// nameTakenJSON 名称唯一冲突（结构化错误：code=name_conflict，HTTP 409）。
func nameTakenJSON(w http.ResponseWriter, name string) {
	writeJSON(w, http.StatusConflict, map[string]any{
		"ok":     false,
		"code":   "name_conflict",
		"error":  "工作区名称已存在：" + name,
		"detail": "工作区名称已存在：" + name + "（name 唯一，请换一个名称）",
	})
}

// adminListWorkspaces GET /admin/api/workspaces?limit=&offset= —— 分页查询
// （列表不含 task_desc 全文）。台账行数有限，直接复用 ListWorkspaces 后内存切片。
func (s *Server) adminListWorkspaces(w http.ResponseWriter, r *http.Request) {
	limit := clampInt(queryInt(r, "limit", 50), 1, 200)
	offset := maxInt(queryInt(r, "offset", 0), 0)
	rows, err := s.database.ListWorkspaces()
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	total := len(rows)
	page := make([]map[string]any, 0, limit)
	if offset < total {
		end := offset + limit
		if end > total {
			end = total
		}
		for _, row := range rows[offset:end] {
			page = append(page, workspaceView(row))
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"workspaces": page, "count": len(page), "total": total,
		"limit": limit, "offset": offset, "has_more": offset+len(page) < total,
	})
}

// adminGetWorkspace GET /admin/api/workspaces/{id|name} —— 详情（含 task_desc 全文）。
func (s *Server) adminGetWorkspace(w http.ResponseWriter, r *http.Request) {
	row := s.resolveWorkspaceKey(w, r.PathValue("key"))
	if row == nil {
		return
	}
	view := workspaceView(*row)
	view["task_desc"] = row.TaskDesc
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "workspace": view, "warnings": pathWarnings(*row)})
}

// validateWorkspacePayload 新增/编辑共用的参数校验：name 非空、path 非空绝对路径、
// task_desc 不超上限。返回是否通过（不通过时已写响应）。
func validateWorkspacePayload(w http.ResponseWriter, p *workspacePayload, requireName, requirePath bool) bool {
	if requireName && (p.Name == nil || strings.TrimSpace(*p.Name) == "") {
		errJSON(w, 400, "name 必填")
		return false
	}
	if p.Name != nil && strings.TrimSpace(*p.Name) == "" {
		errJSON(w, 400, "name 不能为空")
		return false
	}
	if requirePath && p.Path == nil {
		errJSON(w, 400, "path 必填（绝对路径）")
		return false
	}
	if p.Path != nil {
		path := strings.TrimSpace(*p.Path)
		if path == "" {
			errJSON(w, 400, "path 不能为空（如需保留原值请不要传 path 字段）")
			return false
		}
		if !filepath.IsAbs(path) {
			errJSON(w, 400, "path 必须为绝对路径："+path)
			return false
		}
	}
	if p.TaskDesc != nil && len(*p.TaskDesc) > db.MaxTaskDescBytes {
		errJSON(w, 400, fmt.Sprintf("task_desc %d 字节超过上限 %dKB",
			len(*p.TaskDesc), db.MaxTaskDescBytes/1024))
		return false
	}
	return true
}

// adminCreateWorkspace POST /admin/api/workspaces —— 新增工作区。
// name 唯一（冲突返回 409 code=name_conflict）；path 必须为绝对路径；
// path 不存在时仍保存，但响应带 warnings 提示。
func (s *Server) adminCreateWorkspace(w http.ResponseWriter, r *http.Request) {
	var body workspacePayload
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		errJSON(w, 400, "请求体必须是 JSON")
		return
	}
	if !validateWorkspacePayload(w, &body, true, true) {
		return
	}
	name := strings.TrimSpace(*body.Name)
	if existing, err := s.database.GetWorkspaceByName(name); err != nil {
		errJSON(w, 500, err.Error())
		return
	} else if existing != nil {
		nameTakenJSON(w, name)
		return
	}
	row, err := s.database.UpsertWorkspace(body.toWrite())
	if err != nil {
		if errors.Is(err, db.ErrWorkspaceNameTaken) {
			nameTakenJSON(w, name)
			return
		}
		errJSON(w, 500, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok": true, "workspace": workspaceView(*row), "warnings": pathWarnings(*row)})
}

// adminUpdateWorkspace PUT/PATCH /admin/api/workspaces/{id|name} —— 更新工作区。
// 指针字段未传保留原值（幂等：重复提交同一份内容结果一致）；传 name 可改名；
// 改成已存在的名称返回 409。写入统一走 db.UpsertWorkspace（与内部工具同一实现）。
func (s *Server) adminUpdateWorkspace(w http.ResponseWriter, r *http.Request) {
	row := s.resolveWorkspaceKey(w, r.PathValue("key"))
	if row == nil {
		return
	}
	var body workspacePayload
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		errJSON(w, 400, "请求体必须是 JSON")
		return
	}
	if !validateWorkspacePayload(w, &body, false, false) {
		return
	}
	if body.Name != nil {
		if newName := strings.TrimSpace(*body.Name); newName != row.Name {
			if other, err := s.database.GetWorkspaceByName(newName); err != nil {
				errJSON(w, 500, err.Error())
				return
			} else if other != nil {
				nameTakenJSON(w, newName)
				return
			}
		}
	}
	ups := body.toWrite()
	ups.ID = row.ID // 按 id 定位更新（支持改名），避免按 name upsert 误建新行
	updated, err := s.database.UpsertWorkspace(ups)
	if err != nil {
		if errors.Is(err, db.ErrWorkspaceNameTaken) {
			taken := ""
			if body.Name != nil {
				taken = strings.TrimSpace(*body.Name)
			}
			nameTakenJSON(w, taken)
			return
		}
		errJSON(w, 500, err.Error())
		return
	}
	if updated == nil {
		errJSON(w, 404, "工作区不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "workspace": workspaceView(*updated), "warnings": pathWarnings(*updated)})
}

// adminDeleteWorkspace DELETE /admin/api/workspaces/{id|name} —— 删除台账记录
// （只删记录，不动磁盘目录）。目标不存在返回 404。
func (s *Server) adminDeleteWorkspace(w http.ResponseWriter, r *http.Request) {
	row := s.resolveWorkspaceKey(w, r.PathValue("key"))
	if row == nil {
		return
	}
	ok, err := s.database.DeleteWorkspace(row.ID)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if !ok {
		errJSON(w, 404, "工作区不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "deleted": map[string]any{"id": row.ID, "name": row.Name},
		"note": "已删除台账记录（不影响磁盘目录）"})
}

// ---------- schedules ----------

func formatJobView(row *db.ScheduledJob) map[string]any {
	triggerDesc := "cron " + row.Cron
	if row.TriggerType != "cron" {
		sec := int64(0)
		if row.IntervalSeconds != nil {
			sec = *row.IntervalSeconds
		}
		triggerDesc = fmt.Sprintf("每 %d 秒", sec)
	}
	payload := row.Payload
	if r := []rune(payload); len(r) > 300 {
		payload = string(r[:300])
	}
	return map[string]any{
		"id": row.ID, "name": row.Name, "kind": row.Kind,
		"trigger_type": row.TriggerType, "cron": row.Cron,
		"interval_seconds": row.IntervalSeconds, "payload": payload,
		"trigger_desc": triggerDesc,
		"session_key":  row.SessionKey, "timeout_seconds": row.TimeoutSeconds,
		"enabled": row.Enabled, "last_run_at": row.LastRunAt,
		"last_status": row.LastStatus, "next_run_at": row.NextRunAt,
		"created_at": row.CreatedAt, "updated_at": row.UpdatedAt,
	}
}

func (s *Server) adminListSchedules(w http.ResponseWriter, _ *http.Request) {
	rows, err := s.database.ListJobs(false)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	out := make([]map[string]any, 0, len(rows))
	for i := range rows {
		out = append(out, formatJobView(&rows[i]))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"jobs": out, "count": len(out),
		"scheduler_running": s.sched.Running(),
		"backend":           scheduler.BackendName(),
		"timezone":          scheduler.TZName,
	})
}

func (s *Server) adminCreateSchedule(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name           string `json:"name"`
		Kind           string `json:"kind"`
		Trigger        string `json:"trigger"`
		Payload        string `json:"payload"`
		SessionKey     string `json:"session_key"`
		TimeoutSeconds int    `json:"timeout_seconds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		errJSON(w, 400, "请求体必须是 JSON")
		return
	}
	row, err := s.sched.CreateJob(body.Name, body.Kind, body.Trigger, body.Payload,
		body.SessionKey, body.TimeoutSeconds)
	if err != nil {
		errJSON(w, 400, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": formatJobView(row)})
}

func (s *Server) adminUpdateSchedule(w http.ResponseWriter, r *http.Request) {
	id := parseID(w, r.PathValue("job_id"))
	if id < 0 {
		return
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		errJSON(w, 400, "请求体必须是 JSON")
		return
	}
	updates := map[string]any{}
	for _, key := range []string{"name", "kind", "trigger", "payload", "session_key"} {
		if v, ok := body[key].(string); ok && strings.TrimSpace(v) != "" {
			updates[key] = v
		}
	}
	if v, ok := body["timeout_seconds"].(float64); ok && v > 0 {
		updates["timeout_seconds"] = int(v)
	}
	if v, ok := body["enabled"]; ok {
		updates["enabled"] = v
	}
	row, err := s.sched.UpdateJob(id, updates)
	if err != nil {
		errJSON(w, 400, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "job": formatJobView(row)})
}

func (s *Server) adminRunSchedule(w http.ResponseWriter, r *http.Request) {
	id := parseID(w, r.PathValue("job_id"))
	if id < 0 {
		return
	}
	row, err := s.database.GetJob(id)
	if err != nil || row == nil {
		errJSON(w, 404, "定时任务不存在")
		return
	}
	result := s.sched.RunJobOnce(id, true)
	// 字段对齐 app/admin.py：前端只读 note；额外保留执行结果便于脚本排查。
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "job_id": id, "name": row.Name,
		"note": "已触发，稍后点「日志」查看执行结果",
		"run":  result,
	})
}

func (s *Server) adminDeleteSchedule(w http.ResponseWriter, r *http.Request) {
	id := parseID(w, r.PathValue("job_id"))
	if id < 0 {
		return
	}
	ok, err := s.sched.DeleteJob(id)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if !ok {
		errJSON(w, 404, "定时任务不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "job_id": id, "note": "已删除（含执行历史）"})
}

func (s *Server) adminScheduleRuns(w http.ResponseWriter, r *http.Request) {
	id := parseID(w, r.PathValue("job_id"))
	if id < 0 {
		return
	}
	limit := clampInt(queryInt(r, "limit", 10), 1, 50)
	rows, err := s.sched.ListJobRuns(id, limit)
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	var job any
	if row, err := s.database.GetJob(id); err == nil && row != nil {
		job = formatJobView(row)
	}
	writeJSON(w, http.StatusOK, map[string]any{"job": job, "runs": rows})
}

// ---------- logs ----------

func (s *Server) logsDir() string {
	if v := osGetenv("AGENT_HUB_ADMIN_LOGS_DIR"); v != "" {
		return v
	}
	return filepath.Join(s.cfg.BaseDir, "logs")
}

func (s *Server) adminListLogs(w http.ResponseWriter, _ *http.Request) {
	dir := s.logsDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"logs": []map[string]any{}, "logs_dir": dir,
			"note": "日志目录不存在（可设 AGENT_HUB_ADMIN_LOGS_DIR）"})
		return
	}
	var logs []map[string]any
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		logs = append(logs, map[string]any{
			"name": e.Name(), "size": info.Size(),
			"mtime": info.ModTime().Format("2006-01-02 15:04:05"),
		})
	}
	if logs == nil {
		logs = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"logs": logs, "logs_dir": dir})
}

func (s *Server) adminViewLog(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	lines := clampInt(queryInt(r, "lines", 200), 1, logTailMaxLines)
	// 目录穿越守卫：name 解析后必须仍在 logs 目录之下
	if name == "" || strings.ContainsAny(name, "/\\") || name == "." || name == ".." {
		errJSON(w, 400, "非法文件名")
		return
	}
	path := filepath.Join(s.logsDir(), name)
	if filepath.Dir(path) != s.logsDir() {
		errJSON(w, 400, "路径越界")
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		errJSON(w, 404, "文件不存在")
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		errJSON(w, 404, "文件不存在")
		return
	}
	truncated := len(b) > logMaxReadBytes
	if truncated {
		b = b[len(b)-logMaxReadBytes:]
	}
	allLines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(allLines) > lines {
		allLines = allLines[len(allLines)-lines:]
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name": name, "size": info.Size(), "truncated": truncated,
		"lines": lines, "content": strings.Join(allLines, "\n")})
}

// ---------- skills ----------

func (s *Server) skillsDir() string { return s.cfg.CustomSkillsDir }

func (s *Server) adminListSkills(w http.ResponseWriter, _ *http.Request) {
	dir := s.skillsDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"skills": []map[string]any{}, "dir": dir})
		return
	}
	var skills []map[string]any
	for _, e := range entries {
		if e.IsDir() {
			skillMd := filepath.Join(dir, e.Name(), "SKILL.md")
			if _, err := os.Stat(skillMd); err == nil {
				skills = append(skills, s.describeSkill(skillMd, e.Name()+"/SKILL.md"))
			}
			continue
		}
		if strings.HasSuffix(e.Name(), ".md") {
			skills = append(skills, s.describeSkill(filepath.Join(dir, e.Name()), e.Name()))
		}
	}
	if skills == nil {
		skills = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"skills": skills, "dir": dir})
}

// describeSkill 对齐 app/admin.py 的 _describe_skill 出参。
func (s *Server) describeSkill(path, rel string) map[string]any {
	fileName := filepath.Base(path)
	dirStyle := fileName == "SKILL.md"
	name := strings.TrimSuffix(fileName, ".md")
	if dirStyle {
		name = filepath.Base(filepath.Dir(path))
	}
	desc := ""
	if b, err := os.ReadFile(path); err == nil {
		content := string(b)
		if strings.HasPrefix(content, "---") {
			for _, line := range strings.Split(content, "\n") {
				if strings.HasPrefix(strings.TrimSpace(line), "description:") {
					desc = strings.TrimSpace(strings.SplitN(strings.TrimSpace(line), "description:", 2)[1])
					break
				}
			}
		}
		if desc == "" {
			for _, line := range strings.Split(content, "\n") {
				s := strings.TrimSpace(line)
				if (strings.HasPrefix(s, "# ") || strings.HasPrefix(s, "## ")) && len(s) > 2 {
					desc = strings.TrimSpace(strings.TrimLeft(s, "#"))
					break
				}
			}
		}
	}
	info := map[string]any{
		"name": name, "file": fileName, "path": rel, "dir_style": dirStyle,
		"description": truncateRunes(desc, 120),
	}
	if st, err := os.Stat(path); err == nil {
		info["size"] = st.Size()
		info["mtime"] = st.ModTime().Format("2006-01-02 15:04:05")
	}
	return info
}

func (s *Server) adminViewSkill(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	if rel == "" {
		rel = r.URL.Query().Get("name")
	}
	if rel == "" || strings.Contains(rel, "..") || strings.HasPrefix(rel, "/") {
		errJSON(w, 400, "非法路径")
		return
	}
	path := filepath.Join(s.skillsDir(), rel)
	absSkills, _ := filepath.Abs(s.skillsDir())
	absPath, _ := filepath.Abs(path)
	if !strings.HasPrefix(absPath, absSkills+string(os.PathSeparator)) {
		errJSON(w, 400, "路径越界")
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		errJSON(w, 404, "文件不存在")
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		name = strings.TrimSuffix(filepath.Base(rel), ".md")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name": name, "path": rel, "content": string(b)})
}

func (s *Server) adminSaveSkill(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path    string `json:"path"`
		Name    string `json:"name"`
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		errJSON(w, 400, "请求体必须是 JSON")
		return
	}
	rel := body.Path
	if rel == "" {
		if body.Name == "" {
			errJSON(w, 400, "path 或 name 必填")
			return
		}
		rel = body.Name
		if !strings.HasSuffix(rel, ".md") {
			rel += ".md"
		}
	}
	if rel == "" || strings.Contains(rel, "..") || strings.HasPrefix(rel, "/") {
		errJSON(w, 400, "非法路径")
		return
	}
	if len([]rune(body.Content)) > editMaxBytes {
		errJSON(w, 400, "内容超过编辑上限 512KB")
		return
	}
	path := filepath.Join(s.skillsDir(), rel)
	absSkills, _ := filepath.Abs(s.skillsDir())
	absPath, _ := filepath.Abs(path)
	if !strings.HasPrefix(absPath, absSkills+string(os.PathSeparator)) {
		errJSON(w, 400, "路径越界")
		return
	}
	_ = os.MkdirAll(filepath.Dir(absPath), 0o755)
	bak := backupFile(absPath)
	if err := os.WriteFile(absPath, []byte(body.Content), 0o644); err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	name := body.Name
	if name == "" {
		name = strings.TrimSuffix(filepath.Base(rel), ".md")
	}
	var backup any
	if bak != "" {
		backup = bak
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "name": name, "path": rel, "backup": backup,
		"note": "保存即时生效（调度员每次事件处理时动态加载 data/skills）"})
}

// ---------- memory ----------

func (s *Server) adminGetMemory(w http.ResponseWriter, _ *http.Request) {
	read := func(path string) map[string]any {
		content := ""
		if b, err := os.ReadFile(path); err == nil {
			content = string(b)
		}
		return map[string]any{"path": path, "content": content}
	}
	// 字段对齐 app/admin.py：{memory:{path,content}, agents:{path,content}}。
	writeJSON(w, http.StatusOK, map[string]any{
		"memory": read(s.cfg.MemoryPath),
		"agents": read(s.cfg.AgentsMdPath),
	})
}

func (s *Server) adminSaveMemory(w http.ResponseWriter, r *http.Request) {
	var body struct {
		File    string `json:"file"`
		Which   string `json:"which"`
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		errJSON(w, 400, "请求体必须是 JSON")
		return
	}
	which := body.File
	if which == "" {
		which = body.Which
	}
	if which == "" {
		which = "memory"
	}
	var path string
	switch which {
	case "memory":
		path = s.cfg.MemoryPath
	case "agents_md", "agents":
		path = s.cfg.AgentsMdPath
		which = "agents"
	default:
		errJSON(w, 400, "file 只能是 memory 或 agents")
		return
	}
	if len([]rune(body.Content)) > editMaxBytes {
		errJSON(w, 400, "内容超过编辑上限 512KB")
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	bak := backupFile(path)
	if err := os.WriteFile(path, []byte(body.Content), 0o644); err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	var backup any
	if bak != "" {
		backup = bak
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "file": which, "path": path, "backup": backup,
		"note": "修改即时生效（memory/AGENTS.md 每次事件处理时由调度员重新读取）"})
}

var _ = agentprofiles.ProfileFile
