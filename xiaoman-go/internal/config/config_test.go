package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xiaoman/internal/acp"
)

// TestNormalizeCodexMode 校验开关归一化：默认/合法值原样，非法值回退 exec 并保留原值供告警。
func TestNormalizeCodexMode(t *testing.T) {
	cases := []struct {
		raw         string
		wantMode    string
		wantInvalid string
	}{
		{"appserver", "appserver", ""},
		{"APPSERVER", "appserver", ""},
		{" Appserver ", "appserver", ""},
		{"exec", "exec", ""},
		{"EXEC", "exec", ""},
		{"", "appserver", ""},
		{"foo", "exec", "foo"},
		{"ClI", "exec", "cli"},
	}
	for _, c := range cases {
		mode, invalid := normalizeCodexMode(c.raw)
		if mode != c.wantMode || invalid != c.wantInvalid {
			t.Errorf("normalizeCodexMode(%q) = (%q, %q)，期望 (%q, %q)",
				c.raw, mode, invalid, c.wantMode, c.wantInvalid)
		}
	}
}

// TestCodexModeDefaultIsAppserver 环境变量未设置时默认 appserver，且不产生非法值告警。
func TestCodexModeDefaultIsAppserver(t *testing.T) {
	t.Setenv("AGENT_HUB_CODEX_MODE", "") // getenv 回退到默认 appserver
	cfg := Load()
	if cfg.CodexMode != "appserver" {
		t.Fatalf("默认 CodexMode=%q，期望 appserver", cfg.CodexMode)
	}
	if cfg.CodexModeInvalid != "" {
		t.Fatalf("默认不应产生非法值告警，实际 %q", cfg.CodexModeInvalid)
	}
}

// TestCodexModeInvalidFallsBackToExec 非法值回退 exec，并保留原值供启动日志明确告警。
func TestCodexModeInvalidFallsBackToExec(t *testing.T) {
	t.Setenv("AGENT_HUB_CODEX_MODE", "bogus_mode")
	cfg := Load()
	if cfg.CodexMode != "exec" {
		t.Fatalf("非法值应回退 exec，实际 %q", cfg.CodexMode)
	}
	if cfg.CodexModeInvalid != "bogus_mode" {
		t.Fatalf("应保留非法原值供启动日志告警，实际 %q", cfg.CodexModeInvalid)
	}
}

// TestNormalizeACPDefaultAgent 校验默认 ACP agent 开关归一化：默认/合法值、非法值回退。
func TestNormalizeACPDefaultAgent(t *testing.T) {
	cases := []struct {
		raw         string
		wantAgent   string
		wantInvalid string
	}{
		{"omp", "omp", ""},
		{"OMP", "omp", ""},
		{" opencode ", "opencode", ""},
		{"opcnode", "opencode", ""},
		{"", "omp", ""},
		{"bogus", "omp", "bogus"},
	}
	for _, c := range cases {
		agent, invalid := normalizeACPDefaultAgent(c.raw)
		if agent != c.wantAgent || invalid != c.wantInvalid {
			t.Errorf("normalizeACPDefaultAgent(%q) = (%q, %q)，期望 (%q, %q)",
				c.raw, agent, invalid, c.wantAgent, c.wantInvalid)
		}
	}
}

// TestACPDefaultAgentSwitch 默认 ACP agent 开关端到端：默认 omp、可切 opencode、
// 非法值保留原值并回退 omp；同时验证内部派发名与对外工具名映射。
func TestACPDefaultAgentSwitch(t *testing.T) {
	t.Setenv("AGENT_HUB_ENV_FILE", t.TempDir()+"/missing.env")
	cases := []struct {
		env, wantAgent, wantName, wantTool, wantInvalid string
	}{
		{"", "omp", "omp", "run_omp", ""},
		{"omp", "omp", "omp", "run_omp", ""},
		{"opencode", "opencode", "opcnode", "run_opcnode", ""},
		{"bogus", "omp", "omp", "run_omp", "bogus"},
	}
	for _, c := range cases {
		t.Setenv("ACP_DEFAULT_AGENT", c.env)
		cfg := Load()
		if cfg.ACPDefaultAgent != c.wantAgent {
			t.Errorf("env=%q ACPDefaultAgent=%q，期望 %q", c.env, cfg.ACPDefaultAgent, c.wantAgent)
		}
		if cfg.ACPDefaultAgentInvalid != c.wantInvalid {
			t.Errorf("env=%q ACPDefaultAgentInvalid=%q，期望 %q", c.env, cfg.ACPDefaultAgentInvalid, c.wantInvalid)
		}
		if got := cfg.DefaultACPAgentName(); got != c.wantName {
			t.Errorf("env=%q DefaultACPAgentName=%q，期望 %q", c.env, got, c.wantName)
		}
		if got := cfg.DefaultACPToolName(); got != c.wantTool {
			t.Errorf("env=%q DefaultACPToolName=%q，期望 %q", c.env, got, c.wantTool)
		}
	}
}

