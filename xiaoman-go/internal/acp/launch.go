package acp

// OmpDefaultModel 是 GLM-5.3-flash 在 omp 侧的 provider/model 命名。
//
// 模型映射（同一套 GLM，两个 ACP agent 的 provider 前缀不同）：
//   - opencode：zhipuai-coding-plan/glm-5.3-flash
//   - omp     ：zhipu-coding-plan/glm-5.3-flash（见 session/new 的
//     configOptions[model].currentValue 与 options[].value；裸名 glm-5.3-flash
//     会被 omp 拒绝："Unknown ACP model"）
//
// config 与 acp 共用此常量，避免默认模型出现两份字面量。
const OmpDefaultModel = "zhipu-coding-plan/glm-5.3-flash"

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
//   - omp：命令 omp，参数 acp，默认模型 GLM-5.3-flash（omp 侧命名）。
var builtinLaunches = map[string]LaunchConfig{
	"opencode": {Args: []string{"acp"}},
	"omp":      {Command: "omp", Args: []string{"acp"}, Model: OmpDefaultModel},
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
