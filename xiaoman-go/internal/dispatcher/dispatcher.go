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
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/middlewares/skill"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"

	"xiaoman/internal/cliagent"
	"xiaoman/internal/config"
	"xiaoman/internal/db"
	"xiaoman/internal/learning"
	"xiaoman/internal/memsearch"
	"xiaoman/internal/notebook"
	"xiaoman/internal/scheduler"
)

// ErrLLMNotConfigured 调度 LLM 未配置（Python 版行为：退化为 @前缀直连/兜底播报）。
var ErrLLMNotConfigured = errors.New("调度 LLM 未配置（LLM_API_KEY / LLM_MODEL）")

const (
	// defaultLLMTimeout 普通事件单次 LLM HTTP 调用超时（与既有行为一致）。
	defaultLLMTimeout = 120 * time.Second
	// scheduledLLMTimeout 定时任务长上下文 ReAct 的单次 LLM HTTP 调用超时。
	// agent 类定时任务会注入 AGENTS.md、聊天历史与大量工具定义，单次推理可能超过 120s。
	scheduledLLMTimeout = 300 * time.Second
	// defaultRunTimeout 普通事件整轮 ReAct 的总超时。
	defaultRunTimeout = 5 * time.Minute
	// scheduledRunTimeout 定时任务整轮 ReAct 的总超时（覆盖多轮工具调用，仍为有限预算）。
	scheduledRunTimeout = 10 * time.Minute
	// scheduledHistoryMaxMessages 定时任务注入的跨轮历史条数上限；
	// 需要更久历史时调度员可按任务提示调用 read_chat_history，不额外放大每轮 payload。
	scheduledHistoryMaxMessages = 10
)

// SendFileFn send_file 工具的后端（dingtalk 通道注入；未注入时返回明确失败原因）。
var SendFileFn = func(sessionID, path, filename string) (map[string]any, error) {
	return nil, errors.New("钉钉通道未接入（当前环境钉钉未配置或未启用）")
}

// EmitFn 进度事件回调（run_started / run_finished / message_saved 等）。
type EmitFn func(event string, payload map[string]any)

// Dispatcher 调度员。
type Dispatcher struct {
	cfg         *config.Config
	database    *db.DB
	engine      *cliagent.Engine
	sched       *scheduler.Scheduler
	selfExe     string
	modelMu        sync.RWMutex
	model          *openai.ChatModel // nil = LLM 未配置
	scheduledModel *openai.ChatModel // 定时任务长上下文使用更充裕的单次超时；nil 时回退 model
	memSearchMu    sync.Mutex
	memSearch   *memsearch.Engine
}

// New 构造调度员；LLM 未配置时返回的实例 Handle 会返回 ErrLLMNotConfigured。
func New(ctx context.Context, cfg *config.Config, database *db.DB,
	engine *cliagent.Engine, sched *scheduler.Scheduler) *Dispatcher {
	d := &Dispatcher{cfg: cfg, database: database, engine: engine, sched: sched}
	d.selfExe = selfExecutable()
	d.EnsureCoreFiles()
	_ = d.ReloadModel(ctx)
	return d
}

// newChatModel 按指定单次调用超时构造 OpenAI 兼容模型客户端（含代理配置）。
// eino 在 HTTPClient 非空时会忽略 ChatModelConfig.Timeout，因此两处均传同一超时值。
func (d *Dispatcher) newChatModel(ctx context.Context, httpTimeout time.Duration) (*openai.ChatModel, error) {
	httpClient, err := d.cfg.NewLLMHTTPClient(httpTimeout)
	if err != nil {
		return nil, err
	}
	return openai.NewChatModel(ctx, &openai.ChatModelConfig{
		BaseURL:     d.cfg.EffectiveLLMBaseURL(),
		APIKey:      d.cfg.LLMAPIKey,
		Model:       d.cfg.LLMModel,
		Temperature: d.cfg.LLMTemperature,
		Timeout:     httpTimeout,
		HTTPClient:  httpClient,
	})
}

// ReloadModel 按当前 cfg 重新初始化调度员模型（含代理配置），保存设置后可即时热生效。
func (d *Dispatcher) ReloadModel(ctx context.Context) error {
	if !d.cfg.LLMConfigured() {
		d.modelMu.Lock()
		d.model = nil
		d.scheduledModel = nil
		d.modelMu.Unlock()
		return nil
	}
	cm, err := d.newChatModel(ctx, defaultLLMTimeout)
	if err != nil {
		log.Printf("[dispatcher] 初始化模型代理失败（降级为不可用）: %v", err)
		d.modelMu.Lock()
		d.model = nil
		d.scheduledModel = nil
		d.modelMu.Unlock()
		return err
	}
	// 定时任务单独使用更充裕的单次超时；构造失败则安全回退到普通模型。
	schedCM, err := d.newChatModel(ctx, scheduledLLMTimeout)
	if err != nil {
		log.Printf("[dispatcher] 初始化定时任务长超时模型失败（回退默认超时）: %v", err)
		schedCM = cm
	}
	d.modelMu.Lock()
	d.model = cm
	d.scheduledModel = schedCM
	d.modelMu.Unlock()
	if d.cfg.LLMProxyEnabled {
		log.Printf("[dispatcher] 调度员就绪 model=%s proxy=%s://%s:%d", d.cfg.LLMModel, d.cfg.LLMProxyType, d.cfg.LLMProxyHost, d.cfg.LLMProxyPort)
	} else {
		log.Printf("[dispatcher] 调度员就绪 model=%s proxy=off", d.cfg.LLMModel)
	}
	return nil
}

