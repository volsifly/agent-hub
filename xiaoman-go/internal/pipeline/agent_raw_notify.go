// agent_raw_notify.go agent 消息通知的识别与原始内容提取。
//
// 职责：对「agent 消息通知」类事件（task_completed 完成钩子 + 外部 agent hook
// 推来的 system 事件），在保留小满调度员完整内部处理（读取/整理/判断/更新台账
// 与记事本/挂附件/静默门控）的前提下，将对外推送给用户看的正文替换为 agent
// 自身上报的原始内容，不再使用小满二次总结的文本。
//
// 普通用户消息、邮件、非 agent 外部系统事件（如评论巡检、手机同步、CI 部署等）
// 均不受影响。
package pipeline

import (
	"encoding/json"
	"fmt"
	"strings"

	"xiaoman/internal/config"
	"xiaoman/internal/events"
)

// knownAgentChannels 外部 agent hook 事件常用的渠道名（小写）。
var knownAgentChannels = map[string]bool{
	"codex":       true,
	"antigravity": true,
	"agy":         true,
	"codebuddy":   true,
	"claude":      true,
	"claude-code": true,
	"zcode":       true,
	"opencode":    true,
	"opcnode":     true,
	"omp":         true,
	"pi":          true,
	"agent_hook":  true,
}

// knownAgentSources 外部 agent hook / 插件常用的来源标识（小写）。
var knownAgentSources = map[string]bool{
	"codex-hook":            true,
	"antigravity-stop-hook": true,
	"codebuddy-hook":        true,
	"zcode-hook":            true,
	"opencode-plugin":       true,
	"opencode-shell-hooks":  true,
	"pi_extension":          true,
	"acp_adapter":           true,
	"task_hook_runner":      true,
}

func isKnownAgentName(cfg *config.Config, name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return false
	}
	if knownAgentChannels[n] {
		return true
	}
	if cfg != nil {
		if _, ok := cfg.AgentSpecs()[n]; ok {
			return true
		}
	}
	return false
}

// isAgentNotificationExternalEvent 判断一条 system 外部事件是否属于「agent 消息通知」
// （如本机 codex-hook / antigravity-stop-hook / zcode-hook / codebuddy-hook / claude-code 等）。
// 非 agent 外部事件（hongling.comment.watch、android_phone、ci 等）返回 false。
func isAgentNotificationExternalEvent(cfg *config.Config, e events.Event) bool {
	if e.Type != events.TypeSystem {
		return false
	}
	ch := strings.ToLower(strings.TrimSpace(e.Channel))
	if ch == "" {
		ch = strings.ToLower(strings.TrimSpace(strAny(e.Payload, "channel")))
	}
	if isKnownAgentName(cfg, ch) {
		return true
	}
	src := strings.ToLower(strings.TrimSpace(e.Source))
	if src == "" {
		src = strings.ToLower(strings.TrimSpace(strAny(e.Payload, "source")))
	}
	if knownAgentSources[src] {
		return true
	}
	// payload 显式携带已知 agent 名（且非通用业务渠道）
	for _, key := range []string{"agent", "hook_agent"} {
		if isKnownAgentName(cfg, strAny(e.Payload, key)) {
			return true
		}
	}
	if inner, ok := e.Payload["payload"].(map[string]any); ok {
		for _, key := range []string{"agent", "hook_agent"} {
			if isKnownAgentName(cfg, strAny(inner, key)) {
				return true
			}
		}
	}
	return false
}

