// tools.go 调度员工具集（对应 orchestrator 的各 _make_*_tool）。
// 全部闭包绑定本轮 HandleRequest（每次事件处理新建 Agent 实例时构建）。
package dispatcher

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"xiaoman/internal/breaker"
	"xiaoman/internal/cliproc"
	"xiaoman/internal/db"
	"xiaoman/internal/iolayers"
	"xiaoman/internal/memsearch"
	"xiaoman/internal/notebook"
	"xiaoman/internal/scheduler"
	"xiaoman/internal/settings"
)

var workdirLineRe = regexp.MustCompile(`(?m)^\s*工作目录[：:]\s*([^\r\n]+)`)

// profileFile 摸底报告路径（与 agentprofiles 包共用 data/agent_profiles.md）。
func (d *Dispatcher) profileFile() string {
	return filepath.Join(d.cfg.DataDir, "agent_profiles.md")
}

// ---------- read_chat_history ----------

type readHistoryArgs struct {
	Keyword string `json:"keyword" jsonschema:"可选关键词，只返回内容包含该关键词的消息（先过滤再取 limit）"`
	Limit   int    `json:"limit" jsonschema:"读取最近多少条，默认 12，最大 50"`
}

func (d *Dispatcher) readChatHistory(_ context.Context, args readHistoryArgs) (string, error) {
	limit := args.Limit
	if limit <= 0 {
		limit = d.cfg.ContextMessageLimit
	}
	if limit > 50 {
		limit = 50
	}
	if limit < 1 {
		limit = 1
	}
	fetch := limit
	if args.Keyword != "" {
		fetch = limit * 6
	}
	msgs, err := d.database.GetRecentMessages(d.cfg.SharedSessionID, fetch)
	if err != nil {
		return "", err
	}
	var lines []string
	for i := len(msgs) - 1; i >= 0 && len(lines) < limit; i-- {
		m := msgs[i]
		if args.Keyword != "" && !strings.Contains(strings.ToLower(m.Content), strings.ToLower(args.Keyword)) {
			continue
		}
		lines = append(lines, formatHistoryRow(m))
	}
	if len(lines) == 0 {
		return "（没有匹配的聊天记录）", nil
	}
	return fmt.Sprintf("最近 %d 条聊天记录（所有渠道共享，旧→新）：\n%s", len(lines), strings.Join(lines, "\n")), nil
}

// ---------- read_task_logs ----------

type readTaskLogsArgs struct {
	Limit  int    `json:"limit" jsonschema:"最近多少条任务/执行记录，默认 5，最大 20"`
	TaskID string `json:"task_id" jsonschema:"可选，按任务 id 精确查询"`
}

func (d *Dispatcher) readTaskLogs(_ context.Context, args readTaskLogsArgs) (string, error) {
	limit := args.Limit
	if limit <= 0 {
		limit = 5
	}
	if limit > 20 {
		limit = 20
	}
	if args.TaskID != "" {
		row, err := d.database.GetTask(args.TaskID)
		if err != nil {
			return "", err
		}
		if row.ID == "" {
			return fmt.Sprintf("（任务 %s 不存在）", args.TaskID), nil
		}
		var runs []map[string]any
		if row.MessageID != nil {
			runs = d.runsBrief(*row.MessageID, 400)
		}
		result := ""
		if row.Result != nil {
			result = truncateRunes(*row.Result, 500)
		}
		var b strings.Builder
		fmt.Fprintf(&b, "任务 %s 状态=%s 结果：%s", shortID(row.ID), row.Status, result)
		for _, r := range runs {
			fmt.Fprintf(&b, "\n  执行#%v %v %v exit=%v session=%v 输出尾部：%v",
				r["id"], r["agent_name"], r["status"], r["exit_code"],
				orNil(r["cli_session_id"]), r["output"])
		}
		return b.String(), nil
	}
	rows, err := d.database.ListTasks(d.cfg.SharedSessionID, limit, 0, "")
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "（还没有任务记录）", nil
	}
	var b strings.Builder
	for _, row := range rows {
		fmt.Fprintf(&b, "[%s] 任务 %s %s att=%d：%s\n", row.CreatedAt, shortID(row.ID),
			row.Status, row.Attempts, truncateRunes(row.Content, 120))
		resultOrErr := "（无）"
		if row.Result != nil {
			resultOrErr = *row.Result
		} else if row.Error != nil {
			resultOrErr = *row.Error
		}
		fmt.Fprintf(&b, "    回执/结果：%s\n", truncateRunes(resultOrErr, 300))
		if row.MessageID != nil {
			for _, r := range d.runsBrief(*row.MessageID, 300) {
				fmt.Fprintf(&b, "    执行#%v %v %v exit=%v session=%v 输出尾部：%v\n",
					r["id"], r["agent_name"], r["status"], r["exit_code"],
					orNil(r["cli_session_id"]), r["output"])
			}
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

func orNil(v any) any {
	if s, ok := v.(string); ok && s == "" {
		return nil
	}
	return v
}

func (d *Dispatcher) runsBrief(messageID int64, tailLen int) []map[string]any {
	runs, err := d.database.GetRunsForMessage(messageID)
	if err != nil {
		return nil
	}
	out := []map[string]any{}
	for _, r := range runs {
		output := r.Output
		rr := []rune(output)
		if len(rr) > tailLen {
			output = string(rr[len(rr)-tailLen:])
		}
		var cliSession any
		if r.CLISessionID != nil && *r.CLISessionID != "" {
			cliSession = *r.CLISessionID
		}
		out = append(out, map[string]any{
			"id": r.ID, "agent_name": r.AgentName, "status": r.Status,
			"exit_code": r.ExitCode, "output": output, "cli_session_id": cliSession,
		})
	}
	return out
}

// ---------- read_agent_profiles & update_agent_info ----------

type updateAgentInfoArgs struct {
	Agent string `json:"agent" jsonschema:"要更新的 agent 名称，如 codex / claude / codebuddy / opcnode / omp / pi / antigravity"`
	Info  string `json:"info" jsonschema:"该 agent 的完整描述信息（特点、擅长能力、模型/额度情况、用户调用偏好等，整体覆写，≤4000 字符）"`
}

func (d *Dispatcher) updateAgentInfo(_ context.Context, args updateAgentInfoArgs) (string, error) {
	name := strings.TrimSpace(args.Agent)
	specs := d.cfg.AgentSpecs()
	if _, ok := specs[name]; !ok {
		valid := make([]string, 0, len(specs))
		for k := range specs {
			valid = append(valid, k)
		}
		return fmt.Sprintf("未知 agent「%s」。可用 agent：%s", name, strings.Join(valid, ", ")), nil
	}
	errs := settings.Save(map[string]any{
		"agent_info": map[string]any{name: args.Info},
	})
	if len(errs) > 0 {
		for _, msg := range errs {
			return "更新 agent 信息失败：" + msg, nil
		}
	}
	saved := d.cfg.AgentInfo(name)
	if saved == "" {
		return fmt.Sprintf("已清空 agent「%s」的自定义信息，立即生效并同步到管理后台。", name), nil
	}
	return fmt.Sprintf("已更新 agent「%s」的信息（共 %d 字符），立即生效并同步到管理后台。", name, len([]rune(saved))), nil
}

type replyReferenceArgs struct {
	MessageID int64 `json:"message_id" jsonschema:"用户消息的 ID；传 0 清除引用"`
}

func (d *Dispatcher) makeSetReplyReference(req HandleRequest) func(context.Context, replyReferenceArgs) (string, error) {
	return func(_ context.Context, args replyReferenceArgs) (string, error) {
		if args.MessageID == 0 {
			req.replyTo.Store(0)
			return "已清除本轮引用。", nil
		}
		message, err := d.database.GetMessage(args.MessageID)
		if err != nil {
			return "无法读取引用目标。", nil
		}
		if message == nil || message.SessionID != req.SessionID || message.Role != "user" {
			return "引用目标必须是当前会话中的用户消息。", nil
		}
		req.replyTo.Store(message.ID)
		return "已设置引用，请继续输出回复正文。", nil
	}
}

type noArgs struct{}

func (d *Dispatcher) readAgentProfiles(_ context.Context, _ noArgs) (string, error) {
	b, err := os.ReadFile(d.profileFile())
	if err != nil {
		return "（摸底报告尚未生成，稍后再试；报告按定时任务自动更新）", nil
	}
	return string(b), nil
}

// ---------- read_memory / write_memory ----------

func (d *Dispatcher) readMemory(_ context.Context, _ noArgs) (string, error) {
	d.EnsureCoreFiles()
	b, err := os.ReadFile(d.cfg.MemoryPath)
	if err != nil {
		return "", nil
	}
	return string(b), nil
}

type writeMemoryArgs struct {
	Content string `json:"content" jsonschema:"完整的新内容（整体覆写，而非增量；日常小改请优先用 patch_memory）"`
	Force   bool   `json:"force,omitempty" jsonschema:"仅在确实需要大幅精简或重置 memory.md 时传 true，默认 false 开启防误冲保护"`
}

// snapshotMemory 在改写 memory.md 前自动留一份时间戳快照到 data/backup/，并保留最近 30 份。
func (d *Dispatcher) snapshotMemory(oldBytes []byte) {
	if strings.TrimSpace(string(oldBytes)) == "" {
		return
	}
	backupDir := filepath.Join(filepath.Dir(d.cfg.MemoryPath), "backup")
	if err := os.MkdirAll(backupDir, 0o755); err != nil {
		return
	}
	name := fmt.Sprintf("memory-%s.md", time.Now().Format("20060102-150405"))
	_ = os.WriteFile(filepath.Join(backupDir, name), oldBytes, 0o644)

	// 滚动清理：只保留最近 30 份 memory-*.md 快照
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		return
	}
	var snaps []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), "memory-") && strings.HasSuffix(e.Name(), ".md") {
			snaps = append(snaps, e.Name())
		}
	}
	if len(snaps) > 30 {
		slices.Sort(snaps)
		for _, old := range snaps[:len(snaps)-30] {
			_ = os.Remove(filepath.Join(backupDir, old))
		}
	}
}

