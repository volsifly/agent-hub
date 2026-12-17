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
	"xiaoman/internal/dispatcher"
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

func newTestPipeline(t *testing.T, llmEnabled bool, fn func(context.Context, dispatcher.HandleRequest) (dispatcher.Reply, error)) (*Pipeline, *db.DB) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "pipeline.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		ExternalEventAgentMode:    true,
		ExternalEventSummaryChars: 200,
		ReplyOutputTailChars:      2500,
	}
	if llmEnabled {
		cfg.LLMAPIKey = "test-key"
		cfg.LLMModel = "test-model"
	}
	return &Pipeline{cfg: cfg, database: database, dispatchHandle: fn}, database
}

// 核心回归：task_completed 事件仍调用调度员做内部读取/整理/判断，
// 但对外推送的正文直接输出 agent 原始消息，不再用小满二次总结。
func TestHandleEventTaskCompletedOutputsRawAgentMessage(t *testing.T) {
	rawMsg := "已完成功能改造。\n\n## 改动清单\n- 新增接口校验\n- 全量单测通过"
	var dispCalled int
	var dispSaw string
	p, database := newTestPipeline(t, true, func(_ context.Context, req dispatcher.HandleRequest) (dispatcher.Reply, error) {
		dispCalled++
		dispSaw = req.UserText
		return dispatcher.Reply{Text: "这是小满二次总结的一段话，不应该对外推送"}, nil
	})

	evt := events.Event{
		Type:      events.TypeTaskCompleted,
		SessionID: "default",
		Name:      "agent_completed",
		Channel:   "agent_hook",
		Source:    "task_hook_runner",
		Content:   "CodeBuddy 任务结束：status=done exit_code=0 run_id=101",
		Payload: map[string]any{
			"agent":       "codebuddy",
			"label":       "CodeBuddy",
			"status":      "done",
			"exit_code":   0,
			"duration_ms": 12000.0,
			"task":        "实现接口校验",
			"output":      rawMsg,
			"output_tail": rawMsg,
		},
	}
	p.HandleEvent(context.Background(), evt)

	if dispCalled != 1 {
		t.Fatalf("调度员内部处理必须照常被调用 1 次，实际 %d 次", dispCalled)
	}
	if !strings.Contains(dispSaw, "实现接口校验") {
		t.Fatalf("调度员输入应包含任务描述与事件信息，实际: %q", dispSaw)
	}
	msgs, err := database.GetRecentMessages("default", 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("期望落库 1 条对外播报消息，msgs=%v err=%v", msgs, err)
	}
	got := msgs[0].Content
	if strings.Contains(got, "小满二次总结") {
		t.Fatalf("对外播报不应输出小满二次总结:\n%s", got)
	}
	want := "【codebuddy】\n" + rawMsg
	if got != want {
		t.Fatalf("对外播报应完整保留 agent 原始消息与排版:\nwant:\n%s\ngot:\n%s", want, got)
	}
	if msgs[0].AgentName == nil || *msgs[0].AgentName != "codebuddy" {
		t.Fatalf("落库 producer 应为 codebuddy，实际 %v", msgs[0].AgentName)
	}
}

// Codex app-server 日志：精确提取 [item:agentMessage started]...[item:agentMessage completed]
// 之间的原始消息正文，不夹带命令输出与 [notify:] 协议尾。
func TestExtractAgentRawOutputCodexAppServer(t *testing.T) {
	codexLog := `ok  	xiaoman/internal/pipeline	0.01s
[item:commandExecution completed]
[notify:account/rateLimits/updated] {"rateLimits":{}}
[item:agentMessage started]
已完成二进制重建。

- ` + "`go build ./...`" + ` 通过
- ` + "`go vet ./...`" + ` 通过
[item:agentMessage completed]
[notify:thread/status/changed] {"status":{"type":"idle"}}
[turn] completed（12.3s）
`
	got := extractAgentRawOutput(codexLog)
	want := "已完成二进制重建。\n\n- `go build ./...` 通过\n- `go vet ./...` 通过"
	if got != want {
		t.Fatalf("Codex agentMessage 提取不符:\nwant:\n%s\ngot:\n%s", want, got)
	}
}

// ACP 日志（antigravity / opcnode / omp）：剥离 [acp] / session_id= / JSON-RPC 协议行，
// 原样保留助手 Markdown 段落与空行。
func TestExtractAgentRawOutputACPStripsProtocolPreservesLayout(t *testing.T) {
	acpLog := `[acp] 启动 ACP agent: [agy acp] cwd=/tmp
session_id=17cceeff-e222-49d4-87bc-5e84c56bc6f2
[acp][tool] File a.go（call） [in_progress]
[acp][tool] File a.go（update） [completed]
第一段正文结论。

### 详细说明
- 条目 A
- 条目 B
{"jsonrpc":"2.0","method":"session/update","params":{}}
[acp] prompt 完成 stopReason=end_turn 耗时=8.2s
[acp] ACP agent 进程已退出（stdout EOF）
`
	got := extractAgentRawOutput(acpLog)
	want := "第一段正文结论。\n\n### 详细说明\n- 条目 A\n- 条目 B"
	if got != want {
		t.Fatalf("ACP 正文提取不符:\nwant:\n%s\ngot:\n%s", want, got)
	}
}