// agentNotificationTag 提取简洁的 agent 标识，用于播报头行【<tag>】及落库 producer。
func agentNotificationTag(e events.Event) string {
	candidates := []string{
		strAny(e.Payload, "agent"),
		strAny(e.Payload, "hook_agent"),
	}
	if inner, ok := e.Payload["payload"].(map[string]any); ok {
		candidates = append(candidates, strAny(inner, "agent"), strAny(inner, "hook_agent"))
	}
	ch := strings.TrimSpace(e.Channel)
	if ch == "" {
		ch = strings.TrimSpace(strAny(e.Payload, "channel"))
	}
	if ch != "" && !strings.EqualFold(ch, "agent_hook") && !strings.EqualFold(ch, "api") {
		candidates = append(candidates, ch)
	}
	candidates = append(candidates, strAny(e.Payload, "label"), e.Source, strAny(e.Payload, "source"))
	for _, cand := range candidates {
		c := strings.TrimSpace(cand)
		if c != "" {
			return c
		}
	}
	return "agent"
}

// composeRawCompletionNotification 构造 task_completed 事件的对外直出原文通知。
// 优先取 payload.output / payload.output_tail（剥离 ACP/Codex 协议行，保留完整正文与排版）；
// 无正文时回退 error / content。定时任务正常完成且无任何有效输出与错误时返回空串（保持静默）。
func composeRawCompletionNotification(e events.Event, scheduled bool) (string, string) {
	p := e.Payload
	status := strings.TrimSpace(strAny(p, "status"))
	errMsg := strings.TrimSpace(strAny(p, "error"))
	tag := agentNotificationTag(e)

	rawOut := strAny(p, "output")
	if strings.TrimSpace(rawOut) == "" {
		rawOut = strAny(p, "output_tail")
	}
	body := extractAgentRawOutput(rawOut)
	if scheduled && status == "done" && body == "" && errMsg == "" {
		return "", ""
	}
	if body == "" {
		if errMsg != "" {
			body = errMsg
		} else if c := strings.TrimSpace(strAny(p, "content")); c != "" {
			body = c
		} else if c := strings.TrimSpace(e.Content); c != "" {
			body = c
		}
	}
	if body == "" {
		if status != "" {
			body = fmt.Sprintf("任务已结束（status=%s）", status)
		} else {
			return "", ""
		}
	}
	// 非成功态且存在额外错误信息时，确保错误原因不被遗漏。
	if status != "" && status != "done" && errMsg != "" && !strings.Contains(body, errMsg) {
		body = body + "\n\n错误：" + errMsg
	}

	header := "【" + tag + "】"
	if status != "" && status != "done" {
		header = fmt.Sprintf("【%s | %s】", tag, status)
	}
	producer := tag
	if producer == "" {
		producer = "dispatcher"
	}
	return header + "\n" + body, producer
}

// composeRawExternalAgentNotification 构造外部 agent hook（TypeSystem）事件的对外直出原文通知。
// 直接保留事件原始 content 全文与换行排版，不经小满总结，不做 200 字单行截断。
func composeRawExternalAgentNotification(e events.Event) (string, string) {
	body := strings.TrimSpace(strAny(e.Payload, "content"))
	if body == "" {
		body = strings.TrimSpace(e.Content)
	}
	if body == "" {
		body = strings.TrimSpace(e.Name)
	}
	if body == "" {
		body = strings.TrimSpace(strAny(e.Payload, "event_name"))
	}
	if body == "" {
		return "", ""
	}
	tag := agentNotificationTag(e)
	producer := tag
	if producer == "" {
		producer = "event"
	}
	return "【" + tag + "】\n" + body, producer
}

// extractAgentRawOutput 从 task_completed 的原始输出中提取 agent 自身消息正文：
//  1. Codex app-server 日志含 `[item:agentMessage started]` 标记时，提取其中的
//     agentMessage 原文块，避免夹带前序命令日志与后序协议通知；
//  2. 其余日志剥离 ACP/Codex 适配器协议噪音行（`[acp...]` 非诊断行、`session_id=`、
//     `[item:...]`、`[notify:...]`、`[turn] `、`[plan] `、纯 JSON-RPC 协议行），
//     保留原始 Markdown 排版与段落空行，不做字数二次截断。
func extractAgentRawOutput(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	if msgs := extractCodexAgentMessages(raw); msgs != "" {
		return msgs
	}
	return stripProtocolNoisePreserveLayout(raw)
}

