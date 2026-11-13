// Package quotaguard 派发前额度预检（对应 app/quota_guard.py）：
// codex 7 天窗口耗尽/接近耗尽时拒绝派发。
//
//   - 预检数据走 quota 包的既有快照（60 秒缓存，避免每次事件都打面板）；
//   - codex 7 天窗口剩余 < 阈值（默认 5%）→ 拒绝派发，给出原因与可选替代 agent；
//   - 面板不可达时不阻塞派发，但读本地兜底状态（最近一次 codex usage-limit 失败
//     及解析出的恢复时间）：恢复时间未到 → 拒派；两者都拿不到 → 放行并注明。
//
// 隔离原则：预检失败绝不抛错、绝不拖垮派发链路；所有异常按"放行+说明"处理。
package quotaguard

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"xiaoman/internal/config"
	"xiaoman/internal/quota"
)

// BlockRemainingPct 7 天窗口剩余低于该百分比（%）即拒绝派发 codex；0 = 关闭预检。
func BlockRemainingPct() float64 {
	return config.Load().CodexWeeklyBlockRemainingPct
}

// GLMOKUsedPct codex 5h 窗口占用量低于该值（%）时，GLM 视为有富余，优先推荐改派 opcnode。
const GLMOKUsedPct = 80.0

const stateFile = "codex_quota_guard.json"

var usageLimitRe = regexp.MustCompile(`(?i)usage limit`)
var resetRe = regexp.MustCompile(`(?is)try again at\s+(.+?)(?:\.\s|\n|\r|$)`)
var ordinalRe = regexp.MustCompile(`(\d+)(st|nd|rd|th)`)

var resetFormats = []string{
	"Jan 2, 2006 3:04 PM",
	"Jan 2 2006 3:04 PM",
	"January 2, 2006 3:04 PM",
}

func statePath() string {
	return filepath.Join(config.Load().DataDir, stateFile)
}

// parseResetTime 从 "try again at Nov 13th, 2026 6:04 PM" 解析恢复时间（本地 ISO）。
func parseResetTime(text string) string {
	m := resetRe.FindStringSubmatch(text)
	if m == nil {
		return ""
	}
	raw := ordinalRe.ReplaceAllString(strings.TrimSpace(strings.TrimRight(m[1], ".")), "$1")
	for _, layout := range resetFormats {
		if t, err := time.ParseInLocation(layout, raw, time.Local); err == nil {
			return t.Format("2006-01-02T15:04:05")
		}
	}
	return ""
}

// RecordUsageLimitFailure CLI 输出命中 usage limit → 记录失败时间与恢复时间（本地兜底状态）。
func RecordUsageLimitFailure(agent, output string) map[string]any {
	if !usageLimitRe.MatchString(output) {
		return nil
	}
	resetAt := parseResetTime(output)
	state := map[string]any{
		"agent":     agent,
		"failed_at": time.Now().Format("2006-01-02T15:04:05"),
		"reset_at":  resetAt,
		"source":    "cli-output",
	}
	b, _ := json.MarshalIndent(state, "", "  ")
	if err := os.WriteFile(statePath(), b, 0o644); err != nil {
		log.Printf("[quota-guard] 状态文件写入失败（忽略）: %v", err)
		return nil
	}
	log.Printf("[quota-guard] 记录 usage-limit 失败 agent=%s reset_at=%s", agent, resetAt)
	return state
}

func loadLocalState() map[string]any {
	b, err := os.ReadFile(statePath())
	if err != nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m == nil {
		return nil
	}
	return m
}

func alternatives(snapshot map[string]any) string {
	glm, _ := snapshot["glm"].(map[string]any)
	var parts []string
	if glm == nil {
		parts = append(parts, "opcnode（GLM 5h 剩余未知）")
	} else if used, ok := glm["window_5h_used_pct"].(float64); ok {
		if used <= GLMOKUsedPct {
			parts = append(parts, fmt.Sprintf("opcnode（GLM 5h 剩 %g%%）", 100-used))
		}
	} else {
		parts = append(parts, "opcnode（GLM 5h 剩余未知）")
	}
	parts = append(parts, "codebuddy")
	return strings.Join(parts, "、")
}

func fmtReset(resetAt any) string {
	switch v := resetAt.(type) {
	case float64:
		return time.Unix(int64(v), 0).Format("2006-01-02T15:04:05")
	case string:
		if n, err := strconv.ParseFloat(v, 64); err == nil {
			return time.Unix(int64(n), 0).Format("2006-01-02T15:04:05")
		}
		return v
	default:
		if v == nil {
			return "<nil>"
		}
		return fmt.Sprintf("%v", v)
	}
}

// CheckDispatch 派发前预检：返回 {allowed, reason}。绝不抛错。
func CheckDispatch(agentName string) (bool, string) {
	if agentName != "codex" || BlockRemainingPct() <= 0 {
		return true, ""
	}
	snapshot := quota.GetQuotaSnapshot(false)
	var codex map[string]any
	if snapshot != nil {
		codex, _ = snapshot["codex"].(map[string]any)
	}
	if codex != nil {
		if used, ok := codex["weekly_used_pct"].(float64); ok {
			remaining := 100.0 - used
			if remaining < BlockRemainingPct() {
				reset := fmtReset(codex["weekly_reset_at"])
				degree := "已耗尽"
				if remaining > 0 {
					degree = fmt.Sprintf("仅剩 %g%%", remaining)
				}
				return false, fmt.Sprintf(
					"codex 7 天窗口%s（已用 %g%%，恢复时间 %s），按额度规则禁止派发给 codex。"+
						"可选替代：%s。请改派替代 agent 并在回执写明「codex 已耗尽，改派 X」；"+
						"如确需 codex，等恢复时间后再派。",
					degree, used, reset, alternatives(snapshot))
			}
			return true, fmt.Sprintf("codex 7 天窗口剩余 %g%%", remaining)
		}
	}
	// 面板无 codex 数据（不可达或解析失败）→ 本地兜底状态
	state := loadLocalState()
	if state != nil {
		resetAt, _ := state["reset_at"].(string)
		if resetAt != "" {
			if reset, err := time.ParseInLocation("2006-01-02T15:04:05", resetAt, time.Local); err == nil {
				if reset.After(time.Now()) {
					failed, _ := state["failed_at"].(string)
					if failed == "" {
						failed = "（未知时间）"
					}
					return false, fmt.Sprintf(
						"面板不可达，无法探针（如实记录）；本地兜底：上次 codex "+
							"usage-limit 失败（%s）解析的恢复时间 %s 未到，拒绝派发。"+
							"可选替代：%s。", failed, resetAt, alternatives(snapshot))
				}
			}
		}
	}
	return true, "面板不可达，无法探针（本地无未到期的 usage-limit 记录），额度未校验"
}
