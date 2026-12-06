// Package dispatcher 调度员：eino ReAct Agent（替代 agentscope）。
//
// 对应 Python 版 orchestrator.py + dispatcher_memory.py：
//   - 系统提示 = memory.md + AGENTS.md + 自建 skills（每次处理时现读，支持自我进化）
//   - 跨轮记忆 = messages 表最近 N 条（[时间 | 渠道] 角色: 内容 格式），每轮带入上下文
//   - 工具     = CLI 派发 + 台账/记忆/工作区/定时任务 + 附件 + 自进化（详见 tools.go）
//   - 模型     = OpenAI 兼容端点（LLM_BASE_URL/LLM_API_KEY/LLM_MODEL，GLM/DeepSeek/方舟通吃）
//   - 生命周期：每次事件处理新建 ReAct Agent 实例（与 Python 版一致），模型客户端复用
package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/flow/agent/react"
	"github.com/cloudwego/eino/schema"

	"xiaoman/internal/cliagent"
	"xiaoman/internal/config"
	"xiaoman/internal/db"
	"xiaoman/internal/scheduler"
)

// ErrLLMNotConfigured 调度 LLM 未配置（Python 版行为：退化为 @前缀直连/兜底播报）。
var ErrLLMNotConfigured = errors.New("调度 LLM 未配置（LLM_API_KEY / LLM_MODEL）")

// SendFileFn send_file 工具的后端（dingtalk 通道注入；未注入时返回明确失败原因）。
var SendFileFn = func(sessionID, path, filename string) (map[string]any, error) {
	return nil, errors.New("钉钉通道未接入（当前环境钉钉未配置或未启用）")
}

// EmitFn 进度事件回调（run_started / run_finished / message_saved 等）。
type EmitFn func(event string, payload map[string]any)

// Dispatcher 调度员。
type Dispatcher struct {
	cfg      *config.Config
	database *db.DB
	engine   *cliagent.Engine
	sched    *scheduler.Scheduler
	selfExe  string
	model    *openai.ChatModel // nil = LLM 未配置
}

// New 构造调度员；LLM 未配置时返回的实例 Handle 会返回 ErrLLMNotConfigured。
func New(ctx context.Context, cfg *config.Config, database *db.DB,
	engine *cliagent.Engine, sched *scheduler.Scheduler) *Dispatcher {
	d := &Dispatcher{cfg: cfg, database: database, engine: engine, sched: sched}
	d.selfExe = selfExecutable()
	d.EnsureCoreFiles()
	if !cfg.LLMConfigured() {
		return d
	}
	cm, err := openai.NewChatModel(ctx, &openai.ChatModelConfig{
		BaseURL:     cfg.EffectiveLLMBaseURL(),
		APIKey:      cfg.LLMAPIKey,
		Model:       cfg.LLMModel,
		Temperature: cfg.LLMTemperature,
	})
	if err != nil {
		log.Printf("[dispatcher] 初始化模型失败（降级为不可用）: %v", err)
		return d
	}
	d.model = cm
	log.Printf("[dispatcher] 调度员就绪 model=%s", cfg.LLMModel)
	return d
}

// ---------- 核心文件（memory.md / AGENTS.md / 自建 skill 目录） ----------

const memoryHeader = `# Dispatcher Memory（调度员长期记忆）

> 由调度员通过 write_memory 维护。记录：用户偏好、项目路径、重要决定、经验教训。

`

const agentsMdHeader = `# AGENTS.md — 调度员核心记忆（默认注入系统提示）

> 本文件随每次事件处理注入调度员系统提示，调度员可通过 write_agents_md 修改自己（自我进化）。
> 只放长期有效内容：行为准则、用户核心偏好、关键项目事实。保持精炼。

## 行为准则
- 事件驱动：先判断事件类型与是否需要回复用户，再行动。
- 派发优先：需要动手的任务直接后台提交给 CLI agent，不亲自做、不连环追问。
- 发附件：用户要文件/附件时用 attach_file(path) 把文件挂到本次回复（全渠道：web 下载链接 + 钉钉/微信直接发文件；单文件 ≤20MB）；失败如实说明原因并附路径。
`

