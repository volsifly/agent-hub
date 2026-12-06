// summary_refresh.go 工作区摘要一键刷新（管理页「更新摘要」按钮后端）。
//
// POST /admin/api/workspaces/{key}/refresh_summary —— 立即返回，后台异步执行：
//   - 用服务已有 ACP/CLI 派发通道（默认 omp，即 run_omp 同款内部实现；不指定
//     模型参数，由 ACP 启动配置取默认模型；不用 codex）spawn 一个只读 agent
//     任务，收集目录结构 / git log / 关键文件 / 现有台账，生成 60~200 字中文摘要；
//   - 摘要写回 workspaces 表 summary 字段（落库）；
//   - 同一工作区已有 running 任务时直接返回「进行中」，不并发起多个 agent；
//   - 5 分钟兜底超时：超时记 failed 并写明原因，不会永久卡在 running。
//
// GET /admin/api/workspaces/{key}/refresh_summary —— 查询刷新状态
// （running / done / failed + 错误原因 + 生成结果），供前端轮询。
//
// 状态存进程内存（重启即清空，重新点击即可）；摘要结果落 workspaces 表。
package server

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"xiaoman/internal/db"
)

const (
	// summaryRefreshAgent 摘要生成用的 agent（ACP 接入的 omp；不用 codex）。
	summaryRefreshAgent = "omp"
	// summaryRefreshTimeout 兜底超时：超过即记 failed，确保不永久 running。
	summaryRefreshTimeout = 5 * time.Minute
	// summaryPollInterval 轮询 run 终态的间隔。
	summaryPollInterval = 3 * time.Second
	// summaryMaxRunes 摘要写入上限（rune），防 agent 失控输出撑爆字段。
	summaryMaxRunes = 800
	// summarySessionID 摘要任务专用会话：与调度员共享会话（default）隔离，
	// 完成汇报落这个会话，不污染主对话历史。
	summarySessionID = "workspace_summary"
)

// summaryState 一次摘要刷新任务的状态（前端轮询用）。
type summaryState struct {
	Workspace  string `json:"workspace"`
	Status     string `json:"status"` // running | done | failed
	Error      string `json:"error,omitempty"`
	RunID      int64  `json:"run_id,omitempty"`
	Agent      string `json:"agent,omitempty"`
	Summary    string `json:"summary,omitempty"` // done 时的最新摘要
	StartedAt  string `json:"started_at,omitempty"`
	FinishedAt string `json:"finished_at,omitempty"`
}

var (
	summaryRefreshMu     sync.Mutex
	summaryRefreshStates = map[string]*summaryState{} // key: workspace name（唯一）
)

// mutateSummaryState 更新指定工作区的刷新状态（需持锁）。
func mutateSummaryState(name string, fn func(st *summaryState)) {
	summaryRefreshMu.Lock()
	defer summaryRefreshMu.Unlock()
	if st, ok := summaryRefreshStates[name]; ok {
		fn(st)
	}
}

// summaryStateSnapshot 读取指定工作区的刷新状态快照（需持锁拷贝，避免竞态）。
func summaryStateSnapshot(name string) (summaryState, bool) {
	summaryRefreshMu.Lock()
	defer summaryRefreshMu.Unlock()
	st, ok := summaryRefreshStates[name]
	if !ok {
		return summaryState{}, false
	}
	return *st, true
}

// adminRefreshWorkspaceSummary POST …/refresh_summary：提交后台摘要生成。
func (s *Server) adminRefreshWorkspaceSummary(w http.ResponseWriter, r *http.Request) {
	row := s.resolveWorkspaceKey(w, r.PathValue("key"))
	if row == nil {
		return
	}
	if st, err := os.Stat(row.Path); err != nil {
		errJSON(w, 400, "工作区路径不可用（"+row.Path+"）："+err.Error())
		return
	} else if !st.IsDir() {
		errJSON(w, 400, "工作区路径不是目录（"+row.Path+"）")
		return
	}
	// 同一工作区已有 running 任务 → 直接返回「进行中」，不并发起多个 agent
	summaryRefreshMu.Lock()
	if cur, ok := summaryRefreshStates[row.Name]; ok && cur.Status == "running" {
		summaryRefreshMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "status": "running", "submitted": false,
			"workspace": row.Name, "run_id": cur.RunID, "agent": cur.Agent,
			"message": "该工作区已有摘要生成任务进行中，请等待完成后再试",
		})
		return
	}
	summaryRefreshStates[row.Name] = &summaryState{
		Workspace: row.Name, Status: "running",
		Agent: summaryRefreshAgent, StartedAt: db.Now(),
	}
	summaryRefreshMu.Unlock()

	go s.runSummaryRefresh(*row)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok": true, "status": "submitted", "submitted": true,
		"workspace": row.Name, "agent": summaryRefreshAgent,
		"message": "已提交后台摘要生成（agent=" + summaryRefreshAgent +
			"），可轮询 GET …/refresh_summary 查询状态",
	})
}

