// describe_test.go 事件描述（调度员输入）回归：任务完成输出节选清洗、
// 邮件批次事件透传批次文本。
package events

import (
	"strings"
	"testing"
)

func TestDescribeTaskCompletedCleansOutputTail(t *testing.T) {
	e := Event{
		Type:      TypeTaskCompleted,
		SessionID: "default",
		Payload: map[string]any{
			"task_id": "t1", "agent": "omp", "status": "done", "exit_code": 0,
			"duration_ms": 19300.0, "task": "生成日报",
			"output_tail": "[acp][tool] shell（call @ /tmp/demo） [pending]\n" +
				"[acp] ACP agent 进程已退出（stdout EOF）\n" +
				"报表已生成：/tmp/demo/out.md。\n" +
				"[notify:item/commandExecution/terminalInteraction] {\"item\":{\"id\":\"item_1\"}}\n" +
				"NEED_CLARIFY=no\n",
		},
	}
	d := e.Describe()
	for _, noise := range []string{"[acp][tool]", "[notify:", "进程已退出"} {
		if strings.Contains(d, noise) {
			t.Errorf("事件描述的输出节选不应包含协议噪音 %q:\n%s", noise, d)
		}
	}
	for _, want := range []string{"报表已生成", "NEED_CLARIFY=no"} {
		if !strings.Contains(d, want) {
			t.Errorf("事件描述应保留正文与结论键值行 %q:\n%s", want, d)
		}
	}
}

// TestDescribeEmailBatchPassesThroughContent 邮件批次事件（一轮多封聚合）：
// 描述直接透传投递方拼装好的批次文本，不再按单封邮件渲染。
func TestDescribeEmailBatchPassesThroughContent(t *testing.T) {
	content := "邮件批次（3 封）——账户 qq\n\n1) UID=11 | 发件人：a@b.com | 主题：x\n\n" +
		"请判断以上邮件中是否有需要通知用户的重要邮件，只汇报重要的；营销/订阅/构建通知类无需逐封展开。"
	e := Event{
		Type:      TypeEmail,
		SessionID: "default",
		Name:      "new_mail_batch",
		Channel:   "email",
		Content:   content,
		Payload:   map[string]any{"batch": true, "count": 3, "account": "qq"},
	}
	if d := e.Describe(); d != content {
		t.Errorf("批次邮件事件描述应原样透传批次文本:\n得到 %q\n期望 %q", d, content)
	}
}

// TestDescribeEmailBatchNestedPayload 经 /api/events 外部回调的批次事件：
// batch 标志嵌套在 payload.payload 下（服务端会这样包装），同样应透传批次文本。
func TestDescribeEmailBatchNestedPayload(t *testing.T) {
	content := "邮件批次（2 封）——账户 qq\n\n1) UID=9 | 发件人：a@b.com | 主题：hi\n\n" +
		"请判断以上邮件中是否有需要通知用户的重要邮件，只汇报重要的；营销/订阅/构建通知类无需逐封展开。"
	e := Event{
		Type:      TypeEmail,
		SessionID: "default",
		Channel:   "email",
		Content:   content,
		Payload: map[string]any{
			"event_name": "new_mail_batch",
			"payload":    map[string]any{"batch": true, "count": 2},
		},
	}
	if d := e.Describe(); d != content {
		t.Errorf("嵌套 payload 的批次事件应透传批次文本:\n得到 %q\n期望 %q", d, content)
	}
	// 普通单封邮件事件（无 batch 标志）不受影响，仍按单封格式渲染
	single := Event{Type: TypeEmail, Payload: map[string]any{
		"from": "a@b.com", "subject": "s", "date": "2026-11-18 21:00", "uid": 9, "body": "x",
	}}
	if d := single.Describe(); !strings.Contains(d, "发件人：a@b.com") {
		t.Errorf("单封邮件事件仍应按单封格式渲染:\n%s", d)
	}
}
