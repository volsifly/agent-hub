// summary_refresh_test.go 摘要抽取与目录浏览的单元测试（用真实 ACP 日志形态回归）。
package server

import (
	"strings"
	"testing"
)

// acpLikeLog 模拟真实 omp ACP run 日志：标记行穿插，最终回复在末尾，
// 之后还有 session_info_update 通知与完成统计。
const acpLikeLog = `[acp] 启动 ACP agent: [omp acp] cwd=/home/volsifly/work/quota_watch
[acp] initialize ok protocol=1 agent=omp loadSession=true
[acp] session new ok: 01a1da59-af1b-7674-99c6-5065ab2a6852
session_id=01a1da59-af1b-7674-99c6-5065ab2a6852
[acp] prompt 已发送（chars=1176），开始执行…


[acp][update] session_info_update
[acp][tool] 读取脚本要点（call @ /home/volsifly/work/quota_watch/check_quota.py） [pending]
[acp][tool] call_63ba00dd521047c098b9e1d4（update） [completed]
该工作区 quota_watch 是一个只读额度监控工具：核心脚本 check_quota.py 通过无鉴权接口查询额度面板，解析 GLM 与 Codex 两个 5 小时窗口的已用百分比及重置时间，缓存状态到本地，支持 dry-run 与文件锁防并发，建议 30 分钟 crontab 轮询。REPORT.md 记录了接口探测结果与字段语义。非 git 仓库。
[acp][update] session_info_update


[acp] prompt 完成 stopReason=end_turn 耗时=19.3s usage: cache=16192 in=10704 out=788 thinking_chars=1528
[acp] ACP agent 进程已退出（stdout EOF）

[acp] 请求模型：zhipu-coding-plan/glm-5.3-flash
[acp] 实际生效模型：zhipu-coding-plan/glm-5.3-flash
`

func TestExtractSummaryTextTakesFinalParagraph(t *testing.T) {
	got := extractSummaryText(acpLikeLog)
	want := "该工作区 quota_watch 是一个只读额度监控工具"
	if !strings.HasPrefix(got, want) {
		t.Fatalf("抽取结果应以最终回复开头，got: %.80q", got)
	}
	if strings.Contains(got, "请求模型") || strings.Contains(got, "session_info_update") {
		t.Fatalf("不应包含标记行内容: %q", got)
	}
	if !strings.HasSuffix(got, "非 git 仓库。") {
		t.Fatalf("最终回复应完整保留到结尾，got tail: %.80q", got)
	}
}

func TestExtractSummaryTextEmpty(t *testing.T) {
	if got := extractSummaryText(""); got != "" {
		t.Fatalf("空输入应返回空串，got %q", got)
	}
	if got := extractSummaryText("[acp] prompt 完成 stopReason=end_turn"); got != "" {
		t.Fatalf("无正文应返回空串，got %q", got)
	}
}

func TestExtractSummaryTextShortBlockFallsBackToTail(t *testing.T) {
	// 最终回复被空行切成多个短段时，退回剔标记后的全文尾部
	log := "session_id=abc\n第一段\n\n第二段\n\n[acp] prompt 完成 x"
	got := extractSummaryText(log)
	if !strings.HasSuffix(got, "第二段") {
		t.Fatalf("兜底应保留到正文结尾，got %q", got)
	}
}

func TestIsGitRepoTop(t *testing.T) {
	if isGitRepoTop(t.TempDir()) {
		t.Fatalf("空目录不应识别为 git 仓库")
	}
}