// adminWorkspaceSummaryStatus GET …/refresh_summary：查询刷新状态。
func (s *Server) adminWorkspaceSummaryStatus(w http.ResponseWriter, r *http.Request) {
	row := s.resolveWorkspaceKey(w, r.PathValue("key"))
	if row == nil {
		return
	}
	st, ok := summaryStateSnapshot(row.Name)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"ok": false, "workspace": row.Name, "status": "idle",
			"detail": "该工作区暂无摘要刷新任务"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "workspace": st.Workspace, "status": st.Status,
		"error": st.Error, "run_id": st.RunID, "agent": st.Agent,
		"summary": st.Summary, "started_at": st.StartedAt, "finished_at": st.FinishedAt,
	})
}

// runSummaryRefresh 后台执行体：派发只读 agent → 轮询 run 终态 → 抽取摘要 → 落库。
// 不阻塞 HTTP 请求；任何分支都会把状态置为 done/failed，不会永久 running。
func (s *Server) runSummaryRefresh(ws db.Workspace) {
	name := ws.Name
	defer func() {
		if r := recover(); r != nil {
			mutateSummaryState(name, func(st *summaryState) {
				st.Status, st.Error, st.FinishedAt = "failed",
					fmt.Sprintf("摘要任务异常退出：%v", r), db.Now()
			})
		}
	}()
	task := buildSummaryTask(ws.Path, ws.Summary, ws.TaskDesc)
	// run_omp 同款派发通道：ScheduleCLIAgent 的同步提交原语 RunCLIAgent。
	// model 传空串 = 不指定模型参数（ACP 启动配置自带默认模型）；
	// forceNewSession=true 每次用全新 CLI 会话；allowFallback=false 保证单次生命周期可追踪。
	summary, err := s.engine.RunCLIAgent(summaryRefreshAgent, task, summarySessionID, nil,
		ws.Path, "workspace-summary:"+name, "", "", "queue", true, false, "")
	if err != nil {
		mutateSummaryState(name, func(st *summaryState) {
			st.Status, st.Error, st.FinishedAt = "failed", "派发失败："+err.Error(), db.Now()
		})
		return
	}
	mutateSummaryState(name, func(st *summaryState) {
		st.RunID, st.Agent = summary.RunID, summaryRefreshAgent
	})
	deadline := time.Now().Add(summaryRefreshTimeout)
	for {
		time.Sleep(summaryPollInterval)
		row, err := s.database.GetRun(summary.RunID)
		if err == nil && row != nil && isTerminalRunStatus(row.Status) {
			s.completeSummaryRefresh(name, ws.ID, *row)
			return
		}
		if time.Now().After(deadline) {
			// 兜底超时：尽力停掉底层 CLI，避免僵尸任务继续跑
			cliSession := summary.CLISessionID
			if row != nil && row.CLISessionID != nil && *row.CLISessionID != "" {
				cliSession = *row.CLISessionID
			}
			if cliSession != "" {
				s.engine.StopCLISession(cliSession, "摘要生成超时，已兜底停止", false)
			}
			mutateSummaryState(name, func(st *summaryState) {
				st.Status, st.Error, st.FinishedAt = "failed",
					fmt.Sprintf("生成超时（超过 %d 分钟），已按失败处理", int(summaryRefreshTimeout.Minutes())),
					db.Now()
			})
			return
		}
	}
}