// 静默门控保持：小满判定 [静默] 时（如无产出的定时任务完成钩子），不对外推送。
func TestHandleEventTaskCompletedRespectsSilent(t *testing.T) {
	p, database := newTestPipeline(t, true, func(_ context.Context, _ dispatcher.HandleRequest) (dispatcher.Reply, error) {
		return dispatcher.Reply{Text: "[静默] 今日无日程变化"}, nil
	})
	evt := events.Event{
		Type:      events.TypeTaskCompleted,
		SessionID: "default",
		Channel:   "agent_hook",
		Payload: map[string]any{
			"agent": "codebuddy", "status": "done", "output": "今天没有日程安排",
		},
	}
	p.HandleEvent(context.Background(), evt)
	if msgs, err := database.GetRecentMessages("default", 10); err != nil || len(msgs) != 0 {
		t.Fatalf("调度员判定 [静默] 时不应推送，msgs=%v err=%v", msgs, err)
	}
}

// 失败且无输出时：兜底展示错误原因，不静默丢弃。
func TestComposeRawCompletionNotificationFailedFallback(t *testing.T) {
	evt := events.Event{
		Type:    events.TypeTaskCompleted,
		Channel: "agent_hook",
		Payload: map[string]any{
			"agent": "antigravity", "status": "failed", "error": "认证过期",
		},
	}
	text, producer := composeRawCompletionNotification(evt, false)
	if producer != "antigravity" {
		t.Fatalf("producer 期望 antigravity，实际 %q", producer)
	}
	if !strings.Contains(text, "【antigravity | failed】") || !strings.Contains(text, "认证过期") {
		t.Fatalf("失败兜底应带状态头与错误原因，got:\n%s", text)
	}
}

// 外部 agent hook 通知（codex-hook / antigravity-stop-hook 等 TypeSystem 事件）：
// 调度员照常内部处理，但对外直接输出原始 content 全文（保留排版、不截断、不用小满总结）。
func TestHandleExternalEventAgentHookOutputsRawContent(t *testing.T) {
	rawContent := "状态: 正常完成\n工作目录: /home/volsifly/work/hongling\n\n【Agent 回复】\n" +
		strings.Repeat("这是一段超过200字的完整原始回复内容。", 15)
	var dispCalled int
	p, database := newTestPipeline(t, true, func(_ context.Context, _ dispatcher.HandleRequest) (dispatcher.Reply, error) {
		dispCalled++
		return dispatcher.Reply{Text: "小满自己改写的一句简短总结"}, nil
	})

	evt := events.Event{
		Type:      events.TypeSystem,
		SessionID: "default",
		Name:      "Antigravity 任务完成",
		Channel:   "antigravity",
		Source:    "antigravity-stop-hook",
		Content:   rawContent,
		Payload: map[string]any{
			"event_name": "Antigravity 任务完成",
			"channel":    "antigravity",
			"source":     "antigravity-stop-hook",
			"content":    rawContent,
		},
	}
	p.HandleExternalEvent(context.Background(), evt)

	if dispCalled != 1 {
		t.Fatalf("外部 agent 通知仍应调用调度员内部处理 1 次，实际 %d 次", dispCalled)
	}
	msgs, err := database.GetRecentMessages("default", 10)
	if err != nil || len(msgs) != 1 {
		t.Fatalf("期望落库 1 条消息，msgs=%v err=%v", msgs, err)
	}
	want := "【antigravity】\n" + rawContent
	if msgs[0].Content != want {
		t.Fatalf("外部 agent 通知应直出完整原文:\nwant len=%d\ngot len=%d\ngot=%s",
			len(want), len(msgs[0].Content), msgs[0].Content)
	}
}

// 非 agent 外部系统事件（如评论巡检、手机同步、CI）与邮件事件不受影响，继续输出小满回复。
func TestNonAgentEventsKeepDispatcherReply(t *testing.T) {
	p, database := newTestPipeline(t, true, func(_ context.Context, _ dispatcher.HandleRequest) (dispatcher.Reply, error) {
		return dispatcher.Reply{Text: "小满正常整理的业务回复"}, nil
	})

	nonAgentSys := events.Event{
		Type:      events.TypeSystem,
		SessionID: "default",
		Name:      "hongling.comment.watch",
		Channel:   "hongling_comment_watch",
		Source:    "hongling_comment_watch",
		Content:   "原始评论 JSON",
		Payload: map[string]any{
			"event_name": "hongling.comment.watch",
			"channel":    "hongling_comment_watch",
			"source":     "hongling_comment_watch",
			"content":    "原始评论 JSON",
		},
	}
	p.HandleEvent(context.Background(), nonAgentSys)

	emailEvt := events.Event{
		Type:      events.TypeEmail,
		SessionID: "default",
		Name:      "new_mail_batch",
		Channel:   "email",
		Source:    "imap_poll",
		Content:   "原始邮件批次内容",
		Payload: map[string]any{
			"batch": true, "source": "imap_poll",
		},
	}
	p.HandleEvent(context.Background(), emailEvt)

	msgs, err := database.GetRecentMessages("default", 10)
	if err != nil || len(msgs) != 2 {
		t.Fatalf("期望 2 条消息，msgs=%v err=%v", msgs, err)
	}
	for i, m := range msgs {
		if m.Content != "小满正常整理的业务回复" {
			t.Errorf("第 %d 条非 agent 事件应保持小满回复，实际 %q", i, m.Content)
		}
	}
}
