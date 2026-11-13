// Package quota 用量面板轻量客户端（对应 app/quota.py）：
// 采集 GLM / Codex 两套餐的窗口用量百分比。数据源是本机用量面板
// http://127.0.0.1:4189（无需 cookie/token）。
// 隔离原则：超时 3 秒、结果缓存 60 秒、任何异常都吞掉返回 nil——采集失败
// 绝不抛错、绝不拖慢任务派发与完成汇报。
package quota

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
)

const (
	panelBase      = "http://127.0.0.1:4189"
	timeoutSeconds = 3.0
	cacheTTLSecs   = 60.0
)

var (
	mu        sync.Mutex
	cache     map[string]any
	cacheAt   time.Time
	cleanupMu sync.Mutex
)

func fetchJSON(path string) map[string]any {
	client := &http.Client{Timeout: time.Duration(timeoutSeconds * time.Second)}
	resp, err := client.Get(panelBase + path)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return nil
	}
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil
	}
	return out
}

func getMap(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	v, _ := m[key].(map[string]any)
	return v
}

func getFloat(m map[string]any, key string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	v, ok := m[key].(float64)
	return v, ok
}

// parseGLM GLM：TOKENS_LIMIT.percentage = 5h 窗口已用%，TIME_LIMIT = 工具调用用量。
func parseGLM(data map[string]any) map[string]any {
	if data == nil {
		return nil
	}
	body := getMap(data, "body")
	if body == nil {
		body = data
	}
	payload := getMap(body, "data")
	if payload == nil {
		payload = body
	}
	limits, _ := payload["limits"].([]any)
	var tokens, tools any
	var nextReset any
	for _, item := range limits {
		im, ok := item.(map[string]any)
		if !ok {
			continue
		}
		switch im["type"] {
		case "TOKENS_LIMIT":
			tokens = im["percentage"]
			nextReset = im["nextResetTime"]
		case "TIME_LIMIT":
			tools = im["percentage"]
		}
	}
	if tokens == nil && tools == nil {
		return nil
	}
	return map[string]any{
		"level": payload["level"], "window_5h_used_pct": tokens,
		"tool_usage_pct": tools, "next_reset_at": nextReset,
	}
}

// parseCodex Codex：rate_limit.primary/secondary_window.used_percent = 5h / 周窗口。
func parseCodex(data map[string]any) map[string]any {
	if data == nil {
		return nil
	}
	body := getMap(data, "body")
	if body == nil {
		body = data
	}
	rl := getMap(body, "rate_limit")
	if rl == nil {
		return nil
	}
	primary := getMap(rl, "primary_window")
	secondary := getMap(rl, "secondary_window")
	if len(primary) == 0 && len(secondary) == 0 {
		return nil
	}
	return map[string]any{
		"plan":             body["plan_type"],
		"primary_used_pct": primary["used_percent"],
		"primary_reset_at": primary["reset_at"],
		"weekly_used_pct":  secondary["used_percent"],
		"weekly_reset_at":  secondary["reset_at"],
	}
}

// GetQuotaSnapshot 采集两套餐结构化用量快照（带缓存）；失败返回上次缓存或 nil。
func GetQuotaSnapshot(force bool) map[string]any {
	mu.Lock()
	defer mu.Unlock()
	if !force && cache != nil && time.Since(cacheAt).Seconds() < cacheTTLSecs {
		return cache
	}
	snapshot := map[string]any{
		"glm":          parseGLM(fetchJSON("/api/quota")),
		"codex":        parseCodex(fetchJSON("/api/codex")),
		"collected_at": time.Now().Unix(),
	}
	if snapshot["glm"] == nil && snapshot["codex"] == nil {
		return cache // 全失败：退回缓存（可能已过期），仍可为 nil
	}
	cache = snapshot
	cacheAt = time.Now()
	return snapshot
}

func deltaLabel(before, after any) (string, bool) {
	afterF, ok := after.(float64)
	if !ok {
		return "", false
	}
	pct := fmt.Sprintf("%g%%", afterF)
	beforeF, ok := before.(float64)
	if !ok {
		return fmt.Sprintf("%s（无前值可比）", pct), true
	}
	diff := float64(int64((afterF-beforeF)*10+0.5)) / 10
	if diff < 0.01 && diff > -0.01 {
		return fmt.Sprintf("%s（本次 ±0%%）", pct), true
	}
	sign := ""
	if diff > 0 {
		sign = "+"
	}
	return fmt.Sprintf("%s（本次 %s%g%%）", pct, sign, diff), true
}