// EnsureCoreFiles 启动/每次处理前确保核心文件就绪。
func (d *Dispatcher) EnsureCoreFiles() {
	_ = os.MkdirAll(d.cfg.DataDir, 0o755)
	if _, err := os.Stat(d.cfg.MemoryPath); os.IsNotExist(err) {
		_ = os.WriteFile(d.cfg.MemoryPath, []byte(memoryHeader), 0o644)
	}
	if _, err := os.Stat(d.cfg.AgentsMdPath); os.IsNotExist(err) {
		_ = os.WriteFile(d.cfg.AgentsMdPath, []byte(agentsMdHeader), 0o644)
	}
	_ = os.MkdirAll(d.cfg.CustomSkillsDir, 0o755)
}

// LoadAgentsMd 读 AGENTS.md 全文。
func (d *Dispatcher) LoadAgentsMd() string {
	d.EnsureCoreFiles()
	b, err := os.ReadFile(d.cfg.AgentsMdPath)
	if err != nil {
		return "（AGENTS.md 读取失败）"
	}
	return strings.TrimSpace(string(b))
}

// SaveAgentsMd 覆写 AGENTS.md。
func (d *Dispatcher) SaveAgentsMd(content string) string {
	d.EnsureCoreFiles()
	if err := os.WriteFile(d.cfg.AgentsMdPath, []byte(content), 0o644); err != nil {
		return "AGENTS.md 保存失败：" + err.Error()
	}
	return fmt.Sprintf("AGENTS.md 已更新（%d 字符），下次事件处理即生效。", len([]rune(content)))
}

var skillNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,39}$`)

// SaveSkill 创建/更新自定义 skill。
func (d *Dispatcher) SaveSkill(name, markdown string) string {
	if !skillNameRe.MatchString(name) {
		return fmt.Sprintf("skill 名不合法：%s（需为 2~40 位小写字母/数字/连字符）", name)
	}
	if err := os.MkdirAll(d.cfg.CustomSkillsDir, 0o755); err != nil {
		return "skill 目录创建失败：" + err.Error()
	}
	path := filepath.Join(d.cfg.CustomSkillsDir, name+".md")
	if err := os.WriteFile(path, []byte(markdown), 0o644); err != nil {
		return "skill 保存失败：" + err.Error()
	}
	return fmt.Sprintf("skill「%s」已保存，下次事件处理即加载。", name)
}

// ---------- 系统提示 ----------

var cst = time.FixedZone("CST", 8*3600)

func tzName() string {
	if tz := os.Getenv("TZ"); strings.TrimSpace(tz) != "" && !strings.HasPrefix(tz, "/") {
		return tz
	}
	if path, err := filepath.EvalSymlinks("/etc/localtime"); err == nil {
		if idx := strings.Index(path, "/zoneinfo/"); idx >= 0 {
			return path[idx+len("/zoneinfo/"):]
		}
	}
	return "local"
}

// systemTimeReminder 同一时间点的 UTC、服务器本地和默认展示时区。
func systemTimeReminder() string {
	now := time.Now()
	utc := now.UTC().Format("2006-01-02T15:04:05+00:00")
	local := now.Format("2006-01-02T15:04:05") + " " + tzName()
	shown := now.In(cst).Format("2006-01-02T15:04:05+08:00")
	lines := []string{
		"<system-reminder>",
		"<current-time>" + utc + "</current-time>",
		"<timezone>UTC</timezone>",
		"<current-time-local>" + local + "</current-time-local>",
		"<current-time-default>" + shown + " Asia/Shanghai</current-time-default>",
		"</system-reminder>",
	}
	return strings.Join(lines, "\n")
}

// systemPrompt 组装系统提示（SYS_PROMPT + AGENTS.md + 工作区台账 + skills + 时间提醒）。
func (d *Dispatcher) systemPrompt() string {
	d.EnsureCoreFiles()
	prompt := strings.NewReplacer(
		"{agents_md}", d.LoadAgentsMd(),
		"{history_max}", fmt.Sprintf("%d", d.cfg.HistoryAutoContextMaxMessages),
		"{default_acp_agent}", d.cfg.DefaultACPToolName(),
	).Replace(sysPrompt)
	prompt += "\n\n" + systemTimeReminder()
	if section := d.database.PromptSection(1500, d.workspaceTaskDigest); section != "" {
		prompt += "\n\n" + section
	}
	// 自建 skills（data/skills/*.md 与 */SKILL.md，动态加载）
	var skillSections []string
	entries, _ := os.ReadDir(d.cfg.CustomSkillsDir)
	for _, entry := range entries {
		var path string
		name := entry.Name()
		if !entry.IsDir() && strings.HasSuffix(name, ".md") {
			path = filepath.Join(d.cfg.CustomSkillsDir, name)
		} else if entry.IsDir() {
			p := filepath.Join(d.cfg.CustomSkillsDir, name, "SKILL.md")
			if _, err := os.Stat(p); err == nil {
				path = p
			}
		}
		if path == "" {
			continue
		}
		if b, err := os.ReadFile(path); err == nil {
			skillSections = append(skillSections, fmt.Sprintf(
				"### skill: %s\n\n%s", strings.TrimSuffix(name, ".md"), string(b)))
		}
	}
	if len(skillSections) > 0 {
		prompt += "\n\n# 可用 Skills（自建，按需遵循）\n\n" + strings.Join(skillSections, "\n\n")
	}
	return prompt
}

// workspaceTaskDigest 系统提示「工作区台账」用：取台账 task_desc 压缩成短摘要
// （每次实时查库，无缓存；管理页或工具更新后下一轮系统提示立即反映）。
// task_desc 为空返回空串，由 PromptSection 统一标注「无」。
func (d *Dispatcher) workspaceTaskDigest(w db.Workspace) string {
	text := strings.TrimSpace(w.TaskDesc)
	if text == "" {
		return ""
	}
	return previewRunes(text, taskDigestRunes)
}

// formatHistoryRow 与 Python 版一致：`[时间 | 渠道] 角色: 内容`。
func formatHistoryRow(m db.Message) string {
	who := "调度助手"
	if m.Role == "user" {
		who = "用户"
	}
	channel := strings.TrimSpace(m.Channel)
	if channel == "" {
		channel = "unknown"
	}
	content := m.Content
	r := []rune(content)
	if len(r) > 500 {
		content = string(r[:500])
	}
	return fmt.Sprintf("[%s | %s] %s: %s", m.CreatedAt, channel, who, content)
}

// buildInput 组装模型输入：系统提示 + 跨轮记忆（历史）+ 本轮用户输入。
// excludeMessageID：本轮触发消息自身 id（已落库），排除避免重复注入。
// imageURLs：本轮随消息附上的图片（data:image/...;base64,...），非空时本轮用户消息
// 以多模态 content 数组发给主模型，由主模型直接识图。
func (d *Dispatcher) buildInput(sessionID, userText string, imageURLs []string,
	excludeMessageID *int64) []*schema.Message {
	msgs := []*schema.Message{schema.SystemMessage(d.systemPrompt())}
	if d.cfg.HistoryAutoContextEnabled && d.cfg.HistoryAutoContextMaxMessages > 0 {
		history, err := d.database.GetRecentMessages(sessionID, d.cfg.HistoryAutoContextMaxMessages+1)
		if err != nil {
			log.Printf("[dispatcher] 读取历史失败（忽略，不带历史）: %v", err)
		}
		for _, m := range history {
			if excludeMessageID != nil && m.ID == *excludeMessageID {
				continue
			}
			content := formatHistoryRow(m)
			if m.Role == "user" {
				msgs = append(msgs, schema.UserMessage(content))
			} else {
				msgs = append(msgs, schema.AssistantMessage(content, nil))
			}
		}
	}
	msgs = append(msgs, userMessage(userText, imageURLs))
	return msgs
}

// userMessage 构造本轮用户消息。带图片时用多模态 content 数组：
// [{type:"text",...},{type:"image_url",image_url:{url:"data:..."}},...]，
// 经 eino openai 适配层序列化为 OpenAI 兼容协议；否则退回纯文本消息。
func userMessage(text string, imageURLs []string) *schema.Message {
	var parts []schema.MessageInputPart
	for _, u := range imageURLs {
		u = strings.TrimSpace(u)
		if u == "" {
			continue
		}
		url := u
		parts = append(parts, schema.MessageInputPart{
			Type: schema.ChatMessagePartTypeImageURL,
			Image: &schema.MessageInputImage{
				MessagePartCommon: schema.MessagePartCommon{URL: &url},
			},
		})
	}
	if len(parts) == 0 {
		return schema.UserMessage(text)
	}
	// 文本放最前，图片随后，与 Python 版「同一条 user 消息的 content 数组」一致
	parts = append([]schema.MessageInputPart{
		{Type: schema.ChatMessagePartTypeText, Text: text},
	}, parts...)
	return &schema.Message{Role: schema.User, UserInputMultiContent: parts}
}

// HandleRequest 一次调度员调用。
type HandleRequest struct {
	SessionID string
	UserText  string // 已经格式化好的本轮输入（chat 原文 / 事件 describe）
	MessageID *int64 // 本轮触发消息 id（派发关联与附件回填用）
	TaskID    string // 所属任务 id（熔断/CLI session 关联用）
	Channel   string // 渠道（出站路由提示）
	// ImageURLs 本轮用户消息携带的图片（data:image/...;base64,...）。
	// 非空时本轮 user 消息以多模态 content 数组发给主模型，由主模型直接识图
	//（deepseek-flash 支持视觉，无需独立视觉模型）。
	ImageURLs []string
	Emit      EmitFn // 进度事件回调（可为 nil）
}

// Handle 跑一轮 ReAct，返回最终回复文本。
// 每次调用新建 Agent 实例（工具闭包绑定本轮上下文），与 Python 版生命周期一致。
func (d *Dispatcher) Handle(ctx context.Context, req HandleRequest) (string, error) {
	if d.model == nil {
		return "", ErrLLMNotConfigured
	}
	tools, _ := d.buildTools(req)
	maxSteps := d.cfg.DispatcherMaxSteps
	if maxSteps <= 0 {
		maxSteps = 30 // 配置缺失/非法时的兜底（与 config 默认一致）
	}
	agent, err := react.NewAgent(ctx, &react.AgentConfig{
		ToolCallingModel: d.model,
		ToolsConfig:      compose.ToolsNodeConfig{Tools: tools},
		MaxStep:          maxSteps,
	})
	if err != nil {
		return "", err
	}
	out, err := agent.Generate(ctx, d.buildInput(req.SessionID, req.UserText, req.ImageURLs, req.MessageID))
	if err != nil {
		return "", err
	}
	reply := out.Content
	if n := d.cfg.LLMResultLimitChars; n > 0 && len([]rune(reply)) > n {
		reply = string([]rune(reply)[:n])
	}
	return reply, nil
}

// selfExecutable 当前二进制绝对路径（restart-check 子命令用）。
func selfExecutable() string {
	exe, err := os.Executable()
	if err != nil {
		return os.Args[0]
	}
	if abs, err := filepath.Abs(exe); err == nil {
		return abs
	}
	return exe
}

// buildTools 构造本轮全部调度员工具（闭包绑定 req；每次事件处理重建）。
func (d *Dispatcher) buildTools(req HandleRequest) ([]tool.BaseTool, []string) {
	var tools []tool.BaseTool
	var names []string
	add1 := func(t tool.BaseTool, err error, name string) {
		if err == nil {
			tools = append(tools, t)
			names = append(names, name)
		} else {
			log.Printf("[dispatcher] 构造 %s 工具失败（跳过）: %v", name, err)
		}
	}
	t, err := utils.InferTool("read_chat_history",
		"读取与小满的最近聊天记录。当需要确认用户之前说过什么、或需要超出本轮上下文的历史时调用。",
		d.readChatHistory)
	add1(t, err, "read_chat_history")
	t, err = utils.InferTool("read_task_logs",
		"读取任务台账与 CLI 执行记录（状态/退出码/输出尾部）。任务完成钩子事件处理时用它核实。",
		d.readTaskLogs)
	add1(t, err, "read_task_logs")
	t, err = utils.InferTool("read_agent_profiles",
		"读取各 CLI agent 的能力摸底报告（版本/MCP/Skills/Session/额度线索，定时更新）。",
		d.readAgentProfiles)
	add1(t, err, "read_agent_profiles")
	t, err = utils.InferTool("read_memory", "读取长期记忆文件 memory.md 的全部内容。", d.readMemory)
	add1(t, err, "read_memory")
	t, err = utils.InferTool("write_memory",
		"整体覆写长期记忆文件 memory.md（传入完整的新内容，而非增量）。", d.writeMemory)
	add1(t, err, "write_memory")
	t, err = utils.InferTool("list_workspaces",
		"列出工作区的名称、路径、用途、常用 agent、最近任务、更新时间，"+
			"以及任务说明（task_desc）的前 300 字摘要；需要全文用 read_workspace_task。", d.listWorkspaces)
	add1(t, err, "list_workspaces")
	t, err = utils.InferTool("upsert_workspace",
		"创建或更新工作区（按 name 定位，立即落库）；path 必须为绝对路径且是磁盘上真实存在的目录"+
			"（否则拒绝并提示）；summary / agents / last_task / task_desc 可选，留空保留原值。", d.upsertWorkspace)
	add1(t, err, "upsert_workspace")
	t, err = utils.InferTool("touch_workspace",
		"任务结束后更新指定工作区的最近任务；summary 非空时同步更新用途。", d.touchWorkspace)
	add1(t, err, "touch_workspace")
	t, err = utils.InferTool("find_workspace",
		"按关键词模糊搜索工作区名称、路径或用途；输出字段同 list_workspaces。", d.findWorkspace)
	add1(t, err, "find_workspace")
	t, err = utils.InferTool("read_workspace_task",
		"读取指定工作区台账中的任务说明（task_desc）全文。每次直接查库，"+
			"管理页或工具更新后立即生效；单次最多 20KB，超出截断并标注；为空时返回「无任务说明」。", d.readWorkspaceTask)
	add1(t, err, "read_workspace_task")
	t, err = utils.InferTool("update_workspace_task",
		"按名称整体覆写指定工作区的任务说明（task_desc 入库；传空串表示清空）。"+
			"立即落库，管理页刷新或 list_workspaces 立即可见。", d.updateWorkspaceTask)
	add1(t, err, "update_workspace_task")
	t, err = utils.InferTool("read_agents_md",
		"读取当前默认注入的核心记忆 AGENTS.md 全文。", d.readAgentsMd)
	add1(t, err, "read_agents_md")
	t, err = utils.InferTool("write_agents_md",
		"整体覆写核心记忆 AGENTS.md（传入完整新内容）。修改即时生效，用于自我进化。",
		d.writeAgentsMd)
	add1(t, err, "write_agents_md")
	t, err = utils.InferTool("write_skill",
		"创建或更新一个自定义 skill（markdown 含 frontmatter 描述）。保存后下次事件处理即加载。",
		d.writeSkill)
	add1(t, err, "write_skill")
	t, err = utils.InferTool("self_evolve",
		"程序级自我进化：把进化目标交给指定的 CLI agent 修改调度员自己的项目代码。",
		d.makeSelfEvolve(req))
	add1(t, err, "self_evolve")
	t, err = utils.InferTool("restart_self",
		"重启调度员服务使程序级进化改动生效，并自带 10 秒后自检。",
		d.makeRestartSelf(req))
	add1(t, err, "restart_self")
	t, err = utils.InferTool("attach_file",
		"把本机文件作为附件挂到本次回复，随回复发到所有渠道（web 下载链接 / 钉钉微信直接发文件）。单文件上限 20MB。失败返回明确原因。",
		d.makeAttachFile(req))
	add1(t, err, "attach_file")
	t, err = utils.InferTool("send_file",
		"把本机文件作为附件发送到用户的钉钉（走钉钉媒体上传→file 消息）。只往钉钉直发，不挂回复；需要全渠道时用 attach_file。",
		d.makeSendFile(req))
	add1(t, err, "send_file")
	t, err = utils.InferTool("schedule_create", "创建一个定时任务（cron 或固定间隔触发）。",
		d.makeScheduleCreate())
	add1(t, err, "schedule_create")
	t, err = utils.InferTool("schedule_list",
		"列出全部定时任务：id/名称/类型/触发规则/启用状态/上次执行/下次执行。",
		d.makeScheduleList())
	add1(t, err, "schedule_list")
	t, err = utils.InferTool("schedule_update",
		"修改定时任务（只传要改的字段；空值=不改）。改触发规则即时生效。", d.makeScheduleUpdate())
	add1(t, err, "schedule_update")
	t, err = utils.InferTool("schedule_delete",
		"删除定时任务（连同其执行历史，不可恢复；想暂停用 schedule_update 禁用）。",
		d.makeScheduleDelete())
	add1(t, err, "schedule_delete")
	t, err = utils.InferTool("schedule_run_now",
		"立即手动触发一次定时任务（不影响周期排程；也会记入执行历史）。", d.makeScheduleRunNow())
	add1(t, err, "schedule_run_now")
	t, err = utils.InferTool("schedule_logs",
		"查看定时任务的执行历史（stdout/stderr/退出码/耗时，新→旧）。", d.makeScheduleLogs())
	add1(t, err, "schedule_logs")

	t, err = utils.InferTool("notebook_write",
		"小满记事本写入：以 topic_key 为单位，把一个事项的结果总结追加到 data/notebook/<topic_key>.md。"+
			"应在以下时机自动调用，不要等用户要求——①用户提出新事项/新需求时：立即建档（新 topic_key + title，写清用户交代的目标）；"+
			"②每次派发任务后：补一条总结（派给了谁、要做什么）；③拿到阶段性进展时：写当前状态与结论；"+
			"④任务完成或失败时：写最终结果与关键产出；⑤被打断/叫停/恢复时：写清当前停在哪、下一步。"+
			"只写结果总结，不要写过程流水账；同一件事从头到尾必须用同一个 topic_key，可在网页「记事本」页签回溯。"+
			"对已归档主题追加会正常写入且不改变其归档状态（只有显式恢复才回到默认列表）。",
		d.notebookWrite)
	add1(t, err, "notebook_write")
	t, err = utils.InferTool("notebook_list",
		"小满记事本查询：按更新时间倒序列出记事本主题（标题、更新时间、最新一句结论、md 文件路径）。"+
			"当用户问「我一共交代过哪些事」「某件事进展到哪了」「之前那个任务结果如何」时调用；"+
			"可按关键词过滤；archived=true 时列出归档区（做完收起的老主题，用 POST /api/notebook/topic/restore 可恢复）。"+
			"需要某主题完整内容时，提示用户在网页「记事本」页签查看。",
		d.notebookList)
	add1(t, err, "notebook_list")

	// 邮件工具：能力由外部 mailtool CLI 提供（mail_tools.go 只做命令行封装）。
	// mailtool 不可用或账户未配置时返回友好提示，不影响其他工具与事件处理。
	t, err = utils.InferTool("mail_fetch",
		"拉取最近 N 封邮件（默认 10）：返回时间、发件人、主题、UID、是否有附件与正文摘要。"+
			"读某封完整正文用 mail_read(uid)。", d.mailFetch)
	add1(t, err, "mail_fetch")
	t, err = utils.InferTool("mail_list",
		"列出最近 N 封邮件（mail_fetch 的别名）：返回时间、发件人、主题、UID、附件与摘要。",
		d.mailList)
	add1(t, err, "mail_list")
	t, err = utils.InferTool("mail_read",
		"按 UID 读取单封邮件：正文纯文本优先（HTML 自动转纯文本），附件只列文件名与大小，不下载附件正文。",
		d.mailRead)
	add1(t, err, "mail_read")
	t, err = utils.InferTool("mail_send",
		"SMTP 发送邮件：to / cc / subject / 正文（纯文本，html=true 时为 HTML）/ 本地附件路径数组（可选）。"+
			"发前请与用户确认收件人与内容。", d.mailSend)
	add1(t, err, "mail_send")
	t, err = utils.InferTool("mail_search",
		"搜索邮件：在最近 50 封的发件人/主题里按关键词过滤（含 @ 视为发件人地址）。返回摘要与 UID。",
		d.mailSearch)
	add1(t, err, "mail_search")

	// CLI 派发工具（每个启用的 agent 一个；命名会话提示追加到说明里）
	toolDoc := map[string]string{
		"codex":     "后台提交编码任务给本机 Codex CLI agent 执行（立即返回，完成后由完成事件汇报）。适合代码生成、修改、重构与运行验证。",
		"claude":    "后台提交编码任务给本机 Claude Code CLI agent 执行（立即返回，完成后由完成事件汇报）。适合多步骤编码任务与全流程实现。",
		"codebuddy": "后台提交编码任务给本机 CodeBuddy CLI agent 执行（立即返回，完成后由完成事件汇报）。适合代码生成与工程任务。",
		"opcnode":   "后台提交编码任务给本机 OpenCode agent（经 ACP / Agent Client Protocol 接入）执行（立即返回，完成后由完成事件汇报）。适合代码生成、工程实现与多步骤任务。",
		"omp":       "后台提交编码任务给本机 OMP agent（经 ACP / Agent Client Protocol 接入，默认 deepseek/deepseek-flash，不占 GLM Coding Plan 套餐）执行（立即返回，完成后由完成事件汇报）。与 run_opcnode 同经 ACP 接入，区别是 ACP 客户端实现换成 omp（spawn `omp acp`）；适合代码生成、工程实现与多步骤任务。",
		"pi":        "后台提交编码任务给本机 pi coding agent CLI 执行（直接 CLI 接入，默认 GLM Coding Plan 套餐的 glm-5.3-flash；完成回报会回显实际生效模型）（立即返回，完成后由完成事件汇报）。适合代码生成、工程实现与多步骤任务。",
		"antigravity": "后台提交编码任务给本机 Google Antigravity CLI agent（agy，经 ACP / Agent Client Protocol 接入，spawn `agy acp`）执行（立即返回，完成后由完成事件汇报）。默认模型跟随 agy 本机 settings.json（当前 Gemini 4 Neon (Low)），额度走 Google/Gemini 账号、不占 GLM Coding Plan / DeepSeek / MOSS；适合代码生成、工程实现与多步骤任务。",
	}
	for _, name := range []string{"codex", "claude", "codebuddy", "opcnode", "omp", "pi", "antigravity"} {
		if _, exists := d.cfg.AgentSpecs()[name]; !exists {
			continue
		}
		if !d.cfg.AgentEnabled(name) {
			continue
		}
		toolName := "run_" + name
		if name == "claude" {
			toolName = "run_claude_code"
		}
		doc := toolDoc[name] + ("同一件事的多轮调整会自动复用同一 CLI session 延续上下文；" +
			"需要强制归到同一会话时传 session_key（相同 key 必复用同一 session）。" +
			"要续接某个已知会话（含外部/hook 事件报回的会话）时传 session_id=该 CLI 会话 id" +
			"（codex thread id 等，可从事件文本的「会话 [session: …]」或 read_task_logs 的 session 字段取得）；" +
			"session_id 与 session_key 同传时以 session_id 优先，直接按该会话续接。")
		// 该 agent 现有的命名会话 key 原样列进工具说明，防止调度 LLM 对同一件事即兴起新名字
		if existing, dbErr := d.database.ListActiveNamedSessions(name, 5); dbErr == nil && len(existing) > 0 {
			var lines []string
			for _, r := range existing {
				key, _ := r["session_key"].(string)
				parts := strings.SplitN(key, "|", 3)
				display := key
				if len(parts) == 3 {
					display = parts[2]
				}
				topic, _ := r["topic"].(string)
				lastUsed, _ := r["last_used_at"].(string)
				tr := []rune(topic)
				if len(tr) > 40 {
					topic = string(tr[:40]) + "…"
				}
				lines = append(lines, fmt.Sprintf("    - %s（主题片段: %s，最近使用 %s）", display, topic, lastUsed))
			}
			doc += ("\n\n该 agent 当前已有的命名会话（同一件事的追加/调整任务，session_key" +
				" 必须从下面原样选一个，不要新造名字；确实是全新事情才另起新 key）：\n" +
				strings.Join(lines, "\n"))
		}
		if name == "opcnode" {
			t, derr := utils.InferTool(toolName, doc, d.makeOpenCodeDispatchTool(req))
			add1(t, derr, toolName)
			continue
		}
		if name == "omp" {
			t, derr := utils.InferTool(toolName, doc, d.makeOmpDispatchTool(req))
			add1(t, derr, toolName)
			continue
		}
		if name == "pi" {
			t, derr := utils.InferTool(toolName, doc, d.makePiDispatchTool(req))
			add1(t, derr, toolName)
			continue
		}
		if name == "antigravity" {
			t, derr := utils.InferTool(toolName, doc, d.makeAntigravityDispatchTool(req))
			add1(t, derr, toolName)
			continue
		}
		t, derr := utils.InferTool(toolName, doc, d.makeDispatchTool(req, name))
		add1(t, derr, toolName)
	}
	return tools, names
}
