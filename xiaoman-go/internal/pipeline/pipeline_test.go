// pipeline_test.go：@ 前缀直连路由对 omp 与 @acp（默认 ACP agent 开关）的解析，
// 以及任务完成汇报「输出节选」的清洗回归。
package pipeline

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
	"xiaoman/internal/events"
	"xiaoman/internal/outputclean"
)

func TestResolvePrefixAgent(t *testing.T) {
	cases := []struct {
		name, defAgent, want string
	}{
		{"omp", "omp", "omp"},
		{"opencode", "omp", "opcnode"}, // 静态别名
		{"acp", "omp", "omp"},          // @acp → 默认 ACP agent=omp
		{"acp", "opencode", "opcnode"}, // 开关切到 opencode 后 @acp → opcnode
		{"codex", "omp", "codex"},
	}
	for _, c := range cases {
		p := &Pipeline{cfg: &config.Config{ACPDefaultAgent: c.defAgent}}
		if got := p.resolvePrefixAgent(c.name); got != c.want {
			t.Errorf("resolvePrefixAgent(%q) default=%q = %q，期望 %q",
				c.name, c.defAgent, got, c.want)
		}
	}
}

func TestPrefixReMatchesOmpAndAcp(t *testing.T) {
	for _, name := range []string{"omp", "acp", "opcnode", "opencode", "antigravity"} {
		m := prefixRe.FindStringSubmatch("@" + name + " 做个任务")
		if m == nil || m[1] != name {
			t.Errorf("@%s 未被 prefixRe 识别: %v", name, m)
		}
	}
}

// 回归：2026-11-21 21:00 job#94 与 2026-11-22 07:00 job#93 的 scheduled 消息
// 因包装头挡住 ^@ 锚定，落入调度员 LLM 判断后漏调 run_pi，任务声称已派发却
// 没有创建任何 run（无完成回报）。scheduled 消息里的 @agent 必须同样直连。
func TestDispatchPrefixMatchScheduledHeader(t *testing.T) {
	// 手动 @agent：消息开头直接命中
	m := dispatchPrefixMatch("@pi 做个任务")
	if m == nil || m[1] != "pi" || m[2] != "做个任务" {
		t.Fatalf("手动 @pi 应直连命中: %v", m)
	}
	// scheduled 包装头 + @pi payload：跳过头行后直连命中，payload 全文保留
	scheduled := "[定时任务「llmprice SOP 每晚执行」触发 | 来源: scheduled | job_id=94]\n" +
		"@pi 每日定时任务：请完整读取文件 /home/volsifly/AI-WORK-SPACE/llmprice/SOP.md\n" +
		"[session_key:llmprice-sop-daily]"
	m = dispatchPrefixMatch(scheduled)
	if m == nil || m[1] != "pi" {
		t.Fatalf("scheduled 包装头后的 @pi 应直连命中: %v", m)
	}
	if !strings.Contains(m[2], "llmprice/SOP.md") ||
		!strings.Contains(m[2], "[session_key:llmprice-sop-daily]") {
		t.Fatalf("直连任务文本应保留 payload 全文（含 session_key 标记）: %q", m[2])
	}
	// 无 @agent 的 scheduled 消息（自然语言指令，如 job#18）不直连，仍走调度员
	if m := dispatchPrefixMatch("[定时任务「月度AI账单报销归档提醒」触发 | 来源: scheduled | job_id=18]\n每月例行：提醒用户归档"); m != nil {
		t.Fatalf("无 @agent 的 scheduled 消息不应直连: %v", m)
	}
	// 普通用户消息不受影响
	if m := dispatchPrefixMatch("今天天气怎么样"); m != nil {
		t.Fatalf("普通消息不应命中 @前缀: %v", m)
	}
}

// noisyHookOutput 模拟 hook 回传的 ACP run 日志尾部（含协议噪音 + 正文 + 结论行）。
const noisyHookOutput = `[acp] prompt 已发送（chars=1176），开始执行…
[acp][tool] write（update @ /tmp/demo/out.md） [in_progress]
[acp][tool] shell（call @ /tmp/demo） [pending]
报表已生成：/tmp/demo/out.md，共 3 项额度异常。
[notify:item/commandExecution/terminalInteraction] {"item":{"id":"item_1"}}
{"jsonrpc":"2.0","method":"session/update","params":{}}

[acp] prompt 完成 stopReason=end_turn 耗时=19.3s usage: in=10704 out=788
[acp] ACP agent 进程已退出（stdout EOF）
NEED_CLARIFY=no
`

func TestComposeCompletionReportCleansExcerpt(t *testing.T) {
	cfg := &config.Config{ReplyOutputTailChars: 2500}
	payload := map[string]any{
		"agent": "omp", "label": "omp", "status": "done", "exit_code": 0,
		"duration_ms": 19300.0, "task": "生成日报",
		"output": noisyHookOutput, "output_tail": noisyHookOutput,
	}
	reply := composeCompletionReport(cfg, payload, false)
	for _, noise := range []string{"[acp][tool]", "[notify:", "jsonrpc", "session_info_update", "进程已退出"} {
		if strings.Contains(reply, noise) {
			t.Errorf("完成汇报的输出节选不应包含协议噪音 %q:\n%s", noise, reply)
		}
	}
	if !strings.Contains(reply, "报表已生成") || !strings.Contains(reply, "NEED_CLARIFY=no") {
		t.Errorf("完成汇报应保留正文与结论键值行:\n%s", reply)
	}
}

