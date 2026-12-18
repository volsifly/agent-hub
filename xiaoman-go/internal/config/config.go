// Package config 小满 Go 版配置：加载 .env（与 Python 版共用同一份），环境变量同名对齐 app/config.py。
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/joho/godotenv"

	"xiaoman/internal/acp"
)

// PiDefaultModel pi coding agent 的默认模型：GLM Coding Plan（中国区）里的
// glm-5.3-flash，provider 前缀 zai-coding-cn（pi 侧命名，见 ~/.pi/agent 模型目录；
// pi auth check --provider zai-coding-cn 已就绪）。pi 接管 omp 原先"吃 GLM 套餐"的角色，
// omp 自身改用非 GLM 套餐模型（见 acp.OmpDefaultModel）。
const PiDefaultModel = "zai-coding-cn/glm-5.3-flash"

// ObsidianVaultDefault 通用文件工具默认放行的 Obsidian 笔记库根目录（用户 2026-12-15 指定）。
// 仅为绝对路径白名单条目，不含任何隐私内容；可用 AGENT_HUB_FILE_TOOL_ROOTS 追加其他根目录。
const ObsidianVaultDefault = "/home/volsifly/文档/ObsidianNote"

// AgentSpec 单个 CLI agent 的命令模板（对应 config.AGENT_SPECS 条目）。
type AgentSpec struct {
	Label       string
	Argv        []string
	StdinPrompt bool
	Description string
	Session     *AgentSessionSpec
}

// AgentSessionSpec session 复用参数模板（resume_argv / force_id_argv）。
type AgentSessionSpec struct {
	ForceIDArgv []string
	ResumeArgv  []string
}

// DefaultDispatcherMaxSteps allows about 60 model/tool round trips with a finite graph limit.
const DefaultDispatcherMaxSteps = 120

