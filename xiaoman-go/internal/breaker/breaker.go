// Package breaker CLI 派发熔断器（对应 app/cli_breaker.py）：
// 阻止「0 秒失败 → 自动改派 → 无限轮转」的雪崩循环。
//
// 规则：
//   - 连续 CLI_FAST_FAIL_THRESHOLD 次"快速失败"（失败/超时且 0 秒级退出或 exit=None）
//     → 该 task_id 熔断：退避 CLI_BREAKER_BACKOFF_SECONDS * 2^n 秒内拒绝再派发；
//   - 退避期满允许重试一次（计数不清零，再失败退避时间翻倍）；
//   - 正常时长结束（成功或慢失败）→ 计数清零；
//   - 用户发"停"→ stop_task：该任务在途/排队执行与后续 hook 汇报全部终止。
//
// 状态是进程内存态；调度员重启即清零。跨任务不联动：熔断只作用于同一 task_id。
package breaker

import (
	"fmt"
	"log"
	"sync"
	"time"

	"xiaoman/internal/config"
)

// CircuitOpenError 熔断/退避期间拒绝派发。
type CircuitOpenError struct{ Reason string }

func (e *CircuitOpenError) Error() string { return e.Reason }

type state struct {
	fastFailures     int
	blockedUntil     time.Time
	lastBlockSeconds float64
	stopped          bool
}

var (
	mu              sync.Mutex
	states          = map[string]*state{}
	suspectSessions = map[string]time.Time{} // "agent|cli_session_id" -> 最近快速失败时间
)

func getState(taskID string) *state {
	st, ok := states[taskID]
	if !ok {
		st = &state{}
		states[taskID] = st
	}
	return st
}

// IsFastFailure 0 秒级失败判定：failed/timeout 且 exit=None 或耗时低于阈值。
func IsFastFailure(status string, exitCode *int64, durationMs int64) bool {
	if status != "failed" && status != "timeout" {
		return false
	}
	if exitCode == nil {
		return true
	}
	return durationMs <= int64(config.Load().CLIFastFailMS)
}

// NoteRunFinished hook 收尾时上报一次 run 结果；快速失败累计到阈值 → 熔断。
func NoteRunFinished(taskID, status string, exitCode *int64, durationMs int64,
	agent, cliSessionID string) {
	if taskID == "" {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	st := getState(taskID)
	if st.stopped {
		return
	}
	if !IsFastFailure(status, exitCode, durationMs) {
		if st.fastFailures > 0 {
			logf("task=%s 本次执行正常时长结束（%s/exit=%v/%dms），快速失败计数清零",
				shortID(taskID), status, exitCode, durationMs)
		}
		st.fastFailures = 0
		st.blockedUntil = time.Time{}
		return
	}
	st.fastFailures++
	if cliSessionID != "" && agent != "" {
		suspectSessions[agent+"|"+cliSessionID] = time.Now()
	}
	threshold := config.Load().CLIFastFailThreshold
	if threshold < 1 {
		threshold = 1
	}
	if st.fastFailures >= threshold {
		n := st.fastFailures - threshold
		delay := config.Load().CLIBreakerBackoffSeconds * float64(int64(1)<<uint(n))
		st.blockedUntil = time.Now().Add(time.Duration(delay * float64(time.Second)))
		st.lastBlockSeconds = delay
		logf("⚡ task=%s 连续 %d 次快速失败（agent=%s，exit=%v，%dms）→ 熔断，退避 %.0fs 内拒绝自动改派",
			shortID(taskID), st.fastFailures, agent, exitCode, durationMs, delay)
	} else {
		logf("task=%s 快速失败 %d/%d（agent=%s，exit=%v，%dms）",
			shortID(taskID), st.fastFailures, threshold, agent, exitCode, durationMs)
	}
}

// BlockedReason 熔断/退避中返回拒绝原因；否则空串。
func BlockedReason(taskID string) string {
	if taskID == "" {
		return ""
	}
	mu.Lock()
	defer mu.Unlock()
	st, ok := states[taskID]
	if !ok {
		return ""
	}
	if st.stopped {
		return "任务已被用户停止"
	}
	if !st.blockedUntil.IsZero() && time.Now().Before(st.blockedUntil) {
		return fmt.Sprintf("已熔断，原因：CLI 层启动失败（连续 %d 次 0 秒级退出），退避 %.0fs 内不再自动改派",
			st.fastFailures, time.Until(st.blockedUntil).Seconds())
	}
	return ""
}

// IsStopped 用户是否已停止该任务。
func IsStopped(taskID string) bool {
	if taskID == "" {
		return false
	}
	mu.Lock()
	defer mu.Unlock()
	return states[taskID] != nil && states[taskID].stopped
}

// StopTask 用户停止：终止该任务的自动重试链与排队执行，后续 hook 不再汇报。
func StopTask(taskID string) {
	if taskID == "" {
		return
	}
	mu.Lock()
	getState(taskID).stopped = true
	mu.Unlock()
	logf("task=%s 已被用户停止，重试链与 hook 汇报终止", shortID(taskID))
}

// SessionSuspect 该 CLI session 近期发生过快速失败（疑似被锁死）→ 强制新建。
func SessionSuspect(agent, cliSessionID string) bool {
	if cliSessionID == "" {
		return false
	}
	mu.Lock()
	defer mu.Unlock()
	key := agent + "|" + cliSessionID
	ts, ok := suspectSessions[key]
	if !ok {
		return false
	}
	if time.Since(ts) > time.Duration(config.Load().CLISessionHealCooldownSecs*float64(time.Second)) {
		delete(suspectSessions, key)
		return false
	}
	return true
}

// Reset 清除某任务的熔断状态。
func Reset(taskID string) {
	if taskID == "" {
		return
	}
	mu.Lock()
	delete(states, taskID)
	mu.Unlock()
}

// Snapshot 管理页/诊断用：当前熔断与停止状态摘要。
func Snapshot() map[string]map[string]any {
	mu.Lock()
	defer mu.Unlock()
	now := time.Now()
	out := map[string]map[string]any{}
	for tid, st := range states {
		blockedLeft := 0
		if !st.blockedUntil.IsZero() && now.Before(st.blockedUntil) {
			blockedLeft = int(time.Until(st.blockedUntil).Seconds())
			if blockedLeft < 0 {
				blockedLeft = 0
			}
		}
		out[tid] = map[string]any{
			"fast_failures":        st.fastFailures,
			"blocked_seconds_left": blockedLeft,
			"stopped":              st.stopped,
		}
	}
	return out
}

func shortID(taskID string) string {
	r := []rune(taskID)
	if len(r) > 8 {
		return string(r[:8])
	}
	return taskID
}

func logf(format string, args ...any) {
	log.Printf("[cli-breaker] "+format, args...)
}
