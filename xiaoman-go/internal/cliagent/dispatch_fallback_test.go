// dispatch_fallback_test.go codex app-server「resume 失败回退新建」的收尾语义：
// 任务已在新 thread 真实完成 → 不改判 failed、不触发全新会话重试；台账轮换到实际 id。
package cliagent

import (
	"strings"
	"testing"

	"xiaoman/internal/db"
)

func i64Ptr(v int64) *int64 { return &v }

func TestApplyInvalidSessionGuardSkipsResumeFallback(t *testing.T) {
	row := &db.Run{ID: 1, AgentName: "codex", SessionReused: true,
		CLISessionID: strPtr("01a1e82b")}
	out := "no session found: 01a1e82b"
	// 无 resume_fallback：维持既有拦截（done → failed + SESSION_INVALID 标记）
	status, got, _ := applyInvalidSessionGuard(row, "done", out, nil, nil)
	if status != "failed" || !strings.Contains(got, "SESSION_INVALID=yes") {
		t.Fatalf("无标记时应拦截 done，实际 status=%s output=%q", status, got)
	}
	// 带 resume_fallback：任务已在新 thread 完成，不改判、不打标
	status, got, _ = applyInvalidSessionGuard(row, "done", out, nil,
		map[string]any{"resume_fallback": true})
	if status != "done" {
		t.Fatalf("resume_fallback 时不应改判 failed，实际 %s", status)
	}
	if strings.Contains(got, "SESSION_INVALID=yes") {
		t.Fatalf("resume_fallback 时不应打 SESSION_INVALID 标记: %q", got)
	}
}

func TestFinalizeRunRotatesSessionOnResumeFallback(t *testing.T) {
	e, database := newFinalizeTestEngine(t)
	var oldID = "01a1e82b"
	const newID = "01a1ec5d-bd8a-7253-a4ba-a6f28ab4d1ea"
	key := "codex|profile|" + oldID
	runID, err := database.InsertRun("default", 0, "codex", "任务", "prompt", "cmd",
		"/tmp/w", &oldID, true, "running", "cli:"+oldID)
	if err != nil {
		t.Fatal(err)
	}
	// 派发时登记的复用行（session_key=agent|profile|<请求 id>）
	if _, err := database.UpsertAgentSession("codex", key, &oldID,
		"/tmp/w", "主题", nil, nil); err != nil {
		t.Fatal(err)
	}
	notice := "[codex-appserver] ⚠️ session 续接未生效：session_id=" + oldID +
		" 无法按该会话续接；本次已回退新建 thread " + newID + "，原会话上下文未延续。"
	e.finalizeRun(runID, "done", i64Ptr(0), nil, 1500, notice, map[string]any{
		"resume_fallback": true,
		"cli_session_id":  newID,
		"session_key":     key,
	})

	row, err := database.GetRun(runID)
	if err != nil || row == nil {
		t.Fatal(err)
	}
	if row.Status != "done" {
		t.Errorf("任务已真实完成，status 应保持 done，实际 %s", row.Status)
	}
	if row.CLISessionID == nil || *row.CLISessionID != newID {
		t.Errorf("台账 cli_session_id 应轮换到实际 thread id %s，实际 %v", newID, row.CLISessionID)
	}
	if row.SessionRetry {
		t.Errorf("resume_fallback 不应标记 session_retry（无自动重试）")
	}
	sess, err := database.FindActiveSessionByCLISessionID("codex", newID)
	if err != nil || sess == nil {
		t.Fatalf("复用表应已收敛到新 id %s: %v", newID, err)
	}
}
