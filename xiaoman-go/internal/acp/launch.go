package acp

// OmpDefaultModel 是 omp 默认模型（omp 侧 provider/model 命名）。
//
// 历史与现状：omp 原默认 zhipu-coding-plan/glm-5.3-flash（GLM Coding Plan 套餐）。
// 2026-11-19 起该套餐角色移交给 pi（直接 CLI 接入，见 config.PiDefaultModel），
// omp 改用不占 GLM Coding Plan 的 DeepSeek 官方模型 deepseek/deepseek-flash——
// omp 模型目录含 deepseek provider（deepseek-flash / deepseek-v4-flash /
// deepseek-v4-flash-vision-exp / deepseek-v4-pro），且 DeepSeek API key 已在
// omp 凭据库（~/.omp/agent/agent.db auth_credentials）登记，开箱可用。
// 注：omp 目录无 moss provider，"moss/nex-n2.6"（opcnode 侧经 opencode.json
// 自定义 provider）对 omp 不可用，故不选。
//
// 模型映射备注（同一套 GLM 在 opencode 侧的命名不同）：
//   - opencode：zhipuai-coding-plan/glm-5.3-flash（裸名 glm-5.3-flash 会被
//     omp 拒绝："Unknown ACP model"，必须带 provider 前缀）
//
// config 与 acp 共用此常量，避免默认模型出现两份字面量。
const OmpDefaultModel = "deepseek/deepseek-flash"

// LaunchConfig 是一个 ACP agent 的启动配置：拉起哪个进程、传什么参数/环境、
// 以及未显式指定 model 时使用的默认模型。
//
// 设计要点：stdio JSON-RPC 的协议实现全部复用 acp.go（initialize / session/new
// / session/load / session/set_config_option / session/prompt / session/update），
// 各 ACP agent 之间只差这份"怎么把 agent 进程拉起来"的配置，不复制协议代码。
type LaunchConfig struct {
	Command string   // 可执行程序；空 → OPENCODE_BIN 或 opencode（保持 opcnode 旧行为）
	Args    []string // 传给程序的参数；空 → ["acp"]
	Env     []string // 追加到子进程环境的 KEY=VALUE（在 os.Environ() 之后）
	Model   string   // 默认 provider/model；为空则沿用 agent 自带默认
}

// builtinLaunches 是各 ACP agent 各自填的一份启动配置。
//   - opencode / opcnode：默认项，Command 留空以兼容 OPENCODE_BIN；不强制默认模型
//     （沿用 OpenCode 自身默认，保持现有行为）。
//   - omp：命令 omp，参数 acp，默认模型 deepseek/deepseek-flash（不占 GLM 套餐）。
//   - antigravity：命令 agy（Google Antigravity CLI），参数 acp + --dangerously-skip-permissions
//     （`agy acp --help` 确认该 flag 作用为 "Auto-approve all tool permission requests"，
//     从启动侧跳过权限审批，避免权限请求无人应答导致任务卡死）；不强制默认模型
//     （沿用 agy 自身 settings.json 的默认模型，当前本机为 Gemini 4 Neon (Low)；
//     2026-11-25 实测 `agy acp` 为 ACP v1 stdio 服务，支持 session/load 续接）。
var builtinLaunches = map[string]LaunchConfig{
	"opencode":    {Args: []string{"acp"}},
	"omp":         {Command: "omp", Args: []string{"acp"}, Model: OmpDefaultModel},
	"antigravity": {Command: "agy", Args: []string{"acp", "--dangerously-skip-permissions"}},
}

// BuiltinLaunch 返回命名启动配置；name 为空或未知时回退到 opencode（默认项），
// 这样 opcnode 的 argv 不带 --agent 也能照常工作。
func BuiltinLaunch(name string) LaunchConfig {
	if lc, ok := builtinLaunches[name]; ok {
		return lc
	}
	return builtinLaunches["opencode"]
}

// ValidLaunchName 报告 name 是否为已知内置配置（空=默认 opencode，合法）。
// 供 CLI 在非法取值时明确告警，而不是静默吞掉。
func ValidLaunchName(name string) bool {
	if name == "" {
		return true
	}
	_, ok := builtinLaunches[name]
	return ok
}
