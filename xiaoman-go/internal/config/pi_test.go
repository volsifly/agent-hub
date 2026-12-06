// pi_test.go：pi 直连 CLI agent 的注册与默认模型（PiDefaultModel = GLM Coding Plan glm-5.3-flash）。
package config

import (
	"strings"
	"testing"
)

// TestPiSpecAndDefaultModel pi 注册为直连 CLI agent（非 ACP），
// 默认模型为 PiDefaultModel，AGENT_HUB_PI_MODEL 可覆盖。
func TestPiSpecAndDefaultModel(t *testing.T) {
	t.Setenv("AGENT_HUB_ENV_FILE", t.TempDir()+"/missing.env")
	cfg := Load()
	if cfg.PiModel != PiDefaultModel {
		t.Fatalf("默认 PiModel=%q，期望 %q", cfg.PiModel, PiDefaultModel)
	}
	if PiDefaultModel != "zai-coding-cn/glm-5.3-flash" {
		t.Fatalf("PiDefaultModel=%q，应为 GLM Coding Plan 的 glm-5.3-flash", PiDefaultModel)
	}
	spec, ok := cfg.AgentSpecs()["pi"]
	if !ok {
		t.Fatal("pi 未注册到 AgentSpecs")
	}
	if spec.Label != "Pi CLI" {
		t.Fatalf("pi Label=%q，期望 Pi CLI", spec.Label)
	}
	joined := strings.Join(spec.Argv, " ")
	if !strings.Contains(joined, "--print") || !strings.Contains(joined, "--mode text") {
		t.Fatalf("pi argv 应为非交互 print 模式: %v", spec.Argv)
	}
	if !strings.Contains(strings.Join(spec.Session.ForceIDArgv, " "), "--session-id") ||
		!strings.Contains(strings.Join(spec.Session.ResumeArgv, " "), "--session-id") {
		t.Fatalf("pi session argv 应带 --session-id: %+v", spec.Session)
	}
	if IsACPAgent("pi") {
		t.Fatal("pi 为直接 CLI 接入，不应被识别为 ACP agent")
	}

	t.Setenv("AGENT_HUB_PI_MODEL", " zai-coding-cn/glm-5.3-flash ")
	if cfg := Load(); cfg.PiModel != "zai-coding-cn/glm-5.3-flash" {
		t.Fatalf("env 覆盖 PiModel=%q", cfg.PiModel)
	}
}
