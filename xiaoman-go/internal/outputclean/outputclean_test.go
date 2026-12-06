// outputclean_test.go 推送节选清洗规则回归（用真实 ACP / codex 日志形态）。
package outputclean

import (
	"strings"
	"testing"
)

// noisyACPLog 模拟真实 omp/opcnode run 日志尾部：适配器标记行、工具调用状态行、
// codex 协议行、纯 JSON 协议行穿插在助手正文与结论键值行之间。
const noisyACPLog = `[acp] 启动 ACP agent: [omp acp] cwd=/home/volsifly/work/demo
[acp] initialize ok protocol=1 agent=omp loadSession=true
[acp] session new ok: 01a1da59-af1b-7674-99c6-5065ab2a6852
session_id=01a1da59-af1b-7674-99c6-5065ab2a6852
[acp] prompt 已发送（chars=1176），开始执行…

[acp][update] session_info_update
[acp][tool] 读取脚本要点（call @ /home/volsifly/work/demo/check.py） [pending]
[acp][tool] call_63ba00dd521047c098b9e1d4（update） [completed]
[acp][tool] write（update @ /home/volsifly/AI-WORK-SPACE/agent-hub/data/skills/hongling-bill-upload.md） [in_progress]
[acp][tool] call-afa37528-4eef-4a07-86c9-6abc1423b3a1（update @ /home/volsifly/AI-WORK-SPACE/daily-report） [completed]
[acp][tool] shell（call @ /home/volsifly/AI-WORK-SPACE/daily-report） [pending]
已阅读工作区脚本并完成报表生成：check.py 负责额度探测，report.py 汇总输出。
[notify:item/commandExecution/terminalInteraction] {"params":{"item":{"id":"item_1","type":"commandExecution"}}}
[item:reasoning started]
{"jsonrpc":"2.0","method":"session/update","params":{"update":{"sessionUpdate":"tool_call"}}}

[acp] prompt 完成 stopReason=end_turn 耗时=19.3s usage: cache=16192 in=10704 out=788 thinking_chars=1528
[acp] ACP agent 进程已退出（stdout EOF）

[acp] 请求模型：zhipu-coding-plan/glm-5.3-flash
[acp] 实际生效模型：zhipu-coding-plan/glm-5.3-flash
CHANGED_FILES=check.py,report.py
BUILD=pass
TEST=pass
NEED_CLARIFY=no
`

func TestCleanDropsProtocolNoiseKeepsTextAndKeyValues(t *testing.T) {
	got := Clean("omp", noisyACPLog, DefaultMaxChars)
	for _, noise := range []string{
		"[acp", "session_id=", "[notify:", "[item:", "jsonrpc", "session_info_update",
		"请求模型", "实际生效模型", "prompt 完成", "进程已退出",
	} {
		if strings.Contains(got, noise) {
			t.Errorf("清洗后不应包含噪音 %q，got:\n%s", noise, got)
		}
	}
	for _, want := range []string{
		"已阅读工作区脚本并完成报表生成", "CHANGED_FILES=check.py,report.py",
		"BUILD=pass", "TEST=pass", "NEED_CLARIFY=no",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("清洗后应保留 %q，got:\n%s", want, got)
		}
	}
	if !strings.HasSuffix(got, "NEED_CLARIFY=no") {
		t.Errorf("节选应以结论键值行收尾，got tail: %q", got)
	}
	if strings.Contains(got, "\n\n") {
		t.Errorf("清洗后不应残留空行，got:\n%s", got)
	}
}

func TestCleanKeepsACPErrorDiagnostics(t *testing.T) {
	const failLog = `[acp] 启动 ACP agent: [omp acp] cwd=/tmp/demo
[acp] prompt 已发送（chars=10），开始执行…
[acp][tool] shell（call @ /tmp/demo） [pending]
[acp] ❌ ACP session/prompt 出错 code=-32000 message=auth required
[acp] 提示：agent 侧需要认证，请先在终端执行 omp login 后重试
[acp] ACP agent 进程已退出（stdout EOF）
`
	got := Clean("omp", failLog, DefaultMaxChars)
	if !strings.Contains(got, "❌") || !strings.Contains(got, "omp login") {
		t.Errorf("失败原因/认证提示应保留，got:\n%s", got)
	}
	if strings.Contains(got, "[acp][tool]") || strings.Contains(got, "启动 ACP agent") ||
		strings.Contains(got, "进程已退出") {
		t.Errorf("非诊断类标记行应剔除，got:\n%s", got)
	}
}

func TestCleanTakesTailAfterCleaningWithinBudget(t *testing.T) {
	var b strings.Builder
	b.WriteString(strings.Repeat("正常正文行内容\n", 500)) // 远超预算的正文
	b.WriteString("[acp][tool] shell（call @ /tmp） [pending]\n")
	b.WriteString("NEED_CLARIFY=no\n")
	got := Clean("opcnode", b.String(), 200)
	if len([]rune(got)) > 205 {
		t.Errorf("节选应控制在预算附近（≤205 rune），实际 %d", len([]rune(got)))
	}
	if !strings.HasPrefix(got, "…") {
		t.Errorf("发生截断时应带省略前缀，got: %q", got)
	}
	if !strings.HasSuffix(got, "NEED_CLARIFY=no") {
		t.Errorf("清洗后从尾部截取，结论行必须保留，got: %q", got)
	}
	if strings.Contains(got, "[acp][tool]") {
		t.Errorf("预算外的噪音行不应出现，got: %q", got)
	}
}

func TestCleanNonACPAgentAlsoCleaned(t *testing.T) {
	const codexLog = `session id: 0192abcd-1234
[item:reasoning started]
[notify:item/commandExecution/terminalInteraction] {"item":{"id":"item_1"}}
正在执行：ls -la
total 0
[notify:turn/completed] {"usage":{"input_tokens":10}}
任务完成，退出码 0。
`
	got := Clean("codex", codexLog, DefaultMaxChars)
	for _, noise := range []string{"[notify:", "[item:"} {
		if strings.Contains(got, noise) {
			t.Errorf("codex 协议行应剔除 %q，got:\n%s", noise, got)
		}
	}
	for _, want := range []string{"正在执行：ls -la", "任务完成，退出码 0。"} {
		if !strings.Contains(got, want) {
			t.Errorf("正文应保留 %q，got:\n%s", want, got)
		}
	}
}

func TestCleanKeepsPlainJSONResult(t *testing.T) {
	got := Clean("codex", "执行完成\n{\"ok\":true,\"count\":3}\n", DefaultMaxChars)
	if !strings.Contains(got, `{"ok":true,"count":3}`) {
		t.Errorf("非协议 JSON 结果应原样保留，got: %q", got)
	}
}

func TestCleanEmpty(t *testing.T) {
	if got := Clean("omp", "", DefaultMaxChars); got != "" {
		t.Errorf("空输入应返回空串，got %q", got)
	}
	if got := Clean("omp", "[acp][tool] shell（call） [pending]\n\n", DefaultMaxChars); got != "" {
		t.Errorf("纯噪音输入应返回空串，got %q", got)
	}
}
