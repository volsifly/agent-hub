package breaker

import (
	"testing"

	"xiaoman/internal/config"
)

func TestFastFailureAndBackoff(t *testing.T) {
	cfg := config.Load()
	taskID := "task-breaker-test-1"
	// 第一次快速失败（0ms < 阈值）：未熔断（阈值 2）
	NoteRunFinished(taskID, "failed", nil, 0, "codex", "sess-1")
	if reason := BlockedReason(taskID); reason != "" {
		t.Fatalf("first fast failure should not block: %s", reason)
	}
	// 第二次快速失败 → 熔断（退避期内拒绝）
	NoteRunFinished(taskID, "failed", int64Ptr(1), 100, "codex", "sess-1")
	if reason := BlockedReason(taskID); reason == "" {
		t.Fatalf("circuit should open after threshold")
	}
	// 停止后永久拒绝
	StopTask(taskID)
	if reason := BlockedReason(taskID); reason != "任务已被用户停止" {
		t.Fatalf("stopped reason wrong: %s", reason)
	}
	if !IsStopped(taskID) {
		t.Fatalf("should be stopped")
	}
	Reset(taskID)
	if BlockedReason(taskID) != "" {
		t.Fatalf("reset should clear")
	}
	_ = cfg
}

func TestNormalFinishResetsCounter(t *testing.T) {
	taskID := "task-breaker-test-2"
	NoteRunFinished(taskID, "failed", nil, 0, "codex", "")
	NoteRunFinished(taskID, "done", int64Ptr(0), 60000, "codex", "") // 正常时长结束 → 清零
	NoteRunFinished(taskID, "failed", int64Ptr(1), 100, "codex", "")
	if reason := BlockedReason(taskID); reason != "" {
		t.Fatalf("counter should have been reset: %s", reason)
	}
}

func TestSessionSuspectCooldown(t *testing.T) {
	NoteRunFinished("task-x", "timeout", nil, 0, "codebuddy", "sess-9")
	if !SessionSuspect("codebuddy", "sess-9") {
		t.Fatalf("session should be suspect")
	}
	if SessionSuspect("codex", "sess-9") {
		t.Fatalf("per-agent isolation failed")
	}
}

func TestIsFastFailure(t *testing.T) {
	if !IsFastFailure("failed", nil, 0) {
		t.Fatalf("exit=None failure should be fast")
	}
	if !IsFastFailure("timeout", int64Ptr(124), 100) {
		t.Fatalf("quick timeout should be fast")
	}
	if IsFastFailure("failed", int64Ptr(1), 99999) {
		t.Fatalf("slow failure is not fast")
	}
	if IsFastFailure("done", int64Ptr(0), 0) {
		t.Fatalf("done is not failure")
	}
}

func int64Ptr(v int64) *int64 { return &v }