// TestIsACPAgent 两个 ACP agent 均被识别，其它（含已改直接 CLI 的 antigravity）不是。
func TestIsACPAgent(t *testing.T) {
	for _, name := range []string{"opcnode", "omp"} {
		if !IsACPAgent(name) {
			t.Errorf("IsACPAgent(%q) 应为 true", name)
		}
	}
	for _, name := range []string{"codex", "claude", "codebuddy", "pi", "antigravity", "mock"} {
		if IsACPAgent(name) {
			t.Errorf("IsACPAgent(%q) 应为 false", name)
		}
	}
}

// TestOmpSpecAndDefaultModel omp 注册为 ACP agent，argv 选择 --agent omp，默认模型为 acp.OmpDefaultModel（deepseek/deepseek-flash，不占 GLM 套餐）。
func TestOmpSpecAndDefaultModel(t *testing.T) {
	t.Setenv("AGENT_HUB_ENV_FILE", t.TempDir()+"/missing.env")
	cfg := Load()
	if cfg.OmpModel != acp.OmpDefaultModel {
		t.Fatalf("默认 OmpModel=%q，期望 %q", cfg.OmpModel, acp.OmpDefaultModel)
	}
	spec, ok := cfg.AgentSpecs()["omp"]
	if !ok {
		t.Fatal("omp 未注册到 AgentSpecs")
	}
	joined := strings.Join(spec.Argv, " ")
	if !strings.Contains(joined, "--agent omp") || !strings.Contains(joined, "acp") {
		t.Fatalf("omp argv 未选择 omp 启动配置: %v", spec.Argv)
	}
	if !strings.Contains(strings.Join(spec.Session.ResumeArgv, " "), "--agent omp") {
		t.Fatalf("omp resume argv 未带 --agent omp: %v", spec.Session.ResumeArgv)
	}
}

// TestStaticDirResolution 回归 /admin 404：默认 static 必须定位到仓库根 static，
// 即使服务从 Go 模块子目录启动；显式相对值仍基于调度员 cwd 解析。
func TestStaticDirResolution(t *testing.T) {
	t.Setenv("AGENT_HUB_ENV_FILE", t.TempDir()+"/missing.env")

	t.Setenv("AGENT_HUB_STATIC_DIR", "")
	cfg := Load()
	want, err := filepath.Abs(filepath.Join("..", "..", "..", "static"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StaticDir != want {
		t.Fatalf("默认 StaticDir=%q，期望仓库根 %q", cfg.StaticDir, want)
	}
	if info, err := os.Stat(filepath.Join(cfg.StaticDir, "admin.html")); err != nil || info.IsDir() {
		t.Fatalf("默认 StaticDir 下应存在 admin.html：%v", err)
	}

	custom := filepath.Join(t.TempDir(), "custom-static")
	t.Setenv("AGENT_HUB_STATIC_DIR", custom)
	cfg = Load()
	if cfg.StaticDir != custom {
		t.Fatalf("绝对 AGENT_HUB_STATIC_DIR 应原样保留，实际 %q", cfg.StaticDir)
	}

	t.Setenv("AGENT_HUB_STATIC_DIR", "custom-static")
	cfg = Load()
	want = filepath.Join(cfg.BaseDir, "custom-static")
	if cfg.StaticDir != want {
		t.Fatalf("相对 AGENT_HUB_STATIC_DIR 应解析为 %q，实际 %q", want, cfg.StaticDir)
	}
}

// TestStaticDirResolutionOutsideRepo 模拟游离进程：cwd 完全在仓库之外
// （systemd / cd /tmp / 相对路径启动），可执行文件仍位于仓库 xiaoman-go/bin。
// 默认 static 应改从可执行文件位置向上定位仓库根，/admin 不随 cwd 漂移；
// 两个起点都未命中时回退 <cwd>/static，不猜测其它位置。
func TestStaticDirResolutionOutsideRepo(t *testing.T) {
	t.Setenv("AGENT_HUB_ENV_FILE", t.TempDir()+"/missing.env")
	t.Setenv("AGENT_HUB_STATIC_DIR", "")

	repoStatic, err := filepath.Abs(filepath.Join("..", "..", "..", "static"))
	if err != nil {
		t.Fatal(err)
	}
	exeDir, err := filepath.Abs(filepath.Join("..", "..", "..", "xiaoman-go", "bin"))
	if err != nil {
		t.Fatal(err)
	}

	outside := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	oldWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(outside); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWD) }()

	origExecutableDir := executableDir
	defer func() { executableDir = origExecutableDir }()

	executableDir = func() string { return exeDir }
	cfg := Load()
	if cfg.StaticDir != repoStatic {
		t.Fatalf("cwd 在仓库外时应经可执行文件定位到 %q，实际 %q", repoStatic, cfg.StaticDir)
	}

	executableDir = func() string { return filepath.Join(t.TempDir(), "bin") }
	cfg = Load()
	if want := filepath.Join(outside, "static"); cfg.StaticDir != want {
		t.Fatalf("均未命中时应回退 %q，实际 %q", want, cfg.StaticDir)
	}
}