// Config 运行配置（字段语义与 app/config.py 一一对应）。
type Config struct {
	SharedSessionID string
	Host            string
	Port            int

	BaseDir         string
	DataDir         string
	DBPath          string
	WorkspaceDir    string
	MemoryPath      string
	AgentsMdPath    string
	CustomSkillsDir string
	SettingsPath    string
	StaticDir       string
	NotebookDir     string

	UploadDir         string
	MediaDir          string
	OutboxDir         string
	MaxUploadMB       float64
	UploadAllowedExts map[string]struct{}

	// FileToolRoots 通用本地文件工具（file_read/write/append/list_dir）允许访问的根目录白名单。
	// 默认含 ObsidianNote vault、hub 自身 data 目录和 phone-archive；AGENT_HUB_FILE_TOOL_ROOTS 可追加更多根目录。
	FileToolRoots []string
	// FileToolMaxWriteKB 单次 file_write/file_append 允许写入的最大字节数（KB）。默认 512KB。
	FileToolMaxWriteKB int

	TaskRunsDir          string
	HookURL              string
	HookRetryTimes       int
	HookRetryIntervalSec float64

	LLMProvider      string
	LLMAPIKey        string
	LLMBaseURL       string
	LLMModel         string
	LLMTemperature   *float32
	LLMProxyEnabled  bool
	LLMProxyType     string // http | https | socks5
	LLMProxyHost     string
	LLMProxyPort     int
	LLMProxyUsername string
	LLMProxyPassword string

	// DispatcherMaxSteps 调度员 ReAct Agent 单轮最大步数（graph 节点执行次数，
	// model/tools 各算一步，即约 MaxSteps/2 轮工具调用）。太小会让多工具任务
	// 以 [GraphRunError] exceeds max steps 失败。环境变量 DISPATCHER_MAX_STEPS。
	DispatcherMaxSteps int

	HistoryAutoContextEnabled     bool
	HistoryAutoContextMaxMessages int
	HistoryInjectionEnabled       bool
	HistoryInjectionMaxMessages   int

	ContextMessageLimit       int
	CLITimeoutSeconds         int
	OutputLimitChars          int
	LLMResultLimitChars       int
	ReplyOutputTailChars      int
	TaskWorkers               int
	TaskMaxAttempts           int
	TaskRetryBackoffSecs      float64
	ExternalEventAgentMode    bool
	ExternalEventSummaryChars int
	AgentHubCallbackURL       string

	// 熔断器（cli_breaker）
	CLIFastFailThreshold       int
	CLIFastFailMS              int
	CLIBreakerBackoffSeconds   float64
	CLISessionHealCooldownSecs float64

	// CLI session 复用（agent_sessions）
	SessionReuseEnabled bool
	CLISessionReuseDays float64

	// 权限放行参数（CLI_PERMISSION_ARGS，CLI_PERMISSION_ARGS_JSON 可覆盖）
	CLIPermissionArgs map[string][]string
	OpenCodeModel     string // 可选：未按任务指定时 opcnode 使用的 ACP 会话模型
	OmpModel          string // omp 默认模型（AGENT_HUB_OMP_MODEL），默认 acp.OmpDefaultModel
	PiModel           string // pi 默认模型（AGENT_HUB_PI_MODEL），默认 PiDefaultModel（GLM Coding Plan 的 glm-5.3-flash）
	// AntigravityModel antigravity 可选模型（AGENT_HUB_ANTIGRAVITY_MODEL）。默认空 = 不注入
	// model，沿用 agy 自身 settings.json 的默认模型（本机当前 Gemini 4 Neon (Low)）。
	AntigravityModel string

	// 默认 ACP agent 开关：ACP_DEFAULT_AGENT=omp|opencode，默认 omp。
	// ACPDefaultAgent 为归一化后的 omp|opencode；ACPDefaultAgentInvalid 为非法原值，
	// 供启动日志明确 WARN（不静默吞掉），非法时已回退默认 omp。
	ACPDefaultAgent        string
	ACPDefaultAgentInvalid string

	// Codex App Server 接入（internal/codexapp）
	// CodexMode: appserver（默认，常驻 app-server + stdio JSON-RPC）| exec（旧一次性子进程；
	// appserver 初始化失败自动回退 exec）。非法值回退 exec 并由 CodexModeInvalid 触发启动告警。
	CodexMode string
	// CodexModeInvalid 非法的 AGENT_HUB_CODEX_MODE 原值（合法时为空），供启动日志告警说明已回退 exec。
	CodexModeInvalid string
	// CodexAppServerAddr 连接目标：空=自起 `codex app-server --stdio` 单例；
	// daemon|proxy=经 `codex app-server proxy` 连本机共享 daemon（可与用户 TUI 共享实例）；
	// unix://PATH=直连 Unix socket；ws://HOST:PORT / wss://=WebSocket 直连。
	CodexAppServerAddr string
	// CodexApproval 审批策略：whitelist（默认，只读/白名单命令自动放行，其余拒绝并上报）|
	// allow_all（全部放行）| deny_all（全部拒绝并上报）
	CodexApproval string
	// CodexApprovalWhitelist 额外放行的命令前缀（逗号分隔，大小写不敏感）
	CodexApprovalWhitelist []string
	// CodexSandbox thread 沙箱策略（read-only | workspace-write | danger-full-access）
	CodexSandbox string
	// CodexAskForApproval thread 审批策略（untrusted | on-request | never）
	CodexAskForApproval string
	// CodexIdleTimeoutSecs app-server 连接空闲回收秒数（无在跑 turn 超过该时长则断开，按需重连）
	CodexIdleTimeoutSecs float64
	// CodexMaxConcurrent 不同 thread 的 turn 并行上限
	CodexMaxConcurrent int

	// mock agent（MOCK_AGENT=1 启用）
	MockAgentEnabled bool

	// agent 启停（settings.json 可覆盖；默认除 claude 外全部启用）
	AgentEnabledOverride map[string]bool

	// agent 信息（特点、能力、用户调用偏好等；settings.json 可覆盖，未设置时回退到 AgentSpec.Description）
	AgentInfoOverride map[string]string

	// agent 摸底
	AgentProfileSurveyHours float64

	// 视觉模型（vision）
	VisionBaseURL            string
	VisionAPIKey             string
	VisionModel              string
	VisionMaxImageMB         float64
	VisionTimeoutSeconds     float64
	VisionEnabled            bool
	ChatVisionEnabled        bool
	ChatVisionMaxImages      int
	ChatVisionMaxImageMB     float64
	ChatVisionTimeoutSeconds float64

	// 用量快照与额度守护
	QuotaRetentionDays           float64
	QuotaCleanupIntervalHours    float64
	QuotaCleanupVacuum           bool
	CodexWeeklyBlockRemainingPct float64

	// 邮件事件源（预留，与 Python 版一致：未实现轮询，仅占位）
	EventEmailIMAPHost string
	EventEmailUser     string
	EventEmailPass     string

	// 钉钉通道
	DingtalkEnabled        bool
	DingtalkAppKey         string
	DingtalkAppSecret      string
	DingtalkRobotCode      string
	DingtalkAPIBase        string
	DingtalkOAPIBase       string
	DingtalkCallbackToken  string
	DingtalkCallbackAESKey string
	DingtalkAllowedSenders []string
	DingtalkAtSender       bool

	// 微信通道
	WechatCallbackToken   string
	DingtalkPollInterval  float64
	DingtalkReplyTitle    string
	DingtalkQuoteReply    bool
	DingtalkQuoteMaxChars int
	DingtalkTitleMaxChars int

	// 微信通道
	WechatEnabled               bool
	WechatTransport             string
	WechatWebhookURL            string
	WechatMediaDir              string
	WechatPollInterval          float64
	WechatILinkBaseURL          string
	WechatILinkCDNBaseURL       string
	WechatILinkAppID            string
	WechatILinkAppVersion       string
	WechatILinkBotType          string
	WechatILinkBotAgent         string
	WechatILinkStateDir         string
	WechatILinkLongPollMS       int
	WechatILinkAPITimeoutMS     int
	WechatILinkQRTimeoutMS      int
	WechatILinkLoginTTLS        int
	WechatILinkStalePauseS      int
	WechatSendBackoffScheduleS  []int
	WechatImmediateReplyOnly    bool
	WechatReplyMaxAgeS          int
	WechatBacklogMergeThreshold int

	StopCommands map[string]struct{}
}

func getenv(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// resolveBasePath 把配置里的相对目录解析为基于调度员工作目录（BaseDir）的绝对路径，
// 绝对路径原样返回。workspace 这类目录会作为 --cwd 写进派发 argv，而 CLI 子进程的
// 工作目录可能不同于调度员（hook-runner 会把 CLI 的 cwd 设为 workspace 本身），
// 相对值会被子进程按自身 cwd 二次解析（历史 bug：agent_workspace/default 被拼成
// <root>/agent_workspace/default/agent_workspace/default）。
func resolveBasePath(base, p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(base, p)
}

// executableDir 返回当前进程可执行文件所在目录；测试可注入。失败时返回空串。
var executableDir = func() string {
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return ""
	}
	return filepath.Dir(exe)
}