func TestPushExcerptCapsConfiguredBudget(t *testing.T) {
	long := strings.Repeat("正文行内容\n", 2000)
	if got := pushExcerpt("omp", long, 2500); len([]rune(got)) > outputclean.DefaultMaxChars+5 {
		t.Errorf("配置超长时应收敛到默认上限 %d，实际 %d",
			outputclean.DefaultMaxChars, len([]rune(got)))
	}
	if got := pushExcerpt("omp", long, 800); len([]rune(got)) > 805 {
		t.Errorf("配置较短时应尊重配置上限，实际 %d", len([]rune(got)))
	}
	if got := pushExcerpt("omp", "[acp][tool] shell（call） [pending]\n", 2500); got != "" {
		t.Errorf("纯噪音输出应得到空节选，got %q", got)
	}
}

func codeBuddyHookEvent(typ, name, source string) events.Event {
	return events.Event{
		Type: typ, Name: name, Channel: "codebuddy", Source: source,
		SessionID: "default", Content: "CodeBuddy 任务完成\n回复摘要：CLI 最终输出",
		Payload: map[string]any{
			"event_name": name, "channel": "codebuddy", "source": source,
			"content": "CLI 最终输出", "hook_event_name": "Stop",
		},
	}
}

// 双重播报根治：只过滤 CodeBuddy Stop 的完成通知，其他同类事件与 agent_hook
// 完成汇报必须保持原样。
func TestIsCodeBuddyStopCompletion(t *testing.T) {
	if !isCodeBuddyStopCompletion(codeBuddyHookEvent(events.TypeSystem, "CodeBuddy 任务完成", "codebuddy-hook")) {
		t.Fatal("CodeBuddy Stop 完成通知应被识别")
	}
	// source 只出现在 payload 里时也要识别（兼容事件顶层 source 缺失）。
	e := codeBuddyHookEvent(events.TypeSystem, "CodeBuddy 任务完成", "")
	e.Payload["source"] = "codebuddy-hook"
	if !isCodeBuddyStopCompletion(e) {
		t.Fatal("payload.source=codebuddy-hook 的完成通知应被识别")
	}
	negatives := []events.Event{
		codeBuddyHookEvent(events.TypeSystem, "CodeBuddy 请求权限", "codebuddy-hook"),
		codeBuddyHookEvent(events.TypeSystem, "CodeBuddy 任务中断/结束", "codebuddy-hook"),
		codeBuddyHookEvent(events.TypeTaskCompleted, "CodeBuddy 任务完成", "codebuddy-hook"),
		codeBuddyHookEvent(events.TypeSystem, "CodeBuddy 任务完成", "task_hook_runner"),
		codeBuddyHookEvent(events.TypeUserMessage, "CodeBuddy 任务完成", "codebuddy-hook"),
	}
	for _, e := range negatives {
		if isCodeBuddyStopCompletion(e) {
			t.Errorf("不应过滤事件 type=%s name=%s source=%s", e.Type, e.Name, e.Source)
		}
	}
}

// 端到端：完成通知不再落 assistant 消息（即不再推送到任何渠道），
// 其他系统事件仍照常播报。
func TestHandleExternalEventSkipsCodeBuddyCompletion(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "pipeline.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}
	p := &Pipeline{cfg: &config.Config{ExternalEventAgentMode: false}, database: database}

	p.HandleExternalEvent(context.Background(), codeBuddyHookEvent(events.TypeSystem,
		"CodeBuddy 任务完成", "codebuddy-hook"))
	if msgs, err := database.GetRecentMessages("default", 10); err != nil || len(msgs) != 0 {
		t.Fatalf("CodeBuddy 完成通知不应产生用户消息: msgs=%v err=%v", msgs, err)
	}

	other := codeBuddyHookEvent(events.TypeSystem, "其他系统事件", "codebuddy-hook")
	other.Name = "其他系统事件"
	other.Payload["event_name"] = "其他系统事件"
	p.HandleExternalEvent(context.Background(), other)
	if msgs, err := database.GetRecentMessages("default", 10); err != nil || len(msgs) != 1 {
		t.Fatalf("其他系统事件仍应照常播报一条: msgs=%v err=%v", msgs, err)
	}
}

func TestScheduledCompletionReport(t *testing.T) {
	cfg := &config.Config{ReplyOutputTailChars: 500}
	payload := map[string]any{"agent": "codex", "status": "done"}
	if reply := composeCompletionReport(cfg, payload, true); reply != "" {
		t.Fatalf("定时任务无有效输出时应静默，got %q", reply)
	}
	payload["output_tail"] = "已生成本周报告"
	if reply := composeCompletionReport(cfg, payload, true); !strings.Contains(reply, "已生成本周报告") {
		t.Fatalf("定时任务有实际结果时应汇报，got %q", reply)
	}
	delete(payload, "output_tail")
	payload["status"] = "failed"
	payload["error"] = "CLI 无法启动"
	if reply := composeCompletionReport(cfg, payload, true); !strings.Contains(reply, "CLI 无法启动") {
		t.Fatalf("定时任务失败时应汇报具体原因，got %q", reply)
	}
}