// TestWorkspaceDirAbsolute cwd 重复拼接回归（run#242）：workspace 会作为 --cwd 进入
// 派发 argv，而 CLI 子进程的工作目录是 workspace 本身，相对值会被二次解析成
// <root>/agent_workspace/default/agent_workspace/default。因此 AGENT_HUB_WORKSPACE
// 的相对值与默认值都必须在 Load 时基于调度员工作目录解析为绝对路径；绝对值原样直通。
func TestWorkspaceDirAbsolute(t *testing.T) {
	t.Setenv("AGENT_HUB_ENV_FILE", t.TempDir()+"/missing.env")
	t.Setenv("AGENT_HUB_WORKSPACE", "agent_workspace")
	cfg := Load()
	if !filepath.IsAbs(cfg.WorkspaceDir) {
		t.Fatalf("相对 AGENT_HUB_WORKSPACE 应解析为绝对路径，实际 %q", cfg.WorkspaceDir)
	}
	if filepath.Base(cfg.WorkspaceDir) != "agent_workspace" {
		t.Fatalf("WorkspaceDir 基名应保留，实际 %q", cfg.WorkspaceDir)
	}
	// 默认值同样必须是绝对路径
	t.Setenv("AGENT_HUB_WORKSPACE", "")
	cfg = Load()
	if !filepath.IsAbs(cfg.WorkspaceDir) || filepath.Base(cfg.WorkspaceDir) != "agent_workspace" {
		t.Fatalf("默认 WorkspaceDir 应为绝对路径 <base>/agent_workspace，实际 %q", cfg.WorkspaceDir)
	}
	// 绝对路径配置直通，不二次拼接
	abs := filepath.Join(t.TempDir(), "ws")
	t.Setenv("AGENT_HUB_WORKSPACE", abs)
	cfg = Load()
	if cfg.WorkspaceDir != abs {
		t.Fatalf("绝对 AGENT_HUB_WORKSPACE 应原样保留，实际 %q", cfg.WorkspaceDir)
	}
}

// TestCLITimeoutDefaultIs24Hours 回归校验：CLI 默认超时已从 600s 放宽为 86400s（24h），
// 避免长任务在 10 分钟处被硬超时终止；环境变量覆盖仍正常生效。
func TestCLITimeoutDefaultIs24Hours(t *testing.T) {
	t.Setenv("AGENT_HUB_ENV_FILE", t.TempDir()+"/missing.env")
	t.Setenv("CLI_TIMEOUT_SECONDS", "")
	cfg := Load()
	if cfg.CLITimeoutSeconds != 86400 {
		t.Fatalf("默认 CLITimeoutSeconds=%d，期望 86400（不得回退 600）", cfg.CLITimeoutSeconds)
	}
	t.Setenv("CLI_TIMEOUT_SECONDS", "3600")
	cfg = Load()
	if cfg.CLITimeoutSeconds != 3600 {
		t.Fatalf("CLI_TIMEOUT_SECONDS 覆盖失败：实得 %d，期望 3600", cfg.CLITimeoutSeconds)
	}
}

// TestCodebuddySpecForceIDAndResume 回归：codebuddy 必须配置 ForceIDArgv (--session-id)
// 与 ResumeArgv (--resume)，新建会话即预生成固定 id，消除台账 session=<nil> 与兜底误绑。
func TestCodebuddySpecForceIDAndResume(t *testing.T) {
	t.Setenv("AGENT_HUB_ENV_FILE", t.TempDir()+"/missing.env")
	cfg := Load()
	spec, ok := cfg.AgentSpecs()["codebuddy"]
	if !ok || spec == nil || spec.Session == nil {
		t.Fatal("codebuddy 未配置 Session spec")
	}
	if got := strings.Join(spec.Session.ForceIDArgv, " "); got != "--session-id {cli_session_id}" {
		t.Fatalf("codebuddy ForceIDArgv=%q，期望 %q", got, "--session-id {cli_session_id}")
	}
	if got := strings.Join(spec.Session.ResumeArgv, " "); !strings.Contains(got, "--resume {cli_session_id}") {
		t.Fatalf("codebuddy ResumeArgv=%q，缺少 --resume {cli_session_id}", got)
	}
}
