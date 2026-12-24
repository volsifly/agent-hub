// Package outputclean 任务输出的「推送节选」清洗器。
//
// ACP 类 agent（opcnode / omp，经 ACP 协议接入）的 run 日志里，助手正文前后
// 穿插着大量适配器与协议噪音：[acp][tool] 工具调用状态行（pending /
// in_progress / completed）、[acp] 启动/会话/统计标记行、codex 侧
// [item:…] / [notify:…] 协议行、纯 JSON 协议行等。直接把日志尾部推给用户
// 基本不可读。
//
// 本包只做**展示层**清洗（完成汇报模板、调度员事件描述里的输出节选）：
// 先逐行剔除噪音，再从末尾保留一段有意义的文本。完整原始日志仍由
// hook-runner 落盘、事件载荷仍带原始 tail（任务状态判定/额度识别依赖它），
// 均不受本清洗影响。
package outputclean

import (
	"encoding/json"
	"strings"
)

// DefaultMaxChars 推送节选默认长度上限（rune 数），对应“约 1000~1500 字符”
// 的播报可读性要求。
const DefaultMaxChars = 1500

// Clean 清洗 agent 原始输出并返回末尾推送节选：
//  1. 逐行剔除协议噪音（ACP 适配器标记行、[item:]/[notify:] 协议行、
//     纯 JSON 协议行、空行），保留助手正文、命令与结果、结论键值行；
//  2. 清洗后再从末尾向前截取不超过 maxChars 字符（先清洗后截断，避免
//     按原始字节截断导致节选只剩协议噪音）。
//
// agent 参数目前不参与规则分支（ACP 标记行与 codex 协议行在任意 agent 的
// 日志里都是噪音），保留入参以便后续按 agent 细化。
func Clean(agent, raw string, maxChars int) string {
	_ = agent
	if maxChars <= 0 {
		maxChars = DefaultMaxChars
	}
	if maxChars < 3 {
		maxChars = 3
	}
	kept := make([]string, 0, 64)
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if isNoiseLine(line) {
			continue
		}
		kept = append(kept, line)
	}
	// 从末尾向前累计，优先保留最后的正文与结论键值行（xxx=yyy）
	picked := make([]string, 0, len(kept))
	total := 0
	for i := len(kept) - 1; i >= 0; i-- {
		need := len([]rune(kept[i])) + 1 // +1 为换行开销
		if total+need > maxChars {
			if len(picked) == 0 {
				// 末行自身超长：取该行尾部
				r := []rune(kept[i])
				if len(r) > maxChars-2 {
					r = r[len(r)-(maxChars-2):]
				}
				picked = append(picked, string(r))
			}
			break
		}
		total += need
		picked = append(picked, kept[i])
	}
	if len(picked) == 0 {
		return ""
	}
	for i, j := 0, len(picked)-1; i < j; i, j = i+1, j-1 {
		picked[i], picked[j] = picked[j], picked[i]
	}
	out := strings.Join(picked, "\n")
	if len(picked) < len(kept) {
		out = "…\n" + out // 前方还有被截掉的正文
	}
	return strings.TrimSpace(out)
}

// isNoiseLine 判断一行是否为协议/适配器噪音（非 agent 正文）。
func isNoiseLine(line string) bool {
	t := strings.TrimSpace(line)
	if t == "" {
		return true // 空行
	}
	if strings.HasPrefix(t, "session_id=") {
		return true // ACP 会话登记行
	}
	if strings.HasPrefix(t, "[item:") || strings.HasPrefix(t, "[notify:") {
		return true // codex / app-server 协议事件行
	}
	if strings.HasPrefix(t, "[acp") || strings.HasPrefix(t, "[agy-cli]") {
		// ACP / agy-cli 适配器标记行（含 [acp][tool] / [acp][update] / [acp-server] / [agy-cli] 等）；
		// 但失败原因/警告类诊断行要保留，便于排查
		return !acpDiagnostic(t)
	}
	return isProtocolJSON(t)
}

// acpDiagnostic [acp] 行是否携带需要展示的诊断信息（错误/警告/提示）。
func acpDiagnostic(t string) bool {
	lower := strings.ToLower(t)
	for _, marker := range []string{"❌", "warning", "提示", "失败", "错误", "超时", "refused", "fail"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// protocolJSONKeys 纯 JSON 协议行的特征键：整行为 JSON 对象且命中即视为协议噪音。
var protocolJSONKeys = []string{
	`"jsonrpc"`, `"method"`, `"params"`, `"notification"`, `"sessionId"`,
	`"session_id"`, `"thread_id"`, `"call_id"`, `"item_id"`, `"turn_id"`,
	`"sessionUpdate"`,
}

// isProtocolJSON 整行是一个 JSON 对象且带协议特征键 → 协议噪音。
// 普通任务结果 JSON（如 {"ok":true,"count":3}）不带这些键，原样保留。
func isProtocolJSON(t string) bool {
	if !strings.HasPrefix(t, "{") || !strings.HasSuffix(t, "}") {
		return false
	}
	var v map[string]any
	if json.Unmarshal([]byte(t), &v) != nil {
		return false
	}
	for _, k := range protocolJSONKeys {
		if strings.Contains(t, k) {
			return true
		}
	}
	return false
}