const (
	codexAgentMsgStart = "[item:agentMessage started]"
	codexAgentMsgEnd   = "[item:agentMessage completed]"
)

// extractCodexAgentMessages 提取 codex app-server 日志里的 agentMessage 原文段落。
func extractCodexAgentMessages(raw string) string {
	if !strings.Contains(raw, codexAgentMsgStart) {
		return ""
	}
	var segments []string
	rest := raw
	for {
		idx := strings.Index(rest, codexAgentMsgStart)
		if idx < 0 {
			break
		}
		rest = rest[idx+len(codexAgentMsgStart):]
		var seg string
		if endIdx := strings.Index(rest, codexAgentMsgEnd); endIdx >= 0 {
			seg = rest[:endIdx]
			rest = rest[endIdx+len(codexAgentMsgEnd):]
		} else {
			// 日志在完成标记前被截断：截取到下一条协议行或末尾
			seg = cutBeforeNextProtocolMarker(rest)
			rest = ""
		}
		if s := strings.TrimSpace(seg); s != "" {
			segments = append(segments, s)
		}
	}
	return strings.TrimSpace(strings.Join(segments, "\n\n"))
}

func cutBeforeNextProtocolMarker(s string) string {
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "[item:") || strings.HasPrefix(t, "[notify:") ||
			strings.HasPrefix(t, "[turn] ") {
			break
		}
		out = append(out, strings.TrimRight(line, "\r"))
	}
	return strings.Join(out, "\n")
}

// stripProtocolNoisePreserveLayout 剥离协议/适配器噪音行，同时保留正文原本的段落空行。
func stripProtocolNoisePreserveLayout(raw string) string {
	lines := strings.Split(raw, "\n")
	kept := make([]string, 0, len(lines))
	blankRun := 0
	for _, line := range lines {
		line = strings.TrimRight(line, "\r")
		t := strings.TrimSpace(line)
		if t == "" {
			// 保留段落间单空行，不保留开头或连续多余空行
			if len(kept) > 0 && blankRun == 0 {
				kept = append(kept, "")
				blankRun++
			}
			continue
		}
		if isAdapterNoiseLine(t) {
			continue
		}
		blankRun = 0
		kept = append(kept, line)
	}
	for len(kept) > 0 && strings.TrimSpace(kept[len(kept)-1]) == "" {
		kept = kept[:len(kept)-1]
	}
	return strings.TrimSpace(strings.Join(kept, "\n"))
}

func isAdapterNoiseLine(t string) bool {
	if strings.HasPrefix(t, "session_id=") {
		return true
	}
	if strings.HasPrefix(t, "[item:") || strings.HasPrefix(t, "[notify:") ||
		strings.HasPrefix(t, "[turn] ") || strings.HasPrefix(t, "[plan] ") ||
		strings.HasPrefix(t, "[codex-appserver] thread=") {
		return true
	}
	if strings.HasPrefix(t, "[acp") {
		return !isACPDiagnosticLine(t)
	}
	return isProtocolJSONLine(t)
}

func isACPDiagnosticLine(t string) bool {
	lower := strings.ToLower(t)
	for _, marker := range []string{"❌", "warning", "提示", "失败", "错误", "超时", "refused", "fail"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

var adapterProtocolJSONKeys = []string{
	`"jsonrpc"`, `"method"`, `"params"`, `"notification"`, `"sessionId"`,
	`"session_id"`, `"thread_id"`, `"call_id"`, `"item_id"`, `"turn_id"`,
	`"sessionUpdate"`,
}

func isProtocolJSONLine(t string) bool {
	if !strings.HasPrefix(t, "{") || !strings.HasSuffix(t, "}") {
		return false
	}
	var v map[string]any
	if json.Unmarshal([]byte(t), &v) != nil {
		return false
	}
	for _, k := range adapterProtocolJSONKeys {
		if strings.Contains(t, k) {
			return true
		}
	}
	return false
}
