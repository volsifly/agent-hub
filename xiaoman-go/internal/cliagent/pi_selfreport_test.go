package cliagent

import "testing"

// pi 派发必须带齐「agent 侧主动上报」的 meta 字段与环境变量：
// pi 扩展（piext）据此在会话结束时把结果 POST 回小满 /api/events，
// 调度侧不再靠 hook-runner 读退出码拼完成事件。
func TestApplyAgentSelfReportMetaPi(t *testing.T) {
	meta := map[string]any{
		"env": map[string]any{"npm_config_prefix": "/tmp/np"},
	}
	applyAgentSelfReportMeta(meta, "pi", "http://127.0.0.1:8058/api/events", 12, "task-1",
		"sess-1", "Pi CLI", "做一个任务", "/r/12.log", "/r/12.exit.json",
		"abc-uuid", "zai-coding-cn/glm-5.3-flash", true)

	if meta["report_mode"] != "agent_self_report" {
		t.Fatalf("report_mode=%v，期望 agent_self_report", meta["report_mode"])
	}
	if meta["result_path"] != "/r/12.agent-result.json" {
		t.Fatalf("result_path=%v，期望 /r/12.agent-result.json", meta["result_path"])
	}
	env, ok := meta["env"].(map[string]any)
	if !ok {
		t.Fatalf("env 缺失: %v", meta["env"])
	}
	if env["XIAOMAN_AGENT"] != "pi" {
		t.Fatalf("XIAOMAN_AGENT=%v，期望 \"pi\"", env["XIAOMAN_AGENT"])
	}
	// run_id 必须是十进制数字字符串（扩展 Number() 后作为数值回传 payload.run_id）
	if env["XIAOMAN_RUN_ID"] != "12" {
		t.Fatalf("XIAOMAN_RUN_ID=%v，期望 \"12\"", env["XIAOMAN_RUN_ID"])
	}
	if env["XIAOMAN_HOOK_URL"] != "http://127.0.0.1:8058/api/events" {
		t.Fatalf("XIAOMAN_HOOK_URL=%v", env["XIAOMAN_HOOK_URL"])
	}
	if env["XIAOMAN_TASK_ID"] != "task-1" || env["XIAOMAN_SESSION_ID"] != "sess-1" {
		t.Fatalf("task/session 上下文缺失: %v", env)
	}
	if env["XIAOMAN_RESULT_PATH"] != "/r/12.agent-result.json" {
		t.Fatalf("XIAOMAN_RESULT_PATH=%v", env["XIAOMAN_RESULT_PATH"])
	}
	if env["XIAOMAN_SESSION_REUSED"] != "1" {
		t.Fatalf("XIAOMAN_SESSION_REUSED=%v，期望 \"1\"", env["XIAOMAN_SESSION_REUSED"])
	}
	if env["XIAOMAN_CLI_SESSION_ID"] != "abc-uuid" {
		t.Fatalf("XIAOMAN_CLI_SESSION_ID=%v", env["XIAOMAN_CLI_SESSION_ID"])
	}
	if env["XIAOMAN_MODEL"] != "zai-coding-cn/glm-5.3-flash" {
		t.Fatalf("XIAOMAN_MODEL=%v", env["XIAOMAN_MODEL"])
	}
	// 既有 env（npm prefix）保留
	if env["npm_config_prefix"] != "/tmp/np" {
		t.Fatalf("npm_config_prefix=%v，期望保留 /tmp/np", env["npm_config_prefix"])
	}
}

// 可选字段缺省时不写空值：无 model / 无 cli_session_id 时不注入对应 env。
func TestApplyAgentSelfReportMetaOmitsEmptyOptionals(t *testing.T) {
	meta := map[string]any{}
	applyAgentSelfReportMeta(meta, "omp", "http://h/api/events", 3, "", "s", "OMP",
		"t", "/r/3.log", "/r/3.exit.json", "", "", false)
	env := meta["env"].(map[string]any)
	if _, ok := env["XIAOMAN_CLI_SESSION_ID"]; ok {
		t.Fatal("无 cli_session_id 时不应注入 XIAOMAN_CLI_SESSION_ID")
	}
	if _, ok := env["XIAOMAN_MODEL"]; ok {
		t.Fatal("无 model 时不应注入 XIAOMAN_MODEL")
	}
	if env["XIAOMAN_SESSION_REUSED"] != "0" {
		t.Fatalf("XIAOMAN_SESSION_REUSED=%v，期望 \"0\"", env["XIAOMAN_SESSION_REUSED"])
	}
	if meta["result_path"] != "/r/3.agent-result.json" {
		t.Fatalf("result_path=%v", meta["result_path"])
	}
}