func (d *Dispatcher) getModel() *openai.ChatModel {
	d.modelMu.RLock()
	defer d.modelMu.RUnlock()
	return d.model
}

func (d *Dispatcher) getScheduledModel() *openai.ChatModel {
	d.modelMu.RLock()
	defer d.modelMu.RUnlock()
	return d.scheduledModel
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

// skill 已改为 eino 原生（adk/middlewares/skill）：skill 作为框架一等对象按
// <name>/SKILL.md 组织，由框架注入 skill 工具并按描述渐进式展示、按需加载全文。
// 原自研的 system prompt 手工索引拼接与 read_skill 工具已移除（见 native_skill.go）。

// SaveSkill 创建/更新自定义 skill。原生 skill 要求 <name>/SKILL.md 结构，
// 且 SKILL.md 必须以 YAML frontmatter（含 name / description）开头。
func (d *Dispatcher) SaveSkill(name, markdown string) string {
	if !skillNameRe.MatchString(name) {
		return fmt.Sprintf("skill 名不合法：%s（需为 2~40 位小写字母/数字/连字符）", name)
	}
	dir := filepath.Join(d.cfg.CustomSkillsDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "skill 目录创建失败：" + err.Error()
	}
	path := filepath.Join(dir, "SKILL.md")
	if err := os.WriteFile(path, []byte(ensureSkillFrontmatter(name, markdown)), 0o644); err != nil {
		return "skill 保存失败：" + err.Error()
	}
	return fmt.Sprintf("skill「%s」已保存为 %s/SKILL.md，下次事件处理即由框架按需加载。", name, name)
}

// ensureSkillFrontmatter 保证 SKILL.md 以 --- frontmatter 开头（原生 skill 的硬性要求）。
// 模型传入的 markdown 已含 frontmatter 时逐字保留；缺失时补最小 name/description。
func ensureSkillFrontmatter(name, markdown string) string {
	markdown = strings.TrimSpace(markdown)
	if strings.HasPrefix(markdown, "---") {
		return markdown + "\n"
	}
	return "---\nname: " + name + "\ndescription: " + name + "\n---\n\n" + markdown + "\n"
}

// DeleteSkill 删除 data/skills/ 下的自定义 skill（严格限制在 CustomSkillsDir 内）。
// kind: "file" 仅删 <name>/SKILL.md；"dir" 仅删 <name>/ 目录；"all"（默认）删两者中存在的项。
func (d *Dispatcher) DeleteSkill(name, kind string) string {
	name = strings.TrimSpace(name)
	if !skillNameRe.MatchString(name) {
		return fmt.Sprintf("skill 名不合法：%s（需为 2~40 位小写字母/数字/连字符）", name)
	}
	kind = strings.TrimSpace(strings.ToLower(kind))
	if kind == "" {
		kind = "all"
	}
	if kind != "file" && kind != "dir" && kind != "all" {
		return fmt.Sprintf("kind 不合法：%s（仅支持 file / dir / all）", kind)
	}
	var removed []string
	var errs []string
	if kind == "file" || kind == "all" {
		// 新结构：<name>/SKILL.md；同时兼容清理迁移前残留的平铺 <name>.md。
		for _, rel := range []string{filepath.Join(name, "SKILL.md"), name + ".md"} {
			filePath := filepath.Join(d.cfg.CustomSkillsDir, rel)
			if _, err := os.Stat(filePath); err == nil {
				if err := os.Remove(filePath); err != nil {
					errs = append(errs, filePath+": "+err.Error())
				} else {
					removed = append(removed, rel)
				}
			}
		}
	}
	if kind == "dir" || kind == "all" {
		dirPath := filepath.Join(d.cfg.CustomSkillsDir, name)
		if info, err := os.Stat(dirPath); err == nil && info.IsDir() {
			if err := os.RemoveAll(dirPath); err != nil {
				errs = append(errs, dirPath+": "+err.Error())
			} else {
				removed = append(removed, name+"/")
			}
		}
	}
	if len(errs) > 0 {
		return "skill 删除部分失败：" + strings.Join(errs, "; ")
	}
	if len(removed) == 0 {
		return fmt.Sprintf("未找到可删除的 skill「%s」（kind=%s）。", name, kind)
	}
	return fmt.Sprintf("已删除 skill「%s」（%s），下次事件处理即生效。", name, strings.Join(removed, "、"))
}

// RunSkillScript 安全执行 data/skills/<name>/ 目录下的脚本（支持 scripts/ 子目录）。
// 严格校验路径边界，防止路径穿越与符号链接逃逸；自带超时与输出截断。
// unsetEnv 中的环境变量名会在启动子进程前从继承环境中剔除（不传则完全继承）。
func (d *Dispatcher) RunSkillScript(ctx context.Context, name, script string, args []string, timeoutSecs int, unsetEnv []string) string {
	name = strings.TrimSpace(name)
	if !skillNameRe.MatchString(name) {
		return fmt.Sprintf("skill 名不合法：%s（需为 2~40 位小写字母/数字/连字符）", name)
	}
	script = strings.TrimSpace(script)
	if script == "" || filepath.IsAbs(script) {
		return "script 必须是 skill 目录内的相对路径（如 scripts/run.sh）"
	}
	skillDir := filepath.Join(d.cfg.CustomSkillsDir, name)
	absSkillDir, err := filepath.Abs(skillDir)
	if err != nil {
		return "解析 skill 目录失败：" + err.Error()
	}
	realSkillDir, err := filepath.EvalSymlinks(absSkillDir)
	if err != nil {
		return fmt.Sprintf("skill 目录不存在：%s", name)
	}
	target := filepath.Join(absSkillDir, filepath.Clean(script))
	realTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return fmt.Sprintf("脚本不存在：%s/%s", name, script)
	}
	rel, err := filepath.Rel(realSkillDir, realTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "拒绝执行：脚本路径越界，必须位于 data/skills/" + name + "/ 目录内"
	}
	st, err := os.Stat(realTarget)
	if err != nil || st.IsDir() {
		return fmt.Sprintf("目标不是可执行文件：%s/%s", name, script)
	}

	if timeoutSecs <= 0 {
		timeoutSecs = 30
	}
	if timeoutSecs > 120 {
		timeoutSecs = 120
	}
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSecs)*time.Second)
	defer cancel()

	var cmd *exec.Cmd
	if st.Mode()&0o111 != 0 {
		cmd = exec.CommandContext(runCtx, realTarget, args...)
	} else {
		ext := strings.ToLower(filepath.Ext(realTarget))
		switch ext {
		case ".sh":
			cmd = exec.CommandContext(runCtx, "bash", append([]string{realTarget}, args...)...)
		case ".py":
			cmd = exec.CommandContext(runCtx, "python3", append([]string{realTarget}, args...)...)
		case ".js", ".mjs":
			cmd = exec.CommandContext(runCtx, "node", append([]string{realTarget}, args...)...)
		default:
			return fmt.Sprintf("脚本 %s/%s 无可执行权限且不支持自动推断解释器（支持 .sh / .py / .js 或 chmod +x）", name, script)
		}
	}
	if d.cfg.BaseDir != "" {
		cmd.Dir = d.cfg.BaseDir
	}
	env := buildSkillScriptEnv(os.Environ(), unsetEnv,
		"XIAOMAN_SKILL_NAME="+name,
		"XIAOMAN_SKILL_DIR="+realSkillDir,
		"XIAOMAN_DATA_DIR="+d.cfg.DataDir,
		"XIAOMAN_BASE_DIR="+d.cfg.BaseDir,
	)
	cmd.Env = env

	out, runErr := cmd.CombinedOutput()
	text := strings.TrimSpace(string(out))
	runes := []rune(text)
	truncated := false
	if len(runes) > 8000 {
		text = string(runes[:8000])
		truncated = true
	}
	if runCtx.Err() == context.DeadlineExceeded {
		return fmt.Sprintf("脚本执行超时（>%ds）：%s/%s\n%s", timeoutSecs, name, script, text)
	}
	suffix := ""
	if truncated {
		suffix = "\n...（输出已截断至 8000 字符）"
	}
	if runErr != nil {
		if text == "" {
			return fmt.Sprintf("脚本执行失败（%v）：%s/%s", runErr, name, script)
		}
		return fmt.Sprintf("脚本执行失败（%v）：%s/%s\n%s%s", runErr, name, script, text, suffix)
	}
	if text == "" {
		return fmt.Sprintf("脚本执行成功（无输出）：%s/%s", name, script)
	}
	return fmt.Sprintf("脚本执行成功：%s/%s\n%s%s", name, script, text, suffix)
}

