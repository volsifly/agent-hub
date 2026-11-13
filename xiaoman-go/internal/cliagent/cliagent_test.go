package cliagent

import (
	"strings"
	"testing"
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
}

func containsStr(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}