// FormatQuotaDelta 把两次快照的增量压缩成一句自然语言摘要；拿不到数据返回空串。
func FormatQuotaDelta(before, after map[string]any) string {
	if after == nil {
		return ""
	}
	var parts []string
	gBefore, _ := before["glm"].(map[string]any)
	gAfter, _ := after["glm"].(map[string]any)
	if label, ok := deltaLabel(gBefore["window_5h_used_pct"], gAfter["window_5h_used_pct"]); ok {
		parts = append(parts, "GLM 5h 窗口 "+label)
	}
	cBefore, _ := before["codex"].(map[string]any)
	cAfter, _ := after["codex"].(map[string]any)
	if label, ok := deltaLabel(cBefore["primary_used_pct"], cAfter["primary_used_pct"]); ok {
		parts = append(parts, "Codex 主窗口 "+label)
	}
	return strings.Join(parts, "、")
}

// TakeQuotaSnapshot 强制绕过缓存采集一次快照（派发/汇报点使用）。失败返回 nil。
// 采集成功后落库（quota_snapshots 表）；落库失败不影响派发链路。
func TakeQuotaSnapshot(database *db.DB) map[string]any {
	snapshot := GetQuotaSnapshot(true)
	if snapshot == nil {
		return nil
	}
	if database != nil {
		glm, _ := snapshot["glm"].(map[string]any)
		codex, _ := snapshot["codex"].(map[string]any)
		var glmUsed, glmTool, codexPrimary, codexWeekly *float64
		if glm != nil {
			if v, ok := glm["window_5h_used_pct"].(float64); ok {
				glmUsed = &v
			}
			if v, ok := glm["tool_usage_pct"].(float64); ok {
				glmTool = &v
			}
		}
		if codex != nil {
			if v, ok := codex["primary_used_pct"].(float64); ok {
				codexPrimary = &v
			}
			if v, ok := codex["weekly_used_pct"].(float64); ok {
				codexWeekly = &v
			}
		}
		raw, _ := json.Marshal(snapshot)
		if _, err := database.InsertQuotaSnapshot(string(raw), glmUsed, glmTool,
			codexPrimary, codexWeekly); err != nil {
			log.Printf("[quota] 快照落库失败（忽略）: %v", err)
		}
	}
	return snapshot
}

// CleanupExpired 删除超过保留期的快照行；幂等、并发安全、异常隔离。
func CleanupExpired(database *db.DB, forceVacuum bool) map[string]any {
	cfg := config.Load()
	cleanupMu.Lock()
	defer cleanupMu.Unlock()
	deleted, err := database.CleanupQuotaSnapshots(cfg.QuotaRetentionDays)
	if err != nil {
		log.Printf("[quota] 用量快照清理失败（忽略，不影响主服务）: %v", err)
		return map[string]any{"ok": false, "deleted": 0,
			"retention_days": cfg.QuotaRetentionDays, "error": err.Error()}
	}
	log.Printf("[quota] 用量快照清理完成: 删除 %d 行（保留 %g 天）",
		deleted, cfg.QuotaRetentionDays)
	vacuumed := false
	if forceVacuum || cfg.QuotaCleanupVacuum {
		if err := database.Vacuum(); err != nil {
			log.Printf("[quota] VACUUM 失败（忽略）: %v", err)
		} else {
			vacuumed = true
		}
	}
	return map[string]any{"ok": true, "deleted": deleted, "vacuumed": vacuumed,
		"retention_days": cfg.QuotaRetentionDays}
}

// CleanupLoop 后台定时清理循环。
func CleanupLoop(database *db.DB, done <-chan struct{}) {
	cfg := config.Load()
	interval := time.Duration(maxFloat64(0.1, cfg.QuotaCleanupIntervalHours) * float64(time.Hour))
	log.Printf("[quota] 快照自动清理任务已启动: 每 %g 小时一次，保留 %g 天",
		cfg.QuotaCleanupIntervalHours, cfg.QuotaRetentionDays)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			CleanupExpired(database, false)
		}
	}
}

func maxFloat64(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}