// buildSkillScriptEnv 过滤继承环境后追加调度员注入的变量。
// unset 中的名字（去空白、忽略空项）会从继承环境中剔除；追加项最后写入，优先级最高。
func buildSkillScriptEnv(inherited, unset []string, extra ...string) []string {
	drop := make(map[string]struct{}, len(unset))
	for _, k := range unset {
		if k = strings.TrimSpace(k); k != "" {
			drop[k] = struct{}{}
		}
	}
	env := make([]string, 0, len(inherited)+len(extra))
	for _, kv := range inherited {
		if i := strings.IndexByte(kv, '='); i > 0 {
			if _, ok := drop[kv[:i]]; ok {
				continue
			}
		}
		env = append(env, kv)
	}
	return append(env, extra...)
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

// agentInfoPromptSection 组装各已启用 agent 的特点、能力与用户调用偏好，供调度员派发时参考。
func (d *Dispatcher) agentInfoPromptSection() string {
	specs := d.cfg.AgentSpecs()
	names := make([]string, 0, len(specs))
	for name := range specs {
		if d.cfg.AgentEnabled(name) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	var lines []string
	for _, name := range names {
		info := strings.TrimSpace(d.cfg.AgentInfo(name))
		if info == "" {
			continue
		}
		label := specs[name].Label
		lines = append(lines, fmt.Sprintf("- **%s（%s）**：%s", name, label, info))
	}
	if len(lines) == 0 {
		return ""
	}
	return "## 可用 Agent 信息（特点 / 能力 / 用户调用偏好）\n" + strings.Join(lines, "\n")
}

// systemPrompt 组装系统提示（SYS_PROMPT + AGENTS.md + Agent 信息 + 工作区台账 + 记事本主题索引 + 时间提醒）。
// 注意：skill 索引不再在此手工拼接——原生 skill 中间件会把 <available_skills>
// （名称 + 描述）注入到 skill 工具描述里，由框架负责渐进式展示与按需加载。
func (d *Dispatcher) systemPrompt() string {
	d.EnsureCoreFiles()
	prompt := strings.NewReplacer(
		"{agents_md}", d.LoadAgentsMd(),
		"{history_max}", fmt.Sprintf("%d", d.cfg.HistoryAutoContextMaxMessages),
		"{default_acp_agent}", d.cfg.DefaultACPToolName(),
	).Replace(sysPrompt)
	prompt += "\n\n" + systemTimeReminder()
	if section := d.agentInfoPromptSection(); section != "" {
		prompt += "\n\n" + section
	}
	if section := d.database.PromptSection(1500, d.workspaceTaskDigest); section != "" {
		prompt += "\n\n" + section
	}
	if section := d.notebookTopicsPromptSection(); section != "" {
		prompt += "\n\n" + section
	}
	return prompt
}

// notebookTopicsPromptSection 组装当前所有 active 记事本主题的精简索引，直接注入系统提示，
// 避免调度员看不到已有主题而把同一件事拆成多个 topic_key。
func (d *Dispatcher) notebookTopicsPromptSection() string {
	if strings.TrimSpace(d.cfg.NotebookDir) == "" {
		return ""
	}
	topics, err := notebook.NewStore(d.cfg.NotebookDir).List("", 500)
	if err != nil || len(topics) == 0 {
		return ""
	}
	goals := map[string]learning.Goal{}
	if d.database != nil {
		if rows, e := (learning.Store{DB: d.database.SQL()}).Goals(); e == nil {
			for _, g := range rows {
				goals[g.Topic] = g
			}
		}
	}
	// Keep completed keys for deduplication, after actionable goals.
	sort.SliceStable(topics, func(i, j int) bool { return topics[i].Status != "done" && topics[j].Status == "done" })
	var b strings.Builder
	fmt.Fprintf(&b, "## 当前记事本主题索引（active，共 %d 个；按更新时间倒序）\n", len(topics))
	b.WriteString("写入记事本前必须先对照下表：同一事项或同一系统同一问题直接复用已有 topic_key，禁止为同一件事另建新主题；仅当确属全新事项时才新建 topic_key。\n")
	for _, t := range topics {
		status := t.Status
		if status == "" {
			status = "-"
		}
		next := ""
		if g, ok := goals[t.Key]; ok && g.Phase != "done" && status != "error" && status != "done" {
			status = g.Phase
			if g.Next != "" {
				next = fmt.Sprintf(" 下一步 %q", g.Next)
			}
		}
		line := fmt.Sprintf("- `%s`｜%s [%s]（更新 %s）%s\n", t.Key, t.Title, status, t.UpdatedAt, next)
		if status == "done" {
			line = fmt.Sprintf("- `%s` [done]\n", t.Key)
		}
		if b.Len()+len(line) > 12000 {
			b.WriteString("索引预算已满，剩余主题请用 notebook_list 查询。")
			break
		}
		b.WriteString(line)
	}
	return strings.TrimRight(b.String(), "\n")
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
	return fmt.Sprintf("[%s | %s | message_id=%d] %s: %s", m.CreatedAt, channel, m.ID, who, content)
}

// buildInput 组装本轮模型输入：跨轮记忆（历史）+ 本轮用户输入。
// 系统提示改由 adk.ChatModelAgent 的 Instruction 承载（原生 skill 中间件在
// BeforeAgent 里往 Instruction 追加渐进式展示说明），此处不再手工拼接。
// excludeMessageID：本轮触发消息自身 id（已落库），排除避免重复注入。
// imageURLs：本轮随消息附上的图片（data:image/...;base64,...），非空时本轮用户消息
// 以多模态 content 数组发给主模型，由主模型直接识图。
func (d *Dispatcher) buildInput(sessionID, userText string, imageURLs []string,
	excludeMessageID *int64, scheduled bool) []*schema.Message {
	var msgs []*schema.Message
	maxHistory := d.cfg.HistoryAutoContextMaxMessages
	if scheduled && maxHistory > scheduledHistoryMaxMessages {
		maxHistory = scheduledHistoryMaxMessages
	}
	if d.cfg.HistoryAutoContextEnabled && maxHistory > 0 {
		history, err := d.database.GetRecentMessages(sessionID, maxHistory+1)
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
	memory               *memoryTurn
	SessionID            string
	UserText             string // 已经格式化好的本轮输入（chat 原文 / 事件 describe）
	MessageID            *int64 // 本轮触发消息 id（派发关联与附件回填用）
	TaskID               string // 所属任务 id（熔断/CLI session 关联用）
	Channel              string // 渠道（出站路由提示）
	AllowScheduleChanges bool
	// ImageURLs 本轮用户消息携带的图片（data:image/...;base64,...）。
	// 非空时本轮 user 消息以多模态 content 数组发给主模型，由主模型直接识图
	//（deepseek-flash 支持视觉，无需独立视觉模型）。
	ImageURLs  []string
	Scheduled  bool          // 本轮由 agent 类定时任务或其完成钩子触发。
	replyTo    *atomic.Int64 // 本轮工具选定的引用目标。
	dispatched *atomic.Bool  // 本轮是否已成功提交 CLI，工具可能并行执行。
	Emit       EmitFn        // 进度事件回调（可为 nil）
}

// Reply 是调度员的回复正文及本轮选定的引用目标。
type Reply struct {
	Text             string
	ReplyToMessageID int64
}

// Handle 跑一轮 ReAct，返回最终回复。
// 每次调用新建 Agent 实例（工具闭包绑定本轮上下文），与 Python 版生命周期一致。
func (d *Dispatcher) Handle(ctx context.Context, req HandleRequest) (Reply, error) {
	model := d.getModel()
	if req.Scheduled {
		if schedModel := d.getScheduledModel(); schedModel != nil {
			model = schedModel
		}
	}
	if model == nil {
		return Reply{}, ErrLLMNotConfigured
	}
	req.memory = &memoryTurn{store: learning.Store{DB: d.database.SQL()}, text: req.UserText, task: req.TaskID}
	matched, err := req.memory.matching()
	if err != nil {
		return Reply{}, err
	}
	guidance := req.memory.store.Prompt(matched, req.TaskID)
	if req.Scheduled {
		req.dispatched = new(atomic.Bool)
		req.UserText = "[定时任务事件] 若本轮派发 CLI，将由后续完成钩子汇报。完成时只汇报有实质内容的结果、产出或具体失败，无需播报时输出 [静默]。\n" + req.UserText
	}
	if req.MessageID != nil {
		req.UserText = fmt.Sprintf("[关联用户消息 message_id=%d]\n%s", *req.MessageID, req.UserText)
	}
	req.replyTo = new(atomic.Int64)
	tools, _ := d.buildTools(req)
	maxSteps := d.cfg.DispatcherMaxSteps
	if maxSteps <= 0 {
		maxSteps = config.DefaultDispatcherMaxSteps
	}
	// 原生 skill 中间件：skill 是框架一等对象（<name>/SKILL.md），由框架负责按需加载。
	skillMW, err := skill.NewMiddleware(ctx, &skill.Config{
		Backend: newNativeSkillBackend(d.cfg.CustomSkillsDir),
	})
	if err != nil {
		return Reply{}, err
	}
	// MaxIterations 统计模型生成轮次；原 flow/agent/react 的 MaxStep 统计 pregel 节点
	// 步数（一轮工具调用≈2 步），折半以保持原有有限预算（见 steps_test.go）。
	maxIterations := maxSteps / 2
	if maxIterations <= 0 {
		maxIterations = 1
	}
	agent, err := adk.NewChatModelAgent(ctx, &adk.ChatModelAgentConfig{
		Instruction:   d.systemPrompt() + guidance,
		Model:         model,
		ToolsConfig:   adk.ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{Tools: tools}},
		MaxIterations: maxIterations,
		// 默认 GenModelInput 在检测到 SessionValues 时会用 FString 格式化 Instruction，
		// 而系统提示含大量字面量花括号（JSON 示例等）；这里原样拼接，规避误格式化。
		GenModelInput: func(_ context.Context, instruction string, input *adk.AgentInput) ([]*schema.Message, error) {
			msgs := make([]*schema.Message, 0, len(input.Messages)+1)
			if instruction != "" {
				msgs = append(msgs, schema.SystemMessage(instruction))
			}
			return append(msgs, input.Messages...), nil
		},
		Handlers: []adk.ChatModelAgentMiddleware{skillMW},
	})
	if err != nil {
		return Reply{}, err
	}
	runTimeout := defaultRunTimeout
	if req.Scheduled {
		runTimeout = scheduledRunTimeout
	}
	genCtx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	iter := agent.Run(genCtx, &adk.AgentInput{
		Messages: d.buildInput(req.SessionID, req.UserText, req.ImageURLs, req.MessageID, req.Scheduled),
	})
	// 消费完整迭代器：取最后一条非空 assistant 消息作为最终回复，并收集首个错误。
	// 必须读到迭代器关闭，否则 adk 内部的发送 goroutine 会阻塞。
	var lastContent string
	var runErr error
	for {
		evt, ok := iter.Next()
		if !ok {
			break
		}
		if evt == nil {
			continue
		}
		if evt.Err != nil {
			if runErr == nil {
				runErr = evt.Err
			}
			continue
		}
		if evt.Output == nil || evt.Output.MessageOutput == nil {
			continue
		}
		msg, mErr := evt.Output.MessageOutput.GetMessage()
		if mErr != nil {
			if runErr == nil {
				runErr = mErr
			}
			continue
		}
		if msg != nil && msg.Role == schema.Assistant && msg.Content != "" {
			lastContent = msg.Content
		}
	}
	if req.dispatched != nil && req.dispatched.Load() {
		if runErr != nil {
			log.Printf("[dispatcher] task_id=%s 已提交定时任务，图执行随后失败: %v", req.TaskID, runErr)
		}
		return Reply{}, nil // 避免重试整轮并重复提交已交给后台的任务。
	}
	if runErr != nil {
		return Reply{}, runErr
	}
	reply := lastContent
	if n := d.cfg.LLMResultLimitChars; n > 0 && len([]rune(reply)) > n {
		reply = string([]rune(reply)[:n])
	}
	return Reply{Text: reply, ReplyToMessageID: req.replyTo.Load()}, nil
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
			if inv, ok := t.(tool.InvokableTool); ok && req.memory != nil {
				t = guardedTool{inv, req.memory, name}
			}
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
	if req.replyTo != nil {
		t, err = utils.InferTool("set_reply_reference",
			"为本轮最终回复选择要引用的用户消息。仅在正文直接回应某条具体用户消息时使用已知的 message_id。独立通知无需调用。传 0 清除引用。",
			d.makeSetReplyReference(req))
		add1(t, err, "set_reply_reference")
	}
	t, err = utils.InferTool("read_task_logs",
		"读取任务台账与 CLI 执行记录（状态/退出码/输出尾部）。任务完成钩子事件处理时用它核实。",
		d.readTaskLogs)
	add1(t, err, "read_task_logs")
	t, err = utils.InferTool("read_agent_profiles",
		"读取各 CLI agent 的能力摸底报告（版本/MCP/Skills/Session/额度线索，定时更新）。",
		d.readAgentProfiles)
	add1(t, err, "read_agent_profiles")
	t, err = utils.InferTool("update_agent_info",
		"更新指定 CLI agent 的信息字段（特点、擅长能力、模型/额度情况、用户调用偏好等，整体覆写）。"+
			"立即落盘到 settings.json，管理后台「Agent 管理」页面与后续系统提示词立即可见。",
		d.updateAgentInfo)
	add1(t, err, "update_agent_info")
	t, err = utils.InferTool("read_memory", "读取长期记忆文件 memory.md 的全部内容。", d.readMemory)
	add1(t, err, "read_memory")
	t, err = utils.InferTool("write_memory",
		"整体覆写长期记忆文件 memory.md（内置防误冲保护与自动快照；日常小改请优先使用 patch_memory）。", d.writeMemory)
	add1(t, err, "write_memory")
	t, err = utils.InferTool("patch_memory",
		"增量修改长期记忆 memory.md：传 old_text+new_text 精确替换/删除，或传 append_text 末尾追加（自动快照，安全省 Token）。", d.patchMemory)
	add1(t, err, "patch_memory")
	t, err = utils.InferTool("search_memory",
		"混合检索（L1 FTS5 BM25 + L2 语义向量 RRF）小满全部记忆：memory.md、记事本 active/archive 归档笔记与 skills，返回最相关摘要片段与路径。", d.searchMemory)
	add1(t, err, "search_memory")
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
		"创建或更新一个自定义 skill：写入 data/skills/<name>/SKILL.md（原生 skill 标准结构，markdown 需含 frontmatter 的 name/description；缺失会自动补最小 frontmatter）。保存后下次事件处理由框架按需加载。",
		d.writeSkill)
	add1(t, err, "write_skill")
	t, err = utils.InferTool("delete_skill",
		"删除 data/skills/ 下的自定义 skill（严格限制在技能目录内）。kind 可选 file（仅删 <name>/SKILL.md 及迁移前残留的平铺 <name>.md，保留目录）、dir（仅删 <name>/ 目录）或 all（默认，两者均删）。",
		d.deleteSkill)
	add1(t, err, "delete_skill")
	t, err = utils.InferTool("run_skill_script",
		"执行指定 skill 目录（data/skills/<skill>/）下的脚本文件（如 scripts/xxx.sh 或 xxx.py）。严格限制在对应 skill 目录内，支持传参与超时控制（默认 30 秒，上限 120 秒）。可用 unset_env 剔除会干扰脚本的环境变量（如 [\"HONGLING_TOKEN\"]）。",
		d.runSkillScript)
	add1(t, err, "run_skill_script")
	// 原生 skill 由 adk/middlewares/skill 注入名为 skill 的工具，框架负责按需加载全文；
	// 不再注册自研 read_skill。
	t, err = utils.InferTool("self_evolve",
		"程序级自我进化：把进化目标交给指定的 CLI agent 修改调度员自己的项目代码。"+
			"可选 agent 动态取自当前实际激活的 run_* 工具（默认 codex，用户点名 agent 时原样使用）；"+
			"传了已下线/停用的 agent 会返回当前可用清单，请改用清单里的 agent。",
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

	// 通用本地文件工具：受限白名单（默认 ObsidianNote vault、hub data 目录和 phone-archive）。
	// 仅绝对路径、拒绝越界/系统关键路径、限制写入大小、避开 .sync-conflict-*。
	fileRootsDesc := strings.Join(d.cfg.FileToolRoots, "、")
	t, err = utils.InferTool("file_read",
		"读取白名单根目录内的本地文件全文（≤512KB，超出拒绝）。仅接受绝对路径；系统关键路径与越界路径一律拒绝，"+
			"拒绝读 .sync-conflict-*。用于读取 Obsidian 笔记或 hub data 文件。允许根目录："+fileRootsDesc+"。",
		d.fileRead)
	add1(t, err, "file_read")
	t, err = utils.InferTool("file_write",
		"在白名单根目录内创建或整体覆写一个本地文件（单次≤"+fmt.Sprintf("%dKB", d.cfg.FileToolMaxWriteKB)+"）。"+
			"仅绝对路径，拒绝越界/系统关键路径与 .sync-conflict-*。覆盖前先用 file_read 确认现有内容，避免误改用户笔记。"+
			"允许根目录："+fileRootsDesc+"。",
		d.fileWrite)
	add1(t, err, "file_write")
	t, err = utils.InferTool("file_append",
		"在白名单根目录内的文件末尾追加内容（不存在则创建，单次≤"+fmt.Sprintf("%dKB", d.cfg.FileToolMaxWriteKB)+"）。"+
			"仅绝对路径，拒绝越界/系统关键路径与 .sync-conflict-*。面向 Obsidian 碎片笔记：追加到固定笔记、"+
			"先写日期小标题（如 ## YYYY-MM-DD）再写正文，不逐条新建文件，不触碰 .git / obsidian-git 自动提交。"+
			"允许根目录："+fileRootsDesc+"。",
		d.fileAppend)
	add1(t, err, "file_append")
	t, err = utils.InferTool("list_dir",
		"列出白名单根目录内某个目录的文件与子目录（名称/类型/大小，跳过 .sync-conflict-*）。"+
			"仅绝对路径，拒绝越界与系统关键路径。允许根目录："+fileRootsDesc+"。",
		d.listDir)
	add1(t, err, "list_dir")

	t, err = utils.InferTool("schedule_list", "列出周期任务及启用状态。", d.makeScheduleList())
	add1(t, err, "schedule_list")
	if req.AllowScheduleChanges {
		t, err = utils.InferTool("schedule_create",
			"仅在用户明确要求周期执行时创建 agent 定时任务。一次性读取技能、调查或调用 API 请直接派发 CLI agent。", d.makeScheduleCreate())
		add1(t, err, "schedule_create")
		t, err = utils.InferTool("schedule_update",
			"修改周期性 agent 任务，或仅传 enabled=false 暂停已有任务并保留执行历史。", d.makeScheduleUpdate())
		add1(t, err, "schedule_update")
	}
	t, err = utils.InferTool("schedule_logs",
		"查看定时任务的执行历史（stdout/stderr/退出码/耗时，新→旧）。", d.makeScheduleLogs())
	add1(t, err, "schedule_logs")

	t, err = utils.InferTool("notebook_write",
		"小满记事本 V2：先读 notebook-writing 和 notebook_list 查重，复用 topic_key。收到用户直接消息先写 in_progress，派发、进展、完成或中断时按实际状态更新。"+
			"默认 mode=rewrite，先读旧文、融合去重，summary 传结论置顶、关键进展倒序、决策与坑、附录技术信息四块全文。覆写前自动备份最近 20 份，归档状态不变，写后读回校验。"+
			"append 仅兼容旧骨架。可传 task_ref 关联任务并去重，仅续作决定会话复用时用 notebook_task_index 读取。",
		d.trackNotebook(req))
	add1(t, err, "notebook_write")
	if req.memory != nil {
		t, err = utils.InferTool("capability_check", "执行已命中的能力，检查当前证据缺口。检查通过仅表示输入齐全。", req.memory.check)
		add1(t, err, "capability_check")
		t, err = utils.InferTool("propose_capability", "在 notebook_write 后对用户纠偏、重复操作、任务教训进行蒸馏。Kind 取经验/规则/技巧/方法，Name、Lesson、Method 精简，Scope 默认当前主题，通用为 *。When 任一触发词，Except 排除词，Require 必备证据，Deny 禁用工具名。Cases 给出 Text、Evidence 及 Want 为 pass、skip 的正反例，有必备证据时增加 missing 例。不要保留密钥、临时权限。", req.memory.propose(d.cfg.NotebookDir))
		add1(t, err, "propose_capability")
	}
	t, err = utils.InferTool("notebook_task_index", "仅续作该主题、决定会话复用时读取隐藏任务引用列表，禁止用于默认上下文。", d.notebookTaskIndex)
	add1(t, err, "notebook_task_index")
	t, err = utils.InferTool("notebook_list",
		"小满记事本查询（不返回任务索引）：按更新时间倒序列出记事本主题（标题、更新时间、最新一句结论、md 文件路径）。"+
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
		"codex":       "后台提交编码任务给本机 Codex CLI agent 执行（立即返回，完成后由完成事件汇报）。适合代码生成、修改、重构与运行验证。",
		"claude":      "后台提交编码任务给本机 Claude Code CLI agent 执行（立即返回，完成后由完成事件汇报）。适合多步骤编码任务与全流程实现。",
		"codebuddy":   "后台提交编码任务给本机 CodeBuddy CLI agent 执行（立即返回，完成后由完成事件汇报）。适合代码生成与工程任务。",
		"opcnode":     "后台提交编码任务给本机 OpenCode agent（经 ACP / Agent Client Protocol 接入）执行（立即返回，完成后由完成事件汇报）。适合代码生成、工程实现与多步骤任务。",
		"omp":         "后台提交编码任务给本机 OMP agent（经 ACP / Agent Client Protocol 接入，默认 deepseek/deepseek-flash，不占 GLM Coding Plan 套餐）执行（立即返回，完成后由完成事件汇报）。与 run_opcnode 同经 ACP 接入，区别是 ACP 客户端实现换成 omp（spawn `omp acp`）；适合代码生成、工程实现与多步骤任务。",
		"pi":          "后台提交编码任务给本机 pi coding agent CLI 执行（直接 CLI 接入，默认 GLM Coding Plan 套餐的 glm-5.3-flash；完成回报会回显实际生效模型）（立即返回，完成后由完成事件汇报）。适合代码生成、工程实现与多步骤任务。",
		"antigravity": "后台提交编码任务给本机 Google Antigravity CLI agent（agy，经 ACP / Agent Client Protocol 接入，spawn `agy acp`）执行（立即返回，完成后由完成事件汇报）。默认模型跟随 agy 本机 settings.json（当前 Gemini 4 Neon (Low)），额度走 Google/Gemini 账号、不占 GLM Coding Plan / DeepSeek / MOSS；适合代码生成、工程实现与多步骤任务。",
	}
	// 与 self_evolve 共用同一份激活 agent 来源（config.ActiveRunAgents），避免两处白名单漂移。
	for _, name := range d.cfg.ActiveRunAgents() {
		toolName := "run_" + name
		if name == "claude" {
			toolName = "run_claude_code"
		}
		doc := toolDoc[name] + ("同一件事的多轮调整会自动复用同一 CLI session 延续上下文；" +
			"需要强制归到同一会话时传 session_key（相同 key 必复用同一 session）。" +
			"要续接某个已知会话（含外部/hook 事件报回的会话）时传 session_id=该 CLI 会话 id" +
			"（codex thread id 等，可从事件文本的「会话 [session: …]」或 read_task_logs 的 session 字段取得）；" +
			"session_id 与 session_key 同传时以 session_id 优先，直接按该会话续接。")
		if name == "codex" || name == "codebuddy" {
			doc += "首次派发就为这件事指定稳定的 session_key，后续修改、补充、上传、重试沿用原名。仅当用户指定或已从该任务的执行记录核对过完整 ID 时才传 session_id。禁止把其他任务或系统通知的会话 ID 当作本任务 ID。续接失败时保留原绑定，报告原因，不得换名或省略 ID 另开会话。"
		}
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
