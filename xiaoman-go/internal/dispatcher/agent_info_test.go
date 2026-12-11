package dispatcher

import (
	"context"
	"strings"
	"testing"

	"xiaoman/internal/config"
	"xiaoman/internal/settings"
)

func TestUpdateAgentInfoToolAndPromptSection(t *testing.T) {
	cfg := config.Load()
	cfg.DataDir = t.TempDir()
	cfg.AgentInfoOverride = map[string]string{}
	cfg.AgentEnabledOverride = map[string]bool{}
	settings.Bind(cfg)

	d := &Dispatcher{cfg: cfg}

	// 1. 更新合法 agent 信息
	want := "擅长 Go 后端与单测，用户偏好复杂重构优先调用。"
	msg, err := d.updateAgentInfo(context.Background(), updateAgentInfoArgs{
		Agent: "codex",
		Info:  want,
	})
	if err != nil {
		t.Fatalf("updateAgentInfo error: %v", err)
	}
	if !strings.Contains(msg, "已更新") {
		t.Fatalf("unexpected msg: %q", msg)
	}
	if got := cfg.AgentInfo("codex"); got != want {
		t.Fatalf("cfg.AgentInfo(codex) = %q, want %q", got, want)
	}

	// 2. 验证会注入到系统提示词片段
	section := d.agentInfoPromptSection()
	if !strings.Contains(section, want) {
		t.Fatalf("agentInfoPromptSection missing updated info: %s", section)
	}

	// 3. 未知 agent 返回友好提示
	badMsg, err := d.updateAgentInfo(context.Background(), updateAgentInfoArgs{
		Agent: "nonexistent",
		Info:  "test",
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !strings.Contains(badMsg, "未知 agent") {
		t.Fatalf("expected unknown agent message, got: %q", badMsg)
	}
}
