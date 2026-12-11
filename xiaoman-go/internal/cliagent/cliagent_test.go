package cliagent

import (
	"slices"
	"strings"
	"testing"

	"xiaoman/internal/acp"
	"xiaoman/internal/config"
)

func TestComposePrompt(t *testing.T) {
	prompt := ComposePrompt("写排序")
	if !strings.HasPrefix(prompt, "<task>\n写排序") || !strings.Contains(prompt, "【需要用户澄清】") {
		t.Fatalf("prompt wrong: %q", prompt)
	}
}

func TestInjectPermissionArgs(t *testing.T) {
	cfg := loadTestCfg()
	// codex：权限参数插在 "exec" 之后
	argv := injectPermissionArgs(cfg, "codex", []string{"codex", "exec", "-C", "/tmp", "-"})
	if argv[2] != "--dangerously-bypass-approvals-and-sandbox" {
		t.Fatalf("codex inject position wrong: %v", argv)
	}
	// 重复注入去重
	argv2 := injectPermissionArgs(cfg, "codex", argv)
	if strings.Count(strings.Join(argv2, " "), "--dangerously-bypass") != 1 {
		t.Fatalf("dedup failed: %v", argv2)
	}
	// claude：追加到尾部
	argv3 := injectPermissionArgs(cfg, "claude", []string{"claude", "-p"})
	if argv3[len(argv3)-1] != "--dangerously-skip-permissions" {
		t.Fatalf("claude inject wrong: %v", argv3)
	}
}

func TestBuildArgv(t *testing.T) {
	cfg := loadTestCfg()
	specs := cfg.AgentSpecs()
	// 新建：占位符替换 + force_id_argv
	argv := buildArgv(specs["codex"], "/tmp/w", "", false)
	if !containsStr(argv, "/tmp/w") {
		t.Fatalf("workdir not substituted: %v", argv)
	}
	// 复用：resume 模板
	argvResume := buildArgv(specs["codex"], "/tmp/w", "sess-123", true)
	if !containsStr(argvResume, "resume") || !containsStr(argvResume, "sess-123") {
		t.Fatalf("resume argv wrong: %v", argvResume)
	}
	// claude 新建带 force_id_argv
	argvClaude := buildArgv(specs["claude"], "/tmp/w", "fixed-id", false)
	if !containsStr(argvClaude, "--session-id") || !containsStr(argvClaude, "fixed-id") {
		t.Fatalf("force id argv wrong: %v", argvClaude)
	}
}

func TestOpenCodeDispatchModel(t *testing.T) {
	t.Setenv("AGENT_HUB_ENV_FILE", t.TempDir()+"/missing.env")
	t.Setenv("AGENT_HUB_OPENCODE_MODEL", " provider/env ")
	e := &Engine{cfg: config.Load()}
	const requested = "moss/nex-n2.6"
	if model := e.dispatchModel("opcnode", " "); model != "provider/env" {
		t.Fatalf("env model = %q", model)
	}
	if model := e.dispatchModel("opcnode", " "+requested+" "); model != requested {
		t.Fatalf("explicit model = %q", model)
	}
	if model := e.dispatchModel("codex", requested); model != "" {
		t.Fatalf("OpenCode model leaked into another agent: %q", model)
	}
	spec := e.cfg.AgentSpecs()["opcnode"]
	argv := e.runArgv(spec, "opcnode", "/work", "ses_test", true, requested)
	if !slices.Equal(argv[1:], []string{"acp", "--cwd", "/work", "--resume", "ses_test", "--model", requested}) {
		t.Fatalf("unexpected resume argv: %v", argv)
	}
	e.cfg.OpenCodeModel = ""
	argv = e.runArgv(spec, "opcnode", "/work", "", false, e.dispatchModel("opcnode", ""))
	if !slices.Equal(argv[1:], []string{"acp", "--cwd", "/work"}) {
		t.Fatalf("unexpected no-model argv: %v", argv)
	}
}

// TestOmpDispatchModel 验证 omp 走 ACP 派发：默认模型 GLM-5.3-flash、显式模型透传、
// argv 带 --agent omp 且 --model 追加在尾部；非 ACP agent 不注入模型。
func TestOmpDispatchModel(t *testing.T) {
	t.Setenv("AGENT_HUB_ENV_FILE", t.TempDir()+"/missing.env")
	e := &Engine{cfg: config.Load()}
	if model := e.dispatchModel("omp", " "); model != acp.OmpDefaultModel {
		t.Fatalf("omp 默认模型 = %q，期望 %q", model, acp.OmpDefaultModel)
	}
	const requested = "zhipu-coding-plan/glm-4.6"
	if model := e.dispatchModel("omp", " "+requested+" "); model != requested {
		t.Fatalf("显式模型 = %q", model)
	}
	if model := e.dispatchModel("codex", requested); model != "" {
		t.Fatalf("模型不应泄漏给非 ACP agent: %q", model)
	}
	spec := e.cfg.AgentSpecs()["omp"]
	argv := e.runArgv(spec, "omp", "/work", "ses_test", true, requested)
	want := []string{"acp", "--agent", "omp", "--cwd", "/work", "--resume", "ses_test", "--model", requested}
	if !slices.Equal(argv[1:], want) {
		t.Fatalf("omp resume argv 不符: %v", argv)
	}
}

func TestTruncate(t *testing.T) {
	long := strings.Repeat("a", 100)
	out := truncate(long, 10)
	if !strings.Contains(out, "中间已截断") {
		t.Fatalf("truncate should mark mid-cut: %q", out)
	}
	if len([]rune(out)) >= 100 {
		t.Fatalf("truncated output should be shorter")
	}
	if truncate("short", 10) != "short" {
		t.Fatalf("short text untouched")
	}
}

func TestQueueKey(t *testing.T) {
	if queueKeyOf("default", "sess-1") != "cli:sess-1" {
		t.Fatalf("cli queue key wrong")
	}
	if queueKeyOf("default", "") != "conversation:default" {
		t.Fatalf("conversation queue key wrong")
	}
	if got := queueKeyForDispatch("default", "sess-1", "codebuddy", "sk-1"); got != "cli:sess-1" {
		t.Fatalf("expected cli:sess-1, got %q", got)
	}
	if got := queueKeyForDispatch("default", "", "codebuddy", "codebuddy|named|taskA"); got != "session:codebuddy|named|taskA" {
		t.Fatalf("expected session key, got %q", got)
	}
	k1 := queueKeyForDispatch("default", "", "codebuddy", "")
	k2 := queueKeyForDispatch("default", "", "codex", "")
	if k1 == k2 || !strings.HasPrefix(k1, "new:codebuddy:") || !strings.HasPrefix(k2, "new:codex:") {
		t.Fatalf("expected unique concurrent keys, got %q and %q", k1, k2)
	}
}

func containsStr(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}