// resolveStaticDir 解析静态资源目录。显式配置仍按 BaseDir 解析相对值；
// 默认值依次从进程 cwd、可执行文件所在目录向上查找仓库根的 static/：
// 前者覆盖从 xiaoman-go/ 等仓库子目录启动，后者覆盖 systemd、cd /tmp、
// 相对路径启动的游离进程等 cwd 完全不在仓库内的场景。都未命中时回退
// <BaseDir>/static，保持既有行为。
func resolveStaticDir(baseDir, configured string) string {
	if configured != "" {
		return resolveBasePath(baseDir, configured)
	}
	for _, start := range []string{baseDir, executableDir()} {
		if dir := findStaticDir(start); dir != "" {
			return dir
		}
	}
	return filepath.Join(baseDir, "static")
}

// findStaticDir 从 dir 逐级向上查找含 static/admin.html 的目录；未命中返回空串。
func findStaticDir(dir string) string {
	dir = filepath.Clean(dir)
	for {
		candidate := filepath.Join(dir, "static")
		if info, err := os.Stat(filepath.Join(candidate, "admin.html")); err == nil && !info.IsDir() {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// normalizeCodexMode 归一化并校验 AGENT_HUB_CODEX_MODE（默认 appserver）：
//   - 空 / appserver → appserver（常驻 app-server，默认）；
//   - exec → exec（一次性子进程回退路径，始终可用）；
//   - 其它非法值 → 返回 (exec, 原值)：回退 exec，原值交由启动日志明确告警，不静默。
func normalizeCodexMode(raw string) (mode, invalid string) {
	m := strings.ToLower(strings.TrimSpace(raw))
	switch m {
	case "", "appserver":
		return "appserver", ""
	case "exec":
		return "exec", ""
	default:
		return "exec", m
	}
}

// normalizeACPDefaultAgent 归一化 ACP_DEFAULT_AGENT（默认 omp）：
//   - 空 / omp → omp（omp 为新的默认 ACP 编码 agent）；
//   - opencode / opcnode → opencode（保留旧 ACP agent 可用）；
//   - 其它非法值 → 返回 (omp, 原值)：回退默认并由启动日志明确告警，不静默。
func normalizeACPDefaultAgent(raw string) (agent, invalid string) {
	a := strings.ToLower(strings.TrimSpace(raw))
	switch a {
	case "", "omp":
		return "omp", ""
	case "opencode", "opcnode":
		return "opencode", ""
	default:
		return "omp", a
	}
}

func getenvInt(key string, def int) int {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func getenvFloat(key string, def float64) float64 {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			return f
		}
	}
	return def
}

func getenvBool(key string, def bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	if v == "" {
		return def
	}
	return v == "1" || v == "true" || v == "yes" || v == "on"
}

func getenvBoolLoose(key string, def bool) bool {
	// 与 Python 版 VisionEnabled 语义一致：显式 0/false/no/off 才关闭；留空按默认开启
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	if v == "" {
		return def
	}
	return !(v == "0" || v == "false" || v == "no" || v == "off")
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func extSet(s string) map[string]struct{} {
	set := map[string]struct{}{}
	for _, e := range strings.Split(s, ",") {
		if e = strings.ToLower(strings.TrimSpace(e)); e != "" {
			e = strings.TrimPrefix(e, ".")
			set[e] = struct{}{}
		}
	}
	return set
}

// defaultFileToolRoots 通用文件工具的默认根目录白名单：Obsidian vault、hub 自身 data 目录和 phone-archive。
// AGENT_HUB_FILE_TOOL_ROOTS（逗号分隔）可追加更多根目录；默认根目录始终保留（"至少含"）。
func defaultFileToolRoots(dataDir string) []string {
	roots := []string{ObsidianVaultDefault, dataDir, "/home/volsifly/AI-WORK-SPACE/phone-archive"}
	for _, r := range strings.Split(os.Getenv("AGENT_HUB_FILE_TOOL_ROOTS"), ",") {
		if r = strings.TrimSpace(r); r != "" {
			roots = append(roots, r)
		}
	}
	return roots
}

// Load 读取 .env（可被 AGENT_HUB_ENV_FILE 覆盖路径）+ 环境变量，构造配置。
// 加载失败不致命：与 Python 版一致，环境变量本身已够用。
func Load() *Config {
	envFile := getenv("AGENT_HUB_ENV_FILE", ".env")
	if _, err := os.Stat(envFile); err == nil {
		_ = godotenv.Load(envFile)
	}

	dataDir := getenv("AGENT_HUB_DATA_DIR", "data")
	baseDir, _ := os.Getwd()

	// 默认 appserver；非法值回退 exec 并保留原值供启动日志明确告警（不静默）。
	codexMode, codexModeInvalid := normalizeCodexMode(getenv("AGENT_HUB_CODEX_MODE", "appserver"))
	// 默认 ACP agent=omp；非法值回退 omp 并保留原值供启动日志明确告警（不静默）。
	acpDefault, acpDefaultInvalid := normalizeACPDefaultAgent(getenv("ACP_DEFAULT_AGENT", "omp"))

	// 方案①：codex 免审批配套环境变量（APPROVAL / SANDBOX / ASK_FOR_APPROVAL）。
	// 这三个变量在 codex 派发时配套注入到 codex 子进程；这里同步作为 codex thread 层
	// 审批/沙箱的权威取值，使 appserver 模式不再下发 on-request / workspace-write，
	// 真正实现全放行、免审批。仅作用于 codex 相关字段，不影响其它 agent。
	codexApproval := strings.ToLower(getenv("AGENT_HUB_CODEX_APPROVAL", "whitelist"))
	if v := strings.TrimSpace(os.Getenv("APPROVAL")); v != "" {
		codexApproval = strings.ToLower(v)
	}
	codexSandbox := strings.TrimSpace(getenv("AGENT_HUB_CODEX_SANDBOX", "workspace-write"))
	if v := strings.TrimSpace(os.Getenv("SANDBOX")); v != "" {
		codexSandbox = v
	}
	codexAskForApproval := strings.TrimSpace(getenv("AGENT_HUB_CODEX_ASK_FOR_APPROVAL", "on-request"))
	if v := strings.TrimSpace(os.Getenv("ASK_FOR_APPROVAL")); v != "" {
		codexAskForApproval = v
	}

	cfg := &Config{
		SharedSessionID: "default",
		Host:            getenv("AGENT_HUB_HOST", "192.168.27.4"),
		Port:            getenvInt("AGENT_HUB_PORT", 8058),

		BaseDir:         baseDir,
		DataDir:         dataDir,
		DBPath:          getenv("AGENT_HUB_DB", dataDir+"/agent_hub.sqlite3"),
		WorkspaceDir:    resolveBasePath(baseDir, getenv("AGENT_HUB_WORKSPACE", "agent_workspace")),
		MemoryPath:      getenv("AGENT_HUB_MEMORY", dataDir+"/memory.md"),
		AgentsMdPath:    getenv("AGENT_HUB_AGENTS_MD", dataDir+"/AGENTS.md"),
		CustomSkillsDir: getenv("AGENT_HUB_CUSTOM_SKILLS", dataDir+"/skills"),
		SettingsPath:    getenv("AGENT_HUB_SETTINGS", dataDir+"/settings.json"),
		StaticDir:       resolveStaticDir(baseDir, getenv("AGENT_HUB_STATIC_DIR", "")),
		NotebookDir:     resolveBasePath(baseDir, getenv("AGENT_HUB_NOTEBOOK_DIR", filepath.Join(dataDir, "notebook"))),

		UploadDir:         getenv("AGENT_HUB_UPLOAD_DIR", dataDir+"/uploads"),
		MediaDir:          getenv("AGENT_HUB_MEDIA_DIR", dataDir+"/media"),
		OutboxDir:         getenv("AGENT_HUB_OUTBOX_DIR", dataDir+"/outbox"),
		MaxUploadMB:       getenvFloat("AGENT_HUB_MAX_UPLOAD_MB", 20),
		UploadAllowedExts: extSet(getenv("AGENT_HUB_UPLOAD_EXTS", "")),

		FileToolRoots:      defaultFileToolRoots(dataDir),
		FileToolMaxWriteKB: getenvInt("AGENT_HUB_FILE_TOOL_MAX_WRITE_KB", 512),

		TaskRunsDir:          getenv("AGENT_HUB_TASK_RUNS_DIR", dataDir+"/task_runs"),
		HookURL:              getenv("AGENT_HUB_HOOK_URL", fmt.Sprintf("http://127.0.0.1:%d/api/events", getenvInt("AGENT_HUB_PORT", 8058))),
		HookRetryTimes:       getenvInt("AGENT_HUB_HOOK_RETRY_TIMES", 6),
		HookRetryIntervalSec: getenvFloat("AGENT_HUB_HOOK_RETRY_INTERVAL", 3),

		LLMProvider:      getenv("LLM_PROVIDER", "openai_compatible"),
		LLMAPIKey:        os.Getenv("LLM_API_KEY"),
		LLMBaseURL:       os.Getenv("LLM_BASE_URL"),
		LLMModel:         os.Getenv("LLM_MODEL"),
		LLMProxyEnabled:  getenvBool("LLM_PROXY_ENABLED", false),
		LLMProxyType:     strings.ToLower(getenv("LLM_PROXY_TYPE", "http")),
		LLMProxyHost:     strings.TrimSpace(os.Getenv("LLM_PROXY_HOST")),
		LLMProxyPort:     getenvInt("LLM_PROXY_PORT", 0),
		LLMProxyUsername: strings.TrimSpace(os.Getenv("LLM_PROXY_USERNAME")),
		LLMProxyPassword: os.Getenv("LLM_PROXY_PASSWORD"),

		DispatcherMaxSteps: getenvInt("DISPATCHER_MAX_STEPS", DefaultDispatcherMaxSteps),

		HistoryAutoContextEnabled:     getenvBool("HISTORY_AUTO_CONTEXT_ENABLED", true),
		HistoryAutoContextMaxMessages: getenvInt("HISTORY_AUTO_CONTEXT_MAX_MESSAGES", 30),
		HistoryInjectionEnabled:       getenvBool("HISTORY_INJECTION_ENABLED", true),
		HistoryInjectionMaxMessages:   getenvInt("HISTORY_INJECTION_MAX_MESSAGES", 30),

		ContextMessageLimit:       getenvInt("CONTEXT_MESSAGE_LIMIT", 12),
		CLITimeoutSeconds:         getenvInt("CLI_TIMEOUT_SECONDS", 86400),
		OutputLimitChars:          getenvInt("OUTPUT_LIMIT_CHARS", 200000),
		LLMResultLimitChars:       getenvInt("LLM_RESULT_LIMIT_CHARS", 8000),
		ReplyOutputTailChars:      getenvInt("REPLY_OUTPUT_TAIL_CHARS", 2500),
		TaskWorkers:               getenvInt("TASK_WORKERS", 2),
		TaskMaxAttempts:           getenvInt("TASK_MAX_ATTEMPTS", 3),
		TaskRetryBackoffSecs:      getenvFloat("TASK_RETRY_BACKOFF_SECONDS", 3),
		ExternalEventAgentMode:    getenvBool("EXTERNAL_EVENT_AGENT_HANDLED", true),
		ExternalEventSummaryChars: getenvInt("EXTERNAL_EVENT_SUMMARY_CHARS", 200),
		AgentHubCallbackURL:       os.Getenv("AGENT_HUB_CALLBACK_URL"),

		CLIFastFailThreshold:       getenvInt("CLI_FAST_FAIL_THRESHOLD", 2),
		CLIFastFailMS:              getenvInt("CLI_FAST_FAIL_MS", 3000),
		CLIBreakerBackoffSeconds:   getenvFloat("CLI_BREAKER_BACKOFF_SECONDS", 30),
		CLISessionHealCooldownSecs: getenvFloat("CLI_SESSION_HEAL_COOLDOWN_SECONDS", 600),

		SessionReuseEnabled: getenvBool("AGENT_HUB_SESSION_RESUME", true),
		CLISessionReuseDays: getenvFloat("AGENT_HUB_SESSION_REUSE_DAYS", 7),

		CLIPermissionArgs: map[string][]string{
			"codex":     {"--dangerously-bypass-approvals-and-sandbox"},
			"claude":    {"--dangerously-skip-permissions"},
			"codebuddy": {"-y", "--permission-mode", "bypassPermissions"},
		},
		OpenCodeModel:          getenv("AGENT_HUB_OPENCODE_MODEL", ""),
		OmpModel:               getenv("AGENT_HUB_OMP_MODEL", acp.OmpDefaultModel),
		PiModel:                getenv("AGENT_HUB_PI_MODEL", PiDefaultModel),
		AntigravityModel:       getenv("AGENT_HUB_ANTIGRAVITY_MODEL", ""),
		ACPDefaultAgent:        acpDefault,
		ACPDefaultAgentInvalid: acpDefaultInvalid,

		CodexMode:              codexMode,
		CodexModeInvalid:       codexModeInvalid,
		CodexAppServerAddr:     strings.TrimSpace(os.Getenv("AGENT_HUB_CODEX_APPSERVER_ADDR")),
		CodexApproval:          codexApproval,
		CodexSandbox:           codexSandbox,
		CodexAskForApproval:    codexAskForApproval,
		CodexIdleTimeoutSecs:   getenvFloat("AGENT_HUB_CODEX_IDLE_TIMEOUT", 1800),
		CodexMaxConcurrent:     getenvInt("AGENT_HUB_CODEX_MAX_CONCURRENT", 4),
		CodexApprovalWhitelist: splitCSV(os.Getenv("AGENT_HUB_CODEX_APPROVAL_WHITELIST")),

		MockAgentEnabled:     getenvBoolLoose("MOCK_AGENT", false),
		AgentEnabledOverride: map[string]bool{},
		AgentInfoOverride:    map[string]string{},

		AgentProfileSurveyHours: getenvFloat("AGENT_PROFILE_SURVEY_HOURS", 24),

		VisionBaseURL:            strings.TrimSpace(os.Getenv("VISION_BASE_URL")),
		VisionAPIKey:             strings.TrimSpace(os.Getenv("VISION_API_KEY")),
		VisionModel:              strings.TrimSpace(os.Getenv("VISION_MODEL")),
		VisionMaxImageMB:         getenvFloat("VISION_MAX_IMAGE_MB", 20),
		VisionTimeoutSeconds:     getenvFloat("VISION_TIMEOUT_SECONDS", 60),
		VisionEnabled:            getenvBoolLoose("AGENT_HUB_VISION", true),
		ChatVisionEnabled:        getenvBool("CHAT_VISION_ENABLED", true),
		ChatVisionMaxImages:      getenvInt("CHAT_VISION_MAX_IMAGES", 4),
		ChatVisionMaxImageMB:     getenvFloat("CHAT_VISION_MAX_IMAGE_MB", getenvFloat("VISION_MAX_IMAGE_MB", 20)),
		ChatVisionTimeoutSeconds: getenvFloat("CHAT_VISION_TIMEOUT_SECONDS", getenvFloat("VISION_TIMEOUT_SECONDS", 60)),

		QuotaRetentionDays:           getenvFloat("QUOTA_RETENTION_DAYS", 7),
		QuotaCleanupIntervalHours:    getenvFloat("QUOTA_CLEANUP_INTERVAL_HOURS", 6),
		QuotaCleanupVacuum:           getenvBool("QUOTA_CLEANUP_VACUUM", false),
		CodexWeeklyBlockRemainingPct: getenvFloat("CODEX_WEEKLY_BLOCK_REMAINING_PCT", 5),

		EventEmailIMAPHost: os.Getenv("EVENT_EMAIL_IMAP_HOST"),
		EventEmailUser:     os.Getenv("EVENT_EMAIL_USER"),
		EventEmailPass:     os.Getenv("EVENT_EMAIL_PASS"),

		DingtalkEnabled:        getenvBool("DINGTALK_ENABLED", true),
		DingtalkAppKey:         os.Getenv("DINGTALK_APP_KEY"),
		DingtalkAppSecret:      os.Getenv("DINGTALK_APP_SECRET"),
		DingtalkRobotCode:      os.Getenv("DINGTALK_ROBOT_CODE"),
		DingtalkAPIBase:        getenv("DINGTALK_API_BASE", "https://api.dingtalk.com"),
		DingtalkOAPIBase:       getenv("DINGTALK_OAPI_BASE", "https://oapi.dingtalk.com"),
		DingtalkCallbackToken:  os.Getenv("DINGTALK_CALLBACK_TOKEN"),
		DingtalkCallbackAESKey: os.Getenv("DINGTALK_CALLBACK_AES_KEY"),
		DingtalkAllowedSenders: splitCSV(os.Getenv("DINGTALK_ALLOWED_SENDERS")),
		DingtalkAtSender:       getenvBool("DINGTALK_AT_SENDER", false),
		WechatCallbackToken:    os.Getenv("WECHAT_CALLBACK_TOKEN"),
		DingtalkPollInterval:   getenvFloat("DINGTALK_POLL_INTERVAL", 1.0),
		DingtalkReplyTitle:     getenv("DINGTALK_REPLY_TITLE", "小满消息"),
		DingtalkQuoteReply:     getenvBool("DINGTALK_QUOTE_REPLY", true),
		DingtalkQuoteMaxChars:  getenvInt("DINGTALK_QUOTE_MAX_CHARS", 60),
		DingtalkTitleMaxChars:  getenvInt("DINGTALK_TITLE_MAX_CHARS", 30),

		WechatEnabled:               getenvBool("WECHAT_ENABLED", true),
		WechatTransport:             strings.ToLower(strings.TrimSpace(getenv("WECHAT_TRANSPORT", "ilink"))),
		WechatWebhookURL:            os.Getenv("WECHAT_WEBHOOK_URL"),
		WechatMediaDir:              getenv("AGENT_HUB_WECHAT_MEDIA_DIR", dataDir+"/media/wechat"),
		WechatPollInterval:          getenvFloat("WECHAT_POLL_INTERVAL", 1.0),
		WechatILinkBaseURL:          getenv("WECHAT_ILINK_BASE_URL", "https://ilinkai.weixin.qq.com"),
		WechatILinkCDNBaseURL:       getenv("WECHAT_ILINK_CDN_BASE_URL", "https://novac2c.cdn.weixin.qq.com/c2c"),
		WechatILinkAppID:            getenv("WECHAT_ILINK_APP_ID", "bot"),
		WechatILinkAppVersion:       getenv("WECHAT_ILINK_APP_VERSION", "2.4.10"),
		WechatILinkBotType:          getenv("WECHAT_ILINK_BOT_TYPE", "3"),
		WechatILinkBotAgent:         getenv("WECHAT_ILINK_BOT_AGENT", "OpenClaw"),
		WechatILinkStateDir:         getenv("AGENT_HUB_WECHAT_ILINK_STATE_DIR", dataDir+"/wechat"),
		WechatILinkLongPollMS:       getenvInt("WECHAT_ILINK_LONG_POLL_MS", 35000),
		WechatILinkAPITimeoutMS:     getenvInt("WECHAT_ILINK_API_TIMEOUT_MS", 15000),
		WechatILinkQRTimeoutMS:      getenvInt("WECHAT_ILINK_QR_TIMEOUT_MS", 35000),
		WechatILinkLoginTTLS:        getenvInt("WECHAT_ILINK_LOGIN_TTL_S", 480),
		WechatILinkStalePauseS:      getenvInt("WECHAT_ILINK_STALE_PAUSE_S", 3600),
		WechatImmediateReplyOnly:    getenvBool("WECHAT_IMMEDIATE_REPLY_ONLY", true),
		WechatReplyMaxAgeS:          getenvInt("WECHAT_REPLY_MAX_AGE_S", 1800),
		WechatBacklogMergeThreshold: getenvInt("WECHAT_BACKLOG_MERGE_THRESHOLD", 3),

		StopCommands: map[string]struct{}{},
	}

	// 微信出站退避序列
	for _, x := range splitCSV(getenv("WECHAT_SEND_BACKOFF_SCHEDULE_S", "60,300,900,3600")) {
		if n, err := strconv.Atoi(x); err == nil {
			cfg.WechatSendBackoffScheduleS = append(cfg.WechatSendBackoffScheduleS, n)
		}
	}

	if raw := os.Getenv("LLM_TEMPERATURE"); strings.TrimSpace(raw) != "" {
		if f, err := strconv.ParseFloat(strings.TrimSpace(raw), 32); err == nil {
			t := float32(f)
			cfg.LLMTemperature = &t
		}
	}

	// 权限放行参数可整体覆盖：CLI_PERMISSION_ARGS_JSON（JSON dict）
	if raw := strings.TrimSpace(os.Getenv("CLI_PERMISSION_ARGS_JSON")); raw != "" {
		var override map[string][]string
		if err := json.Unmarshal([]byte(raw), &override); err == nil {
			for k, v := range override {
				cfg.CLIPermissionArgs[k] = v
			}
		}
	}

	for _, s := range strings.Split(getenv("AGENT_HUB_STOP_COMMANDS",
		"停,停止,停下,停下来,stop,取消,别做了,中断"), ",") {
		if s = strings.ToLower(strings.TrimSpace(s)); s != "" {
			cfg.StopCommands[s] = struct{}{}
		}
	}
	return cfg
}

// LLMConfigured 调度 LLM 是否已配置（对应 config.llm_configured）。
func (c *Config) LLMConfigured() bool { return c.LLMAPIKey != "" && c.LLMModel != "" }

// VisionConfigured 独立视觉模型是否可用（对应 config.vision_configured）。
func (c *Config) VisionConfigured() bool {
	return c.VisionEnabled && c.VisionBaseURL != "" && c.VisionAPIKey != "" && c.VisionModel != ""
}

// WechatChannelEnabled 微信通道是否启用（对应 config.wechat_channel_enabled）。
func (c *Config) WechatChannelEnabled() bool {
	return c.WechatEnabled && (c.WechatTransport == "webhook" ||
		c.WechatTransport == "openclaw" || c.WechatTransport == "ilink")
}

// DingtalkConfigured 钉钉凭据是否齐全。
func (c *Config) DingtalkConfigured() bool {
	return c.DingtalkAppKey != "" && c.DingtalkAppSecret != "" && c.DingtalkRobotCode != ""
}

// DingtalkChannelEnabled 钉钉通道是否启用。
func (c *Config) DingtalkChannelEnabled() bool {
	return c.DingtalkEnabled && c.DingtalkConfigured()
}

// AgentEnabled 某 agent 是否启用（对应 config.agent_enabled：默认除 claude 外启用）。
func (c *Config) AgentEnabled(name string) bool {
	if v, ok := c.AgentEnabledOverride[name]; ok {
		return v
	}
	return name != "claude"
}

// AgentInfo 某 agent 的描述信息（特点、能力、用户调用偏好等）。
// 优先返回管理后台保存的自定义内容；未显式设置时回退到 AgentSpec.Description。
func (c *Config) AgentInfo(name string) string {
	if v, ok := c.AgentInfoOverride[name]; ok {
		return v
	}
	if spec, ok := c.AgentSpecs()[name]; ok && spec != nil {
		return spec.Description
	}
	return ""
}

// DispatchAgentNames 可派发 CLI agent 的规范顺序，也是 run_* 工具注册顺序。
// 这是 agent 白名单的唯一来源：self_evolve 的可选 agent 与 run_* 工具注册都从它派生，
// 新增 agent 只需在此追加并补 AgentSpecs/toolDoc 即自动对两条路径同时生效。
var DispatchAgentNames = []string{"codex", "claude", "codebuddy", "opcnode", "omp", "pi", "antigravity"}

// ActiveRunAgents 返回当前实际有 run_* 工具注册的 agent 名（在 AgentSpecs 中且已启用）。
// 顺序与 DispatchAgentNames 一致；settings.json 的 agents.<name>=false 会被 AgentEnabled 过滤掉。
func (c *Config) ActiveRunAgents() []string {
	specs := c.AgentSpecs()
	out := make([]string, 0, len(DispatchAgentNames))
	for _, name := range DispatchAgentNames {
		if _, ok := specs[name]; !ok {
			continue
		}
		if !c.AgentEnabled(name) {
			continue
		}
		out = append(out, name)
	}
	return out
}

// IsACPAgent 是否为经 ACP（stdio JSON-RPC）接入的编码 agent。
// opcnode=OpenCode，omp=OMP，antigravity=Google Antigravity CLI（agy acp）；
// 三者共用 acp.go 的协议实现。
func IsACPAgent(name string) bool {
	return name == "opcnode" || name == "omp" || name == "antigravity"
}

// DefaultACPAgentName 把默认 ACP agent 映射为 cliagent 内部派发名。
func (c *Config) DefaultACPAgentName() string {
	if c.ACPDefaultAgent == "opencode" {
		return "opcnode"
	}
	return "omp"
}

// DefaultACPToolName 默认 ACP agent 对应的对外工具名（run_omp / run_opcnode）。
func (c *Config) DefaultACPToolName() string {
	return "run_" + c.DefaultACPAgentName()
}

// AgentSpecs 当前可用 agent 注册表（含 mock，若启用）。
func (c *Config) AgentSpecs() map[string]*AgentSpec {
	specs := map[string]*AgentSpec{
		"codex": {
			Label:       "Codex CLI",
			Argv:        []string{"codex", "exec", "--skip-git-repo-check", "-C", "{workdir}", "-"},
			StdinPrompt: true,
			Description: "OpenAI Codex CLI，适合代码生成、修改、重构与运行验证",
			Session: &AgentSessionSpec{
				ResumeArgv: []string{"codex", "exec", "--skip-git-repo-check",
					"-C", "{workdir}", "resume", "{cli_session_id}", "-"},
			},
		},
		"claude": {
			Label:       "Claude Code",
			Argv:        []string{"claude", "-p", "--output-format", "text"},
			StdinPrompt: true,
			Description: "Claude Code CLI，适合多步骤编码任务与全流程实现",
			Session: &AgentSessionSpec{
				ForceIDArgv: []string{"--session-id", "{cli_session_id}"},
				ResumeArgv: []string{"claude", "-p", "--output-format", "text",
					"--resume", "{cli_session_id}"},
			},
		},
		"codebuddy": {
			Label:       "CodeBuddy",
			Argv:        []string{"codebuddy", "-p", "--output-format", "text"},
			StdinPrompt: true,
			Description: "腾讯 CodeBuddy CLI，适合代码生成与工程任务",
			Session: &AgentSessionSpec{
				ResumeArgv: []string{"codebuddy", "-p", "--output-format", "text",
					"--resume", "{cli_session_id}"},
			},
		},
		"opcnode": {
			Label:       "OpenCode (ACP)",
			Argv:        []string{hookRunnerCommand(), "acp", "--cwd", "{workdir}"},
			StdinPrompt: true,
			Description: "OpenCode agent（经 ACP 接入），适合代码生成、工程实现与多步骤任务",
			Session: &AgentSessionSpec{
				ResumeArgv: []string{hookRunnerCommand(), "acp", "--cwd", "{workdir}",
					"--resume", "{cli_session_id}"},
			},
		},
		// omp：同样走 xiaoman acp 适配器，但 --agent omp 选择 launch.go 的 omp 启动配置
		// （spawn `omp acp`），默认模型 deepseek/deepseek-flash（omp 侧命名，DeepSeek 官方
		// 凭据已在 omp 凭据库登记）——omp 不再使用 GLM Coding Plan 套餐。
		"omp": {
			Label:       "OMP (ACP)",
			Argv:        []string{hookRunnerCommand(), "acp", "--agent", "omp", "--cwd", "{workdir}"},
			StdinPrompt: true,
			Description: "OMP agent（经 ACP 接入，默认 deepseek/deepseek-flash，不占 GLM 套餐），适合代码生成、工程实现与多步骤任务",
			Session: &AgentSessionSpec{
				ResumeArgv: []string{hookRunnerCommand(), "acp", "--agent", "omp", "--cwd", "{workdir}",
					"--resume", "{cli_session_id}"},
			},
		},
		// pi：pi coding agent 直接 CLI 接入（pi 1.5.2 无 ACP 子命令，不能走 acp.go 协议）。
		// --print 非交互一次执行；非 TTY stdin/stdout 下 pi 自动进入 print 模式，管道输入
		// 会拼进首个 prompt（hook-runner 以 stdin 喂 <run>.prompt，正合此语义）。
		// --session-id <id>：当前目录下存在该 id 会话则续接、否则新建（id 由派发方预生成，
		// 复用/新建都确定无疑）。模型经 runArgv 注入 --model（默认 PiDefaultModel）。
		"pi": {
			Label:       "Pi CLI",
			Argv:        []string{"pi", "--print", "--mode", "text"},
			StdinPrompt: true,
			Description: "pi coding agent CLI（默认 GLM Coding Plan / glm-5.3-flash），适合代码生成、工程实现与多步骤任务",
			Session: &AgentSessionSpec{
				ForceIDArgv: []string{"--session-id", "{cli_session_id}"},
				ResumeArgv: []string{"pi", "--print", "--mode", "text",
					"--session-id", "{cli_session_id}"},
			},
		},
		// antigravity：Google Antigravity CLI（agy）经 ACP 接入（spawn `agy acp`，
		// 2026-11-25 实测为 ACP v1 stdio 服务，agentInfo=Antigravity ACP Server，
		// loadSession=true 支持按 session id 续接）。默认模型不注入、沿用 agy 自身
		// settings.json 配置（本机当前 Gemini 4 Neon (Low)）；额度走 Google/Gemini
		// 账号（oauth-personal），不占 GLM Coding Plan / DeepSeek / MOSS。
		"antigravity": {
			Label:       "Antigravity (ACP)",
			Argv:        []string{hookRunnerCommand(), "acp", "--agent", "antigravity", "--cwd", "{workdir}"},
			StdinPrompt: true,
			Description: "Google Antigravity CLI agent（经 ACP 接入，默认模型跟随 agy 本机配置），适合代码生成、工程实现与多步骤任务",
			Session: &AgentSessionSpec{
				ResumeArgv: []string{hookRunnerCommand(), "acp", "--agent", "antigravity", "--cwd", "{workdir}",
					"--resume", "{cli_session_id}"},
			},
		},
	}
	if c.MockAgentEnabled {
		specs["mock"] = c.mockSpec()
	}
	return specs
}

// hookRunnerCommand opcnode 的 ACP 适配器：直接用当前二进制自带的 acp 子命令
// （Go 版单二进制等价 Python 版 acp_runner.py）。
func hookRunnerCommand() string {
	exe, err := os.Executable()
	if err != nil {
		return os.Args[0]
	}
	if abs, err := filepath.Abs(exe); err == nil {
		return abs
	}
	return exe
}

// mockSpec 本地 mock agent（零成本联调）。
func (c *Config) mockSpec() *AgentSpec {
	exe := hookRunnerCommand()
	return &AgentSpec{
		Label:       "Mock Agent",
		Argv:        []string{exe, "mock-agent"},
		StdinPrompt: true,
		Description: "本地 mock agent，用于零成本联调（MOCK_AGENT=1 启用）",
		Session: &AgentSessionSpec{
			ForceIDArgv: []string{"--session-id", "{cli_session_id}"},
			ResumeArgv:  []string{exe, "mock-agent", "--resume", "{cli_session_id}"},
		},
	}
}

// EffectiveLLMBaseURL 解析实际请求端点（对应 orchestrator.py 的 provider 映射）。
func (c *Config) EffectiveLLMBaseURL() string {
	switch strings.ToLower(c.LLMProvider) {
	case "deepseek":
		if c.LLMBaseURL != "" {
			return c.LLMBaseURL
		}
		return "https://api.deepseek.com"
	case "dashscope":
		if c.LLMBaseURL != "" {
			return c.LLMBaseURL
		}
		return "https://dashscope.aliyuncs.com/compatible-mode/v1"
	default:
		return c.LLMBaseURL
	}
}

// Addr 监听地址。
func (c *Config) Addr() string { return fmt.Sprintf("%s:%d", c.Host, c.Port) }