// completeSummaryRefresh run 终态落账：成功 → 抽取摘要写回 workspaces.summary。
func (s *Server) completeSummaryRefresh(name string, wsID int64, row db.Run) {
	if row.Status != "done" {
		reason := ""
		if row.Error != nil {
			reason = strings.TrimSpace(*row.Error)
		}
		if reason == "" {
			reason = fmt.Sprintf("agent 执行未成功（status=%s exit_code=%v）", row.Status, row.ExitCode)
		}
		mutateSummaryState(name, func(st *summaryState) {
			st.Status, st.Error, st.FinishedAt = "failed", reason, db.Now()
		})
		return
	}
	summary := extractSummaryText(row.Output)
	if summary == "" {
		mutateSummaryState(name, func(st *summaryState) {
			st.Status, st.Error, st.FinishedAt = "failed",
				"agent 执行成功，但未能从输出中解析出摘要文本", db.Now()
		})
		return
	}
	if r := []rune(summary); len(r) > summaryMaxRunes {
		summary = string(r[:summaryMaxRunes])
	}
	// 落库：按 id 更新，只覆盖 summary 字段（其余字段 COALESCE 保留原值）
	if _, err := s.database.UpsertWorkspace(db.WorkspaceWrite{
		ID: wsID, Summary: &summary,
	}); err != nil {
		mutateSummaryState(name, func(st *summaryState) {
			st.Status, st.Error, st.FinishedAt = "failed", "摘要落库失败："+err.Error(), db.Now()
		})
		return
	}
	mutateSummaryState(name, func(st *summaryState) {
		st.Status, st.Summary, st.FinishedAt = "done", summary, db.Now()
	})
}

// isTerminalRunStatus run 是否已到终态（不会再变）。
func isTerminalRunStatus(status string) bool {
	switch status {
	case "running", "queued", "stopping":
		return false
	default:
		return true
	}
}

// extractSummaryText 从 run 输出（ACP 日志尾部）抽取 agent 最终回复正文。
// ACP 适配器把助手回复原样打到日志，前后穿插 [acp] 标记行（工具调用、
// session 通知、完成统计等）；最终回复是剔掉标记行后的最后一段非空正文。
func extractSummaryText(output string) string {
	text := output
	if idx := strings.LastIndex(text, "[acp] prompt 完成"); idx >= 0 {
		text = text[:idx] // 截掉完成统计 / 模型汇报尾巴
	}
	var keep []string
	for _, line := range strings.Split(text, "\n") {
		if isACPMarkerLine(strings.TrimLeft(line, "\r")) {
			continue
		}
		keep = append(keep, line)
	}
	joined := strings.TrimSpace(strings.Join(keep, "\n"))
	if joined == "" {
		return ""
	}
	// 取最后一个非空连续段落（即最终回复）；若过短（可能是多段消息被空行
	// 切断），退回剔标记后的全文尾部 400 字。
	lines := strings.Split(joined, "\n")
	end := len(lines)
	for end > 0 && strings.TrimSpace(lines[end-1]) == "" {
		end--
	}
	start := end
	for start > 0 && strings.TrimSpace(lines[start-1]) != "" {
		start--
	}
	block := strings.TrimSpace(strings.Join(lines[start:end], "\n"))
	if len([]rune(block)) < 30 && len(joined) > len(block) {
		r := []rune(joined)
		if len(r) > 400 {
			r = r[len(r)-400:]
		}
		block = strings.TrimSpace(string(r))
	}
	return block
}

// isACPMarkerLine 是否为 ACP 适配器打进日志的标记行（非 agent 正文）。
func isACPMarkerLine(t string) bool {
	return strings.HasPrefix(t, "[acp]") || strings.HasPrefix(t, "session_id=")
}

// buildSummaryTask 组装给摘要 agent 的只读任务 prompt。
func buildSummaryTask(path, oldSummary, taskDesc string) string {
	var b strings.Builder
	b.WriteString("你是只读分析 agent：只允许读取/查看，禁止创建、修改、删除任何文件，禁止任何写操作。\n")
	b.WriteString("任务：为下面这个工作区生成一份中文工作摘要，用于工作区台账的 summary 字段。\n")
	b.WriteString("工作区绝对路径：" + path + "\n\n")
	b.WriteString("请收集：\n")
	b.WriteString("1. 顶层目录结构（最多两层；跳过 .git、node_modules、bin、dist、build、__pycache__、.venv、vendor 等依赖/构建目录）；\n")
	b.WriteString("2. 若是 git 仓库：执行 git log -10 --oneline 看最近提交；\n")
	b.WriteString("3. 关键文件要点：README、package.json、go.mod、pyproject.toml、requirements.txt 等（有哪些读哪些）；\n")
	b.WriteString("4. 结合下方现有台账信息。\n\n")
	if s := strings.TrimSpace(oldSummary); s != "" {
		b.WriteString("【现有台账 summary】\n" + s + "\n\n")
	}
	if s := strings.TrimSpace(taskDesc); s != "" {
		b.WriteString("【现有任务说明 task_desc】\n" + truncateRunes(s, 2000) + "\n\n")
	}
	b.WriteString("输出要求：只输出一段 60~200 字的中文摘要正文，说清楚这个工作区是干什么的、关键文件/脚本、当前状态。不要标题、不要列表、不要复述你的操作过程。")
	return b.String()
}