func (d *Dispatcher) writeMemory(_ context.Context, args writeMemoryArgs) (string, error) {
	d.EnsureCoreFiles()
	oldBytes, _ := os.ReadFile(d.cfg.MemoryPath)
	trimmedNew := strings.TrimSpace(args.Content)
	if trimmedNew == "" {
		return "拒绝写入：content 不能为空。如需小幅修改请用 patch_memory。", nil
	}
	// 防误冲护栏：防止把几千字的 memory.md 误覆写成 placeholder 或极短片段
	if !args.Force && len(oldBytes) > 500 {
		low := strings.ToLower(trimmedNew)
		if len(trimmedNew) < 200 && (strings.Contains(low, "placeholder") || strings.Contains(low, "todo")) {
			return "拒绝写入：检测到疑似占位内容（placeholder/todo），已拦截防止误冲 memory.md。请先 read_memory 获取完整内容后再修改，或改用 patch_memory。", nil
		}
		if len(args.Content)*100 < len(oldBytes)*35 {
			return fmt.Sprintf("拒绝写入：新内容（%d 字节）不足原 memory.md（%d 字节）的 35%%，触发防误冲保护。如确需大幅精简请传 force=true；日常增量更新请改用 patch_memory。", len(args.Content), len(oldBytes)), nil
		}
	}
	d.snapshotMemory(oldBytes)
	if err := os.WriteFile(d.cfg.MemoryPath, []byte(args.Content), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("记忆已保存（%d 字符，旧版已自动快照至 data/backup/）", len([]rune(args.Content))), nil
}

type patchMemoryArgs struct {
	OldText    string `json:"old_text,omitempty" jsonschema:"要替换的原精确文本（留空则走末尾追加模式）"`
	NewText    string `json:"new_text,omitempty" jsonschema:"替换后的新文本（配合 old_text 使用；留空表示删除 old_text）"`
	AppendText string `json:"append_text,omitempty" jsonschema:"追加到 memory.md 末尾的内容（当 old_text 为空时生效）"`
}

func (d *Dispatcher) patchMemory(_ context.Context, args patchMemoryArgs) (string, error) {
	d.EnsureCoreFiles()
	oldBytes, err := os.ReadFile(d.cfg.MemoryPath)
	if err != nil {
		return "", err
	}
	content := string(oldBytes)
	var updated string

	if args.OldText != "" {
		count := strings.Count(content, args.OldText)
		if count == 0 {
			return "未找到匹配的 old_text，请先调用 read_memory 核对原文后再试。", nil
		}
		if count > 1 {
			return fmt.Sprintf("old_text 在 memory.md 中出现了 %d 次，请提供更长、唯一的上下文片段。", count), nil
		}
		updated = strings.Replace(content, args.OldText, args.NewText, 1)
	} else if strings.TrimSpace(args.AppendText) != "" {
		sep := "\n"
		if strings.HasSuffix(content, "\n") || content == "" {
			sep = ""
		}
		updated = content + sep + strings.TrimSpace(args.AppendText) + "\n"
	} else {
		return "请提供 old_text（用于局部替换/删除）或 append_text（用于末尾追加）。", nil
	}

	d.snapshotMemory(oldBytes)
	if err := os.WriteFile(d.cfg.MemoryPath, []byte(updated), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("记忆已增量更新（当前 %d 字符，旧版已自动快照）", len([]rune(updated))), nil
}

// ---------- search_memory（L1 FTS5 + L2 向量 RRF 混合检索）----------

func (d *Dispatcher) getMemSearch() (*memsearch.Engine, error) {
	d.memSearchMu.Lock()
	defer d.memSearchMu.Unlock()
	if d.memSearch != nil {
		return d.memSearch, nil
	}
	if d.database == nil || d.database.SQL() == nil {
		return nil, fmt.Errorf("database 未初始化")
	}
	eng, err := memsearch.New(d.database.SQL(), d.cfg.DataDir, memsearch.EmbedConfig{})
	if err != nil {
		return nil, err
	}
	d.memSearch = eng
	return eng, nil
}

type searchMemoryArgs struct {
	Query string `json:"query" jsonschema:"检索关键词或自然语言问题（支持中英文混合）"`
	Scope string `json:"scope,omitempty" jsonschema:"检索范围：all（默认，全量）| memory | notebook | archive | skill"`
	Limit int    `json:"limit,omitempty" jsonschema:"最多返回条数，默认 5，最大 20"`
}

func (d *Dispatcher) searchMemory(ctx context.Context, args searchMemoryArgs) (string, error) {
	if strings.TrimSpace(args.Query) == "" {
		return "query 不能为空。", nil
	}
	eng, err := d.getMemSearch()
	if err != nil {
		return "", err
	}
	hits, err := eng.Search(ctx, args.Query, args.Scope, args.Limit)
	if err != nil {
		return "", err
	}
	if len(hits) == 0 {
		return fmt.Sprintf("未在记忆库（scope=%s）中检索到与「%s」相关的内容。", args.Scope, args.Query), nil
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("共召回 %d 条相关记忆（按相关度排序，需看全文可按路径读取）：\n", len(hits)))
	for i, h := range hits {
		sb.WriteString(fmt.Sprintf("%d. [%s][%s] %s（%s | %s | score=%.4f）\n   摘要：%s\n",
			i+1, h.Scope, h.Source, h.Title, h.Path, h.ModTime, h.Score, h.Snippet))
	}
	return sb.String(), nil
}

// ---------- 工作区台账 ----------

const (
	// taskDescPreviewRunes list_workspaces / find_workspace 输出里任务说明摘要长度。
	taskDescPreviewRunes = 300
	// maxTaskReadBytes read_workspace_task 全文读取上限（20KB），超出截断并标注，
	// 防止超长说明拖垮调度员上下文。
	maxTaskReadBytes = 20 * 1024
	// taskDigestRunes 系统提示「工作区台账」里每条任务说明摘要长度。
	taskDigestRunes = 70
)

// workspaceView list_workspaces / find_workspace 的输出行：台账字段 +
// 任务说明（task_desc）摘要；全文用 read_workspace_task 读取。
type workspaceView struct {
	ID              int64  `json:"id"`
	Name            string `json:"name"`
	Path            string `json:"path"`
	Summary         string `json:"summary"`
	Agents          string `json:"agents"`
	LastTask        string `json:"last_task"`
	UpdatedAt       string `json:"updated_at"`
	HasTaskDesc     bool   `json:"has_task_desc"`     // task_desc 是否非空
	TaskDescPreview string `json:"task_desc_preview"` // 任务说明摘要（压缩空白，超长截断标注）
}

// workspaceViewOf 组装单行视图；task_desc 每次实时取自台账（无缓存）。
func workspaceViewOf(w db.Workspace) workspaceView {
	v := workspaceView{
		ID: w.ID, Name: w.Name, Path: w.Path, Summary: w.Summary,
		Agents: w.Agents, LastTask: w.LastTask, UpdatedAt: w.UpdatedAt,
	}
	if text := strings.TrimSpace(w.TaskDesc); text != "" {
		v.HasTaskDesc = true
		v.TaskDescPreview = previewRunes(text, taskDescPreviewRunes)
	}
	return v
}

// previewRunes 压缩空白后取前 maxRunes 字；超长时追加截断标注。
func previewRunes(text string, maxRunes int) string {
	text = strings.Join(strings.Fields(text), " ")
	r := []rune(text)
	if maxRunes <= 0 || len(r) <= maxRunes {
		return text
	}
	return string(r[:maxRunes]) + fmt.Sprintf("…（已截断，全文 %d 字）", len(r))
}

func (d *Dispatcher) listWorkspaces(_ context.Context, _ noArgs) (string, error) {
	rows, err := d.database.ListWorkspaces()
	if err != nil {
		return "", err
	}
	views := make([]workspaceView, 0, len(rows))
	for _, w := range rows {
		views = append(views, workspaceViewOf(w))
	}
	return toJSON(views)
}

type upsertWorkspaceArgs struct {
	Name     string `json:"name" jsonschema:"工作区名称（唯一）"`
	Path     string `json:"path" jsonschema:"绝对路径，且必须是磁盘上真实存在的目录"`
	Summary  string `json:"summary" jsonschema:"用途（可选，留空保留原值）"`
	Agents   string `json:"agents" jsonschema:"常用 agent / 占用者（可选，留空保留原值）"`
	LastTask string `json:"last_task" jsonschema:"最近任务（可选，留空保留原值）"`
	TaskDesc string `json:"task_desc" jsonschema:"任务说明全文（可选，留空保留原值；需清空用 update_workspace_task 传空串）"`
}

// upsertWorkspace 创建或更新工作区（按 name 定位；可选字段留空保留原值，
// 立即落库无缓存）。path 必须为绝对路径且是磁盘上真实存在的目录——比管理页
// 更严格（管理页 path 不存在时仅告警仍可保存）。
func (d *Dispatcher) upsertWorkspace(_ context.Context, args upsertWorkspaceArgs) (string, error) {
	path := strings.TrimSpace(args.Path)
	// 路径必须真实存在且是目录：不静默成功，给出明确提示
	if st, err := os.Stat(path); err != nil || !st.IsDir() {
		return fmt.Sprintf("工作区更新失败：path 必须是真实存在的目录，当前不可用：%s（未写入台账）", path), nil
	}
	w, err := d.database.UpsertWorkspace(db.WorkspaceWrite{
		Name:     args.Name,
		Path:     &path,
		Summary:  strPtr(args.Summary),
		Agents:   strPtr(args.Agents),
		LastTask: strPtr(args.LastTask),
		TaskDesc: strPtr(args.TaskDesc),
	})
	if err != nil {
		return "工作区更新失败：" + err.Error(), nil
	}
	return toJSON(workspaceViewOf(*w))
}

type touchWorkspaceArgs struct {
	Name     string `json:"name" jsonschema:"工作区名称"`
	LastTask string `json:"last_task" jsonschema:"最近任务（必填）"`
	Summary  string `json:"summary" jsonschema:"用途（可选，非空时同步更新）"`
}

func (d *Dispatcher) touchWorkspace(_ context.Context, args touchWorkspaceArgs) (string, error) {
	w, err := d.database.TouchWorkspace(args.Name, args.LastTask, args.Summary)
	if err != nil {
		return "工作区更新失败：" + err.Error(), nil
	}
	return toJSON(w)
}

type findWorkspaceArgs struct {
	Query string `json:"query" jsonschema:"关键词（匹配名称、路径或用途）"`
}

func (d *Dispatcher) findWorkspace(_ context.Context, args findWorkspaceArgs) (string, error) {
	rows, err := d.database.FindWorkspaces(args.Query)
	if err != nil {
		return "", err
	}
	views := make([]workspaceView, 0, len(rows))
	for _, w := range rows {
		views = append(views, workspaceViewOf(w))
	}
	return toJSON(views)
}

// ---------- 工作区任务说明（台账 task_desc 字段，实时查库） ----------

type workspaceNameArgs struct {
	Name string `json:"name" jsonschema:"工作区名称（workspaces 台账中的名称）"`
}

// readWorkspaceTask 读取指定工作区台账里的任务说明（task_desc）全文。
// 每次直接查库，管理页或其他工具更新后立即生效；单次最多 20KB，超出截断并标注；
// task_desc 为空时返回「无任务说明」。
func (d *Dispatcher) readWorkspaceTask(_ context.Context, args workspaceNameArgs) (string, error) {
	name := strings.TrimSpace(args.Name)
	w, err := d.database.GetWorkspaceByName(name)
	if err != nil {
		return "", err
	}
	if w == nil {
		return fmt.Sprintf("工作区不存在：%s", name), nil
	}
	if strings.TrimSpace(w.TaskDesc) == "" {
		return fmt.Sprintf("无任务说明（工作区「%s」的 task_desc 为空）", w.Name), nil
	}
	text, truncated := truncateTaskText(w.TaskDesc, maxTaskReadBytes)
	if truncated {
		text += fmt.Sprintf("\n\n…（任务说明超过 %dKB 上限，已截断；完整内容请直接查看台账 task_desc）",
			maxTaskReadBytes/1024)
	}
	return text, nil
}

// truncateTaskText 按字节截断并去掉尾部可能残留的不完整 UTF-8 序列。
func truncateTaskText(text string, limit int) (string, bool) {
	if len(text) <= limit {
		return text, false
	}
	b := []byte(text)[:limit]
	for i := 0; i < 3 && len(b) > 0 && !utf8.Valid(b); i++ {
		b = b[:len(b)-1]
	}
	return string(b), true
}

type updateWorkspaceTaskArgs struct {
	Name    string `json:"name" jsonschema:"工作区名称"`
	Content string `json:"content" jsonschema:"任务说明全文（整体覆写台账 task_desc）；传空串表示清空"`
}

// updateWorkspaceTask 按 name 整体覆写指定工作区的任务说明（task_desc 入库；
// 立即落库无缓存，管理页刷新与下一次 list_workspaces 立即可见；传空串清空）。
func (d *Dispatcher) updateWorkspaceTask(_ context.Context, args updateWorkspaceTaskArgs) (string, error) {
	name := strings.TrimSpace(args.Name)
	w, err := d.database.GetWorkspaceByName(name)
	if err != nil {
		return "", err
	}
	if w == nil {
		return fmt.Sprintf("工作区不存在：%s", name), nil
	}
	updated, err := d.database.UpsertWorkspace(db.WorkspaceWrite{
		Name:     w.Name,
		TaskDesc: &args.Content,
	})
	if err != nil {
		return "任务说明更新失败：" + err.Error(), nil
	}
	action := "已更新"
	if strings.TrimSpace(args.Content) == "" {
		action = "已清空"
	}
	return fmt.Sprintf("%s工作区「%s」的任务说明（task_desc，%d 字节）。管理页刷新或 list_workspaces 立即可见。",
		action, updated.Name, len(args.Content)), nil
}

// ---------- AGENTS.md / skill（自我进化记忆级/Skill 级） ----------

func (d *Dispatcher) readAgentsMd(_ context.Context, _ noArgs) (string, error) {
	return d.LoadAgentsMd(), nil
}

type writeAgentsMdArgs struct {
	Content string `json:"content" jsonschema:"完整新内容（整体覆写）"`
}

func (d *Dispatcher) writeAgentsMd(_ context.Context, args writeAgentsMdArgs) (string, error) {
	return d.SaveAgentsMd(args.Content), nil
}

type writeSkillArgs struct {
	Name     string `json:"name" jsonschema:"skill 名（2~40 位小写字母/数字/连字符）"`
	Markdown string `json:"markdown" jsonschema:"skill 内容（markdown，含 frontmatter description）"`
}

func (d *Dispatcher) writeSkill(_ context.Context, args writeSkillArgs) (string, error) {
	return d.SaveSkill(args.Name, args.Markdown), nil
}

type deleteSkillArgs struct {
	Name string `json:"name" jsonschema:"要删除的 skill 名（2~40 位小写字母/数字/连字符）"`
	Kind string `json:"kind,omitempty" jsonschema:"删除范围：file（仅删 <name>/SKILL.md 及迁移前残留的平铺 <name>.md，保留目录）、dir（仅删目录 <name>/）、all（默认，两者均删）"`
}

func (d *Dispatcher) deleteSkill(_ context.Context, args deleteSkillArgs) (string, error) {
	return d.DeleteSkill(args.Name, args.Kind), nil
}

type runSkillScriptArgs struct {
	Skill          string   `json:"skill" jsonschema:"skill 名称（对应 data/skills/<skill>/ 目录）"`
	Script         string   `json:"script" jsonschema:"skill 目录内的脚本相对路径，如 scripts/run.sh 或 helper.py"`
	Args           []string `json:"args,omitempty" jsonschema:"传给脚本的命令行参数列表（可选）"`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty" jsonschema:"执行超时秒数（默认 30，最大 120）"`
	UnsetEnv       []string `json:"unset_env,omitempty" jsonschema:"执行前要从子进程环境中剔除的环境变量名列表（可选，如 [\"HONGLING_TOKEN\", \"HONGLING_API_KEY\"]）"`
}

func (d *Dispatcher) runSkillScript(ctx context.Context, args runSkillScriptArgs) (string, error) {
	return d.RunSkillScript(ctx, args.Skill, args.Script, args.Args, args.TimeoutSeconds, args.UnsetEnv), nil
}

// ---------- self_evolve / restart_self（程序级自进化） ----------

const selfEvolveBrief = `## 项目简报（你要修改的就是这个项目：Agent-Hub 调度器 Go 版）

xiaoman-go 是事件驱动的 CLI agent 调度器（Go + cloudwego/eino ReAct + net/http + modernc sqlite）。
用户在网页对话框发消息 → 异步任务队列 → 调度员判断后把任务后台提交给
本机 CLI coding agent 执行 → 完成钩子事件触发汇报。

关键文件（都在 xiaoman-go/ 下）：
- cmd/xiaoman/main.go：入口（含 hook-runner / restart-check 子命令）
- internal/config：配置加载（.env）、CLI agent 命令模板
- internal/db：SQLite（messages / tasks / agent_runs / agent_sessions / scheduled_jobs 等）
- internal/events：事件总线（user_message / task_completed / email / system）
- internal/taskqueue：异步任务队列（worker、重试、重启恢复、终态回调）
- internal/pipeline：用户消息事件处理（路由：@前缀直连 / LLM 调度）+ 事件消费者
- internal/dispatcher：调度员（系统提示、工具定义）
- internal/cliagent：CLI 子进程派发器（detached 提交、排队、对账）
- internal/scheduler：定时任务（cron/interval）
- internal/server：HTTP 路由 + SSE

安全规则：
- 只改与进化目标直接相关的代码，保持既有对外接口（API 路由、表结构）兼容
- 改完必须运行 go build ./... 与 go vet ./... 验证编译
- 【关键】验证编译通过后，必须执行 cd xiaoman-go && go build -o bin/xiaoman ./cmd/xiaoman
  真正重建可被 pm2 拉起的二进制：go build ./... 只做编译检查，不会更新 bin/xiaoman，
  仅靠它 service 重启后仍跑旧二进制，代码改动（含新增调度员工具）不会生效。
  重建时先备份旧 bin/xiaoman，构建到临时文件后原子替换，不要自行 pm2 restart。
- 不要删除或绕过权限护栏；不要动 .env 与用户数据目录 data/
`

type selfEvolveArgs struct {
	Goal  string `json:"goal" jsonschema:"要实现的进化目标，一句话到一段话，如\"给任务队列加并发上限参数\""`
	Agent string `json:"agent" jsonschema:"执行修改的 CLI agent，默认 codex；可选范围动态取自当前实际激活的 run_* 工具（拒绝在工具返回值中列出的已下线/停用 agent）。用户显式点名谁就用谁。"`
}

// selfEvolveAgents 从当前实际激活的 run_* 工具动态派生可选 agent。
// 唯一来源是 config.ActiveRunAgents；已下线的 opcnode 不再作为程序自进化可选 agent
// （用户显式点名 opcnode 做普通任务仍走 run_opcnode，不受此处限制）。
func (d *Dispatcher) selfEvolveAgents() []string {
	active := d.cfg.ActiveRunAgents()
	out := make([]string, 0, len(active))
	for _, name := range active {
		if name == "opcnode" { // 已下线：不再允许承接 self_evolve
			continue
		}
		out = append(out, name)
	}
	return out
}

func (d *Dispatcher) makeSelfEvolve(req HandleRequest) func(context.Context, selfEvolveArgs) (string, error) {
	return func(_ context.Context, args selfEvolveArgs) (string, error) {
		allowed := d.selfEvolveAgents()
		agent := strings.TrimSpace(args.Agent)
		if agent == "" {
			agent = "codex" // 保持原默认路径；用户显式点名则原样使用
			if !slices.Contains(allowed, agent) && len(allowed) > 0 {
				agent = allowed[0] // codex 停用时回退到第一个可用 agent
			}
		}
		if !slices.Contains(allowed, agent) {
			return fmt.Sprintf("不支持的 agent：%s（当前可用：%s；已下线/停用 agent 请改派其他工具）",
				agent, strings.Join(allowed, " / ")), nil
		}
		// 额度预检（quota_guard）：codex 额度耗尽时拒绝委派
		if allowed, reason := d.engine.CheckQuotaDispatch(agent); !allowed {
			return fmt.Sprintf("⛔ 委派被系统拒绝：%s 可改用其他 agent 执行本次进化，并在回执中说明原因。", reason), nil
		}
		task := fmt.Sprintf("%s\n\n## 本次进化目标\n%s\n\n## 完成标准\n"+
			"1. 修改完成后必须运行 go build ./... 与 go vet ./... 验证编译；\n"+
			"2. 【生效必需】再执行 go build -o bin/xiaoman ./cmd/xiaoman 重建二进制：go build ./... 只检查编译、不会更新 bin/xiaoman，漏掉这步则重启后仍跑旧二进制、改动不生效；重建后可用 `xiaoman tools-list` 核对工具清单；\n"+
			"3. 在输出末尾列出修改的文件与改动要点；\n"+
			"4. 不要重启服务（由调度员决定何时重启生效）。", selfEvolveBrief, args.Goal)
		if _, err := d.engine.ScheduleCLIAgent(agent, task, req.SessionID, req.MessageID,
			req.TaskID, d.cfg.BaseDir, "", "", "queue", ""); err != nil {
			return "派发失败：" + err.Error(), nil
		}
		if req.dispatched != nil {
			req.dispatched.Store(true)
		}
		return "已提交给 " + agent + " 执行程序进化（工作目录=项目根目录），等待完成事件。", nil
	}
}

// makeRestartSelf 重启调度员服务（托管方拉起）使程序级进化改动生效，自带 10 秒后自检。
func (d *Dispatcher) makeRestartSelf(req HandleRequest) func(context.Context, noArgs) (string, error) {
	return func(_ context.Context, _ noArgs) (string, error) {
		pid := os.Getpid()
		args := []string{"restart-check",
			"--session", req.SessionID,
			"--start-epoch", fmt.Sprintf("%d", time.Now().Unix()),
			"--delay", "10", "--attempts", "3"}
		logPath := filepath.Join(d.cfg.BaseDir, "logs", "restart_check.log")
		_ = os.MkdirAll(filepath.Dir(logPath), 0o755)
		logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return "重启自检日志打开失败：" + err.Error(), nil
		}
		defer logFile.Close()
		if _, err := cliproc.StartDetached(d.selfExe, args, d.cfg.BaseDir); err != nil {
			return "自检进程拉起失败：" + err.Error(), nil
		}
		// 延迟 kill 自身进程；托管方（pm2 / systemd Restart=always）负责拉起
		if _, err := cliproc.StartDetached("/bin/bash",
			[]string{"-c", fmt.Sprintf("sleep 2; kill %d 2>/dev/null", pid)},
			d.cfg.BaseDir); err != nil {
			return "延迟退出调度失败：" + err.Error(), nil
		}
		return ("已安排重启（约 2 秒后），进程托管方会自动拉起。" +
			"10 秒后自检：成功将自动回复用户重启耗时；失败自动重试，最多 3 次。" +
			"自检状态见 data/restart_state.json / logs/restart_check.log。"), nil
	}
}

// ---------- attach_file / send_file ----------

type attachFileArgs struct {
	Path     string `json:"path" jsonschema:"本机文件的绝对路径（或在附件目录中的文件名）"`
	Filename string `json:"filename" jsonschema:"可选，展示用文件名（缺省用原名）"`
}

func (d *Dispatcher) makeAttachFile(req HandleRequest) func(context.Context, attachFileArgs) (string, error) {
	return func(_ context.Context, args attachFileArgs) (string, error) {
		p, err := iolayers.ResolveOutgoingPath(args.Path)
		if err != nil {
			return "附件挂载失败：" + err.Error(), nil
		}
		st, err := os.Stat(p)
		if err != nil {
			return "附件挂载失败：" + err.Error(), nil
		}
		if st.Size() <= 0 {
			return fmt.Sprintf("附件挂载失败：文件为空（0 字节）%s", p), nil
		}
		if st.Size() > 20*1024*1024 {
			return fmt.Sprintf("附件挂载失败：%s 有 %d 字节，超过单文件上限 20MB"+
				"（钉钉/微信媒体发送限制）；请在回复里附上路径 %s 让用户自取",
				fileBase(p), st.Size(), p), nil
		}
		att, err := iolayers.RegisterOutgoingFile(d.database, p, "", req.TaskID)
		if err != nil {
			return "附件挂载失败：" + err.Error(), nil
		}
		// 无 task_id 的事件（邮件/系统/外部事件）：先暂存，回复落库后 pipeline 回填
		if req.TaskID == "" {
			iolayers.StagePendingOutbound(req.SessionID, []*iolayers.Attachment{att})
		}
		return fmt.Sprintf("附件已挂到本次回复：%s（%d 字节，web 链接 /files/%s）。"+
			"回复里提一句已附文件即可，各渠道会随回复发出。", att.OrigName, att.Size, att.Token), nil
	}
}

type sendFileArgs struct {
	Path     string `json:"path" jsonschema:"本机文件的绝对路径"`
	Filename string `json:"filename" jsonschema:"可选，发送时展示的文件名"`
}

func (d *Dispatcher) makeSendFile(req HandleRequest) func(context.Context, sendFileArgs) (string, error) {
	return func(_ context.Context, args sendFileArgs) (string, error) {
		p, err := iolayers.ResolveOutgoingPath(args.Path)
		if err != nil {
			return "文件发送失败：" + err.Error(), nil
		}
		result, err := SendFileFn(req.SessionID, p, strings.TrimSpace(args.Filename))
		if err != nil {
			return "文件发送失败：" + err.Error(), nil
		}
		return fmt.Sprintf("钉钉已受理文件发送请求：%v（%v 字节），请以客户端实际收到为准。",
			result["filename"], result["size"]), nil
	}
}

// ---------- 定时任务工具 ----------

type scheduleCreateArgs struct {
	Name       string `json:"name" jsonschema:"任务名（唯一，中文/英文均可）"`
	Kind       string `json:"kind" jsonschema:"仅支持 agent 周期任务"`
	Trigger    string `json:"trigger" jsonschema:"cron 5 段表达式（如 \"0 9 * * 1-5\"）或 interval:秒数（如 interval:300，接受 5m/1h）；最短 10 秒"`
	Payload    string `json:"payload" jsonschema:"周期执行时交给调度员的任务说明"`
	SessionKey string `json:"session_key" jsonschema:"可选，仅 agent 类型：CLI session 复用 key"`
}

func (d *Dispatcher) makeScheduleCreate() func(context.Context, scheduleCreateArgs) (string, error) {
	return func(_ context.Context, args scheduleCreateArgs) (string, error) {
		if kind := strings.TrimSpace(args.Kind); kind != "" && kind != "agent" {
			return "一次性操作请直接派发 CLI agent；固定命令排程由管理端配置。", nil
		}
		row, err := d.sched.CreateJob(args.Name, "agent", args.Trigger, args.Payload, args.SessionKey, 0)
		if err != nil {
			return "创建失败：" + err.Error(), nil
		}
		enabled := ""
		if row.Enabled {
			enabled = "注意：调度器按周期自动执行。"
		}
		return fmt.Sprintf("定时任务已创建：#%d 「%s」（%s，下次触发 %s）。%s",
			row.ID, row.Name, row.Kind, strOr(row.NextRunAt, "—"), enabled), nil
	}
}

func (d *Dispatcher) makeScheduleList() func(context.Context, noArgs) (string, error) {
	return func(_ context.Context, _ noArgs) (string, error) {
		rows, err := d.database.ListJobs(false)
		if err != nil {
			return "", err
		}
		if len(rows) == 0 {
			return "（还没有定时任务。用 schedule_create 创建；触发写法见其说明。）", nil
		}
		var b strings.Builder
		fmt.Fprintf(&b, "共 %d 个定时任务（时区 Asia/Shanghai，调度后端 %s）：\n",
			len(rows), scheduler.BackendName())
		for i := range rows {
			b.WriteString(formatJobRow(&rows[i]) + "\n")
		}
		return strings.TrimRight(b.String(), "\n"), nil
	}
}

func formatJobRow(row *db.ScheduledJob) string {
	trig := ""
	if row.TriggerType == "cron" {
		trig = "cron " + row.Cron
	} else if row.IntervalSeconds != nil {
		trig = fmt.Sprintf("每 %d 秒", *row.IntervalSeconds)
	}
	state := "禁用"
	if row.Enabled {
		state = "启用"
	}
	payload := strings.ReplaceAll(row.Payload, "\n", " ")
	pr := []rune(payload)
	if len(pr) > 80 {
		payload = string(pr[:80])
	}
	extra := ""
	if row.SessionKey != "" {
		extra += " session_key=" + row.SessionKey
	}
	if row.Kind == "command" {
		extra += fmt.Sprintf(" timeout=%ds", row.TimeoutSeconds)
	}
	last := "—"
	if row.LastRunAt != nil {
		last = *row.LastRunAt
	}
	next := "—"
	if row.NextRunAt != nil {
		next = *row.NextRunAt
	}
	return fmt.Sprintf("#%d [%s] %s｜%s｜%s｜上次: %s %s｜下次: %s%s\n    payload: %s",
		row.ID, row.Kind, row.Name, trig, state, last, row.LastStatus, next, extra, payload)
}

type scheduleUpdateArgs struct {
	ID         int    `json:"id" jsonschema:"任务 id（schedule_list 里的 #编号）"`
	Name       string `json:"name" jsonschema:"新任务名（可选，空=不改）"`
	Kind       string `json:"kind" jsonschema:"仅支持 agent（可选，空=不改）"`
	Trigger    string `json:"trigger" jsonschema:"新触发规则，写法同 schedule_create（可选，空=不改）"`
	Payload    string `json:"payload" jsonschema:"新任务内容（可选，空=不改）"`
	SessionKey string `json:"session_key" jsonschema:"agent 类型的 CLI session 复用 key（可选）"`
	Enabled    *bool  `json:"enabled" jsonschema:"启用/禁用。true 启用、false 禁用"`
}

func (d *Dispatcher) makeScheduleUpdate() func(context.Context, scheduleUpdateArgs) (string, error) {
	return func(_ context.Context, args scheduleUpdateArgs) (string, error) {
		if kind := strings.TrimSpace(args.Kind); kind != "" && kind != "agent" {
			return "固定命令排程由管理端配置。", nil
		}
		updates := map[string]any{
			"name": args.Name, "trigger": args.Trigger,
			"payload": args.Payload, "session_key": args.SessionKey,
		}
		if args.Enabled != nil {
			updates["enabled"] = *args.Enabled
		}
		var row *db.ScheduledJob
		var err error
		if args.Enabled != nil && !*args.Enabled && args.Name == "" && args.Kind == "" &&
			args.Trigger == "" && args.Payload == "" && args.SessionKey == "" {
			row, err = d.sched.UpdateJob(int64(args.ID), map[string]any{"enabled": false})
		} else {
			row, err = d.sched.UpdateAgentJob(int64(args.ID), updates)
		}
		if err != nil {
			return "更新失败：" + err.Error(), nil
		}
		state := "禁用"
		if row.Enabled {
			state = "启用"
		}
		return fmt.Sprintf("已更新定时任务 #%d 「%s」（%s，下次触发 %s）。",
			row.ID, row.Name, state, strOr(row.NextRunAt, "—")), nil
	}
}

type scheduleLogsArgs struct {
	ID    int `json:"id" jsonschema:"任务 id"`
	Limit int `json:"limit" jsonschema:"最近多少条，默认 5，最大 50"`
}

func (d *Dispatcher) makeScheduleLogs() func(context.Context, scheduleLogsArgs) (string, error) {
	return func(_ context.Context, args scheduleLogsArgs) (string, error) {
		limit := args.Limit
		if limit <= 0 {
			limit = 5
		}
		rows, err := d.sched.ListJobRuns(int64(args.ID), limit)
		if err != nil {
			return "", err
		}
		if len(rows) == 0 {
			return fmt.Sprintf("（定时任务 %d 还没有执行记录）", args.ID), nil
		}
		var b strings.Builder
		for _, r := range rows {
			head := fmt.Sprintf("[%s] #%d %s %s exit=%v %vms", r.StartedAt, r.ID, r.Trigger,
				r.Status, r.ExitCode, r.DurationMs)
			if r.Error != nil {
				head += " 错误：" + *r.Error
			}
			body := strings.TrimRight(r.Stdout, " \n")
			if br := []rune(body); len(br) > 600 {
				body = string(br[len(br)-600:])
			}
			if body != "" {
				head += "\n    输出：" + body
			}
			b.WriteString(head + "\n")
		}
		return strings.TrimRight(b.String(), "\n"), nil
	}
}

// ---------- CLI 派发工具 ----------

type dispatchArgs struct {
	Task          string `json:"task" jsonschema:"自包含的任务说明（背景、目标、验收标准、项目路径）。不粘贴聊天原文，CLI 只能看到这份说明。"`
	SessionKey    string `json:"session_key" jsonschema:"可选。显式指定复用会话的命名 key，同一件事的追加调整传相同值。"`
	SessionID     string `json:"session_id,omitempty" jsonschema:"可选。要续接的 CLI 会话/线程 id（codex thread id 等，来自完成事件或 hook 事件的 session 字段）。必须传完整 id（codex 为 36 位 uuid，如 01a1e82b-0c8a-7832-a088-6a702639e099）；只传前缀时系统会尝试唯一解析，解析不到会按新会话执行并在输出中显著告警。传了它就直接接该对话，即使是外部会话；与 session_key 同传时以 session_id 优先。"`
	SessionPolicy string `json:"session_policy" jsonschema:"可选，默认 \"queue\"（排队串行）；传 \"restart\" 表示用户要变更/重做该 session 正在做的事。"`
}

type openCodeDispatchArgs struct {
	dispatchArgs
	Model string `json:"model,omitempty" jsonschema:"OpenCode 的可选模型全名（provider/model）。留空时采用 AGENT_HUB_OPENCODE_MODEL 或 OpenCode 默认模型。"`
}

func (d *Dispatcher) makeOpenCodeDispatchTool(req HandleRequest) func(context.Context, openCodeDispatchArgs) (string, error) {
	return func(_ context.Context, args openCodeDispatchArgs) (string, error) {
		return d.dispatchCLI(req, "opcnode", args.dispatchArgs, args.Model)
	}
}

// ompDispatchArgs 与 run_opcnode 参数形态一致：task / session_key / session_policy / 可选 model。
type ompDispatchArgs struct {
	dispatchArgs
	Model string `json:"model,omitempty" jsonschema:"omp 的可选模型全名（provider/model，如 deepseek/deepseek-flash）。留空时采用 AGENT_HUB_OMP_MODEL，默认 deepseek/deepseek-flash（不占 GLM Coding Plan 套餐）。"`
}

func (d *Dispatcher) makeOmpDispatchTool(req HandleRequest) func(context.Context, ompDispatchArgs) (string, error) {
	return func(_ context.Context, args ompDispatchArgs) (string, error) {
		return d.dispatchCLI(req, "omp", args.dispatchArgs, args.Model)
	}
}

// piDispatchArgs 与 run_omp 参数形态一致：task / session_key / session_policy / 可选 model。
type piDispatchArgs struct {
	dispatchArgs
	Model string `json:"model,omitempty" jsonschema:"pi 的可选模型全名（provider/id，如 zai-coding-cn/glm-5.3-flash）。留空时采用 AGENT_HUB_PI_MODEL，默认 GLM Coding Plan 的 glm-5.3-flash。"`
}

func (d *Dispatcher) makePiDispatchTool(req HandleRequest) func(context.Context, piDispatchArgs) (string, error) {
	return func(_ context.Context, args piDispatchArgs) (string, error) {
		return d.dispatchCLI(req, "pi", args.dispatchArgs, args.Model)
	}
}

// antigravityDispatchArgs 与 run_omp 参数形态一致：task / session_key / session_policy / 可选 model。
type antigravityDispatchArgs struct {
	dispatchArgs
	Model string `json:"model,omitempty" jsonschema:"antigravity 的可选模型（agy 侧模型 id，如 gemini-4-neon-low）。留空时沿用 agy 本机 settings.json 的默认模型（当前 Gemini 4 Neon (Low)），不占 GLM 套餐。"`
}

func (d *Dispatcher) makeAntigravityDispatchTool(req HandleRequest) func(context.Context, antigravityDispatchArgs) (string, error) {
	return func(_ context.Context, args antigravityDispatchArgs) (string, error) {
		return d.dispatchCLI(req, "antigravity", args.dispatchArgs, args.Model)
	}
}

// makeDispatchTool 生成某 agent 的派发闭包（绑定本轮上下文）。
func (d *Dispatcher) makeDispatchTool(req HandleRequest, agentName string) func(context.Context, dispatchArgs) (string, error) {
	return func(_ context.Context, args dispatchArgs) (string, error) {
		return d.dispatchCLI(req, agentName, args, "")
	}
}

func (d *Dispatcher) dispatchCLI(req HandleRequest, agentName string, args dispatchArgs, model string) (string, error) {
	// 熔断/退避/停止期间拒绝派发：不给调度 LLM 自动改派的机会
	if blocked := breaker.BlockedReason(req.TaskID); blocked != "" {
		return ("⛔ 派发被系统拒绝：" + blocked + "。请立即停止尝试改派任何 agent 执行此任务，" +
			"如实告知用户：已熔断（CLI 层启动失败），请用户检查环境后再发新任务；" +
			"不要无人值守地重试。"), nil
	}
	// 额度预检（quota_guard）：codex 7 天窗口耗尽/接近耗尽 → 拒绝派发
	if allowed, reason := d.engine.CheckQuotaDispatch(agentName); !allowed {
		return ("⛔ 派发被系统拒绝：" + reason +
			" 不要反复重试派给同一 agent，也不要无人值守地轮转其他 agent。"), nil
	}
	task := args.Task
	if m := workdirLineRe.FindStringSubmatch(task); m != nil {
		declared := strings.Trim(strings.TrimSpace(m[1]), "`'\"")
		if strings.HasPrefix(declared, "/") {
			task = "工作区确认：" + declared + "\n" + task
		}
	}
	policy := strings.ToLower(strings.TrimSpace(args.SessionPolicy))
	if policy == "" {
		policy = "queue"
	}
	if _, err := d.engine.ScheduleCLIAgent(agentName, task, req.SessionID, req.MessageID,
		req.TaskID, "", strings.TrimSpace(args.SessionKey), strings.TrimSpace(args.SessionID),
		policy, model); err != nil {
		return "派发失败：" + err.Error(), nil
	}
	if req.dispatched != nil {
		req.dispatched.Store(true)
	}
	return fmt.Sprintf("已提交给 %s，可能排队，执行结果由完成事件返回。", agentName), nil
}

// ---------- 小满记事本（纯 markdown 文件档案，data/notebook/<topic_key>.md） ----------

type notebookWriteArgs struct {
	Phase    string `json:"phase,omitempty" jsonschema:"进行中的细分状态 mine 等用户、waiting 等回执、blocked 阻塞、review 待验收、in_progress 正在做"`
	Next     string `json:"next,omitempty" jsonschema:"下一步具体动作或等待原因，未完成时填写"`
	TopicKey string `json:"topic_key" jsonschema:"主题稳定标识（slug），同一件事从头到尾必须用同一个 key（如 codexapp-password-fix），禁止同一事项换 key 重复建档"`
	Title    string `json:"title" jsonschema:"主题标题（新事项建档时提供；已有主题更新时留空保留原值）"`
	Summary  string `json:"summary" jsonschema:"默认传四块正文全文，不含 frontmatter 和 H1；append 仅传旧骨架本次条目"`
	Status   string `json:"status" jsonschema:"必填，请根据本次内容语义判断该事项当前状态：in_progress（开始任务或推进中）、done（任务处理完毕）、error（任务中断、失败或有异常需处理）"`
	Mode     string `json:"mode,omitempty" jsonschema:"默认 rewrite 全量重写，append 仅供旧骨架迁移"`
	TaskRef  string `json:"task_ref,omitempty" jsonschema:"可选任务台账 ID 或 session_key，仅写入隐藏索引"`
}

func (d *Dispatcher) notebookWrite(_ context.Context, args notebookWriteArgs) (string, error) {
	key := strings.TrimSpace(args.TopicKey)
	if key == "" {
		return "写入失败：topic_key 不能为空（同一事项必须始终用同一个 key）。", nil
	}
	summary := strings.TrimSpace(args.Summary)
	if summary == "" {
		return "写入失败：summary 不能为空（默认需提供四块全文）。", nil
	}
	store := notebook.NewStore(d.cfg.NotebookDir)
	tp, err := store.Write(key, args.Title, summary, args.Status, args.Mode, args.TaskRef)
	if err != nil {
		return "记事本写入失败：" + err.Error(), nil
	}
	return fmt.Sprintf("已记入记事本：主题「%s」（topic_key=%s，状态=%s，更新 %s）。请读回校验。文件：%s。同一事项请继续使用同一 topic_key。",
		tp.Title, tp.Key, tp.Status, tp.UpdatedAt, tp.Path), nil
}

type notebookTaskIndexArgs struct {
	TopicKey string `json:"topic_key" jsonschema:"续作主题的稳定标识"`
}

func (d *Dispatcher) notebookTaskIndex(_ context.Context, args notebookTaskIndexArgs) (string, error) {
	refs, err := notebook.NewStore(d.cfg.NotebookDir).TaskRefs(args.TopicKey)
	if err != nil {
		return "任务索引读取失败：" + err.Error(), nil
	}
	data, err := json.Marshal(refs)
	return string(data), err
}

type notebookListArgs struct {
	Keyword  string `json:"keyword" jsonschema:"可选，关键词，模糊匹配主题标题、topic_key 与最新结论"`
	Limit    int    `json:"limit" jsonschema:"可选，最多返回多少个主题（按更新时间倒序），默认 10，最大 50"`
	Archived bool   `json:"archived" jsonschema:"可选，true 时列出归档区（已收起的老主题），默认 false 只列未归档主题"`
}

// notebookList 读 md 目录列出记事本主题：标题、更新时间、最新一句结论、文件路径。
// archived=true 时列 archive/ 归档区。
func (d *Dispatcher) notebookList(_ context.Context, args notebookListArgs) (string, error) {
	limit := args.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}
	store := notebook.NewStore(d.cfg.NotebookDir)
	var topics []notebook.Topic
	var err error
	if args.Archived {
		topics, err = store.ListArchived(args.Keyword, limit)
	} else {
		topics, err = store.List(args.Keyword, limit)
	}
	if err != nil {
		return "", err
	}
	if len(topics) == 0 {
		if args.Archived {
			return "（归档区还没有主题。做完的老主题可用 notebook_archive 收进归档区，需要时再恢复。）", nil
		}
		return "（记事本还没有匹配的主题。用户交代新事项时用 notebook_write 建档并写四块全文。）", nil
	}
	area := "记事本"
	if args.Archived {
		area = "记事本归档区"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %d 个主题（按更新时间倒序）：\n", area, len(topics))
	for _, t := range topics {
		fmt.Fprintf(&b, "\n- %s\n  topic_key=%s ｜ 更新 %s\n  文件：%s\n", t.Title, t.Key, t.UpdatedAt, t.Path)
		if t.Latest != "" {
			fmt.Fprintf(&b, "  最新结论：%s\n", t.Latest)
		}
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// ---------- 小工具 ----------

func toJSON(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func shortID(s string) string {
	r := []rune(s)
	if len(r) > 8 {
		return string(r[:8])
	}
	return s
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func strOr(s *string, def string) string {
	if s == nil {
		return def
	}
	return *s
}

// strPtr 非空字符串转指针（空串 → nil，表示「未提供/保留原值」）。
func strPtr(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

func fileBase(p string) string {
	if idx := strings.LastIndex(p, "/"); idx >= 0 {
		return p[idx+1:]
	}
	return p
}
