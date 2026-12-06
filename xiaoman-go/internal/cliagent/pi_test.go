// pi_test.go：pi 直接 CLI 接入的模型选择与 argv 包装。
// pi 无 ACP 子命令，模型经 --model 传给 pi 本体，并以 bash 回显请求/实际生效模型。
package cliagent

import (
	"slices"
	"strings"
	"testing"

	"xiaoman/internal/config"
)

// TestPiDispatchModel pi 的模型选择：显式指定优先，其次 AGENT_HUB_PI_MODEL（自动去空白），
// 最后落到 config.PiDefaultModel。
func TestPiDispatchModel(t *testing.T) {
	t.Setenv("AGENT_HUB_ENV_FILE", t.TempDir()+"/missing.env")
	t.Setenv("AGENT_HUB_PI_MODEL", " zai-coding-cn/glm-5.3-flash ")
	e := &Engine{cfg: config.Load()}
	if model := e.dispatchModel("pi", "  "); model != "zai-coding-cn/glm-5.3-flash" {
		t.Fatalf("env model = %q", model)
	}
	if model := e.dispatchModel("pi", " zai-coding-cn/glm-5.3-flash "); model != "zai-coding-cn/glm-5.3-flash" {
		t.Fatalf("explicit model = %q", model)
	}
	e.cfg.PiModel = ""
	if model := e.dispatchModel("pi", ""); model != "" {
		t.Fatalf("未配置且未指定时应为空: %q", model)
	}
}

// TestPiRunArgvModelEcho 指定模型时 pi 的 argv 变为 bash 包装：
// 先回显「请求模型/实际生效模型」两行，再 exec pi ... --model <model>；
// 未指定模型时保持原始 argv，不注入 --model 也不做包装。
func TestPiRunArgvModelEcho(t *testing.T) {
	t.Setenv("AGENT_HUB_ENV_FILE", t.TempDir()+"/missing.env")
	e := &Engine{cfg: config.Load()}
	spec := e.cfg.AgentSpecs()["pi"]
	if spec == nil || spec.Label != "Pi CLI" {
		t.Fatalf("pi spec 未注册或 Label 不符: %+v", spec)
	}
	const model = "zai-coding-cn/glm-5.3-flash"
	argv := e.runArgv(spec, "pi", "/work", "ses_pi", true, model)
	if len(argv) != 3 || argv[0] != "/bin/bash" || argv[1] != "-c" {
		t.Fatalf("pi argv 应为 bash 包装: %v", argv)
	}
	script := argv[2]
	for _, want := range []string{
		"echo '[pi] 请求模型：" + model + "'",
		"echo '[pi] 实际生效模型：" + model + "'",
		"exec", "--model", model, "--session-id", "ses_pi",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("脚本缺少 %q: %s", want, script)
		}
	}
	// 未指定模型：不注入 --model，也不做 bash 包装
	argv = e.runArgv(spec, "pi", "/work", "", false, "")
	if argv[0] == "/bin/bash" || slices.Contains(argv, "--model") {
		t.Fatalf("无模型时不应包装/注入 --model: %v", argv)
	}
	if !slices.Equal(argv, []string{"pi", "--print", "--mode", "text"}) {
		t.Fatalf("无模型 argv 应为原始 pi 命令: %v", argv)
	}
}
