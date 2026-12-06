package cliagent

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xiaoman/internal/agentsessions"
	"xiaoman/internal/db"
)

// run_codex 等 dispatch 工具传 session_id 的透传链路：ResolveSession 按该 id
// 出复用计划，buildArgv 用 resume 模板带上该 id（codex: exec … resume <id> -）。
func TestSessionIDDispatchProducesResumeArgv(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "sesid.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}
	e := &Engine{cfg: loadTestCfg(), database: database, bgKeys: map[string]struct{}{}}
	const sid = "01a1e234-94ac-7800-ad0a-6b333c9922fa"

	resolved, err := agentsessions.ResolveSession(e.database, e.cfg, "codex",
		"继续该会话里的任务", "", "/tmp/w", "", sid, false)
	if err != nil {
		t.Fatal(err)
	}
	if !resolved.Reused || resolved.Reason != "session_id" || resolved.CLISessionID != sid {
		t.Fatalf("session_id 未生效: %+v", resolved)
	}
	spec := e.cfg.AgentSpecs()["codex"]
	argv := buildArgv(spec, "/tmp/w", resolved.CLISessionID, resolved.Reused)
	joined := strings.Join(argv, " ")
	if !strings.Contains(joined, "resume "+sid) {
		t.Fatalf("argv 未带 resume <session_id>: %v", argv)
	}
	t.Logf("resume argv: %s", joined)
}

func newFinalizeTestEngine(t *testing.T) (*Engine, *db.DB) {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "runs.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}
	e := &Engine{cfg: loadTestCfg(), database: database, bgKeys: map[string]struct{}{}}
	return e, database
}

// payload 自带的 session id（源头回报）优先落台账，无需从输出解析。
func TestFinalizeRunPrefersPayloadSessionID(t *testing.T) {
	e, database := newFinalizeTestEngine(t)
	runID, err := database.InsertRun("default", 0, "codex", "任务", "prompt", "cmd",
		"/tmp", nil, false, "running", "conversation:default")
	if err != nil {
		t.Fatal(err)
	}
	const want = "11111111-2222-3333-4444-555555555555"
	e.finalizeRun(runID, "done", nil, nil, 5, "输出里没有 session id",
		map[string]any{"cli_session_id": want})
	row, err := database.GetRun(runID)
	if err != nil || row == nil {
		t.Fatal(err)
	}
	if row.CLISessionID == nil || *row.CLISessionID != want {
		t.Fatalf("cli_session_id=%v, 期望 %s", row.CLISessionID, want)
	}
}

// payload 与输出均无 id 时才走 profile_scan 兜底扫描（此处打桩验证兜底链路）。
func TestFinalizeRunFallsBackToProfileScan(t *testing.T) {
	e, database := newFinalizeTestEngine(t)
	origScan, origInterval := profileScanFallback, fallbackScanInterval
	fallbackScanInterval = 0 // 测试不受限流影响
	const want = "cccccccc-dddd-eeee-ffff-000000000000"
	profileScanFallback = func(agent, cwd string) string {
		if agent != "codebuddy" {
			return ""
		}
		return want
	}
	t.Cleanup(func() { profileScanFallback = origScan; fallbackScanInterval = origInterval })

	runID, err := database.InsertRun("default", 0, "codebuddy", "任务", "prompt", "cmd",
		"/tmp", nil, false, "running", "conversation:default")
	if err != nil {
		t.Fatal(err)
	}
	e.finalizeRun(runID, "done", nil, nil, 5, "无 session id 的输出", nil)
	row, err := database.GetRun(runID)
	if err != nil || row == nil {
		t.Fatal(err)
	}
	if row.CLISessionID == nil || *row.CLISessionID != want {
		t.Fatalf("兜底扫描未落库: cli_session_id=%v, 期望 %s", row.CLISessionID, want)
	}
}

// 兜底限流：距上次扫描不足间隔时直接跳过，不重复扫盘。
func TestFallbackSessionIDThrottled(t *testing.T) {
	e, _ := newFinalizeTestEngine(t)
	origScan, origInterval := profileScanFallback, fallbackScanInterval
	calls := 0
	profileScanFallback = func(agent, cwd string) string {
		calls++
		return ""
	}
	fallbackScanInterval = 30 * time.Second
	t.Cleanup(func() { profileScanFallback = origScan; fallbackScanInterval = origInterval })

	row := &db.Run{ID: 1, AgentName: "codex", Cwd: "/tmp"}
	fallbackScanMu.Lock()
	fallbackScanLast = time.Now()
	fallbackScanMu.Unlock()
	if sid := e.fallbackSessionID(row); sid != "" {
		t.Fatalf("限流期内应跳过: %q", sid)
	}
	if calls != 0 {
		t.Fatalf("限流期内不应触发扫描, calls=%d", calls)
	}
}

// 失效会话自动兜底回归（整机重启后旧 session id 失效的空跑假完成）：
// CLI 复用旧 session 派发，输出 "No conversation found with session ID: xxx"
// 且退出码 0——不得记为 done；应强制 failed、打 SESSION_INVALID=yes 标记、
// 关闭（丢弃）失效会话，并用全新会话（去掉 session_id、保留 session_key 命名）
// 自动重试恰好一次，重试 run 与原 run 台账均记 session_retry=true + 旧失效 id。
func TestFinalizeRunFromEventInvalidSessionRetriesOnce(t *testing.T) {
	e, database := newFinalizeTestEngine(t)
	const oldSid = "abcdef01-1111-2222-3333-444455556666"
	// 预置复用表：旧 session 处于 active（兜底后应被关闭丢弃）
	if _, err := database.UpsertAgentSession("codebuddy", "codebuddy|named|fix-1",
		strPtr(oldSid), "/tmp", "任务", nil, nil); err != nil {
		t.Fatal(err)
	}
	runID, err := database.InsertRun("default", 0, "codebuddy", "任务", "prompt", "cmd",
		"/tmp", strPtr(oldSid), true, "running", "cli:"+oldSid)
	if err != nil {
		t.Fatal(err)
	}

	type retryCall struct {
		rowID      int64
		sessionKey string
	}
	calls := make(chan retryCall, 4)
	origDispatch := dispatchSessionRetry
	dispatchSessionRetry = func(e *Engine, row *db.Run, sessionKey, taskID, model string) (*RunSummary, error) {
		// 模拟"全新会话"重试 run：无 resume id、未复用
		rid, ierr := database.InsertRun("default", 0, row.AgentName, row.Task, "prompt",
			"cmd", row.Cwd, nil, false, "running", "conversation:default")
		if ierr != nil {
			return nil, ierr
		}
		calls <- retryCall{rowID: row.ID, sessionKey: sessionKey}
		return &RunSummary{RunID: rid}, nil
	}
	t.Cleanup(func() { dispatchSessionRetry = origDispatch })

	result := e.FinalizeRunFromEvent(map[string]any{
		"run_id":      float64(runID),
		"status":      "done",
		"exit_code":   float64(0),
		"duration_ms": float64(2000),
		"output":      "No conversation found with session ID: " + oldSid,
		"session_key": "codebuddy|named|fix-1",
	})
	if result == nil {
		t.Fatal("FinalizeRunFromEvent 返回 nil")
	}
	if result["status"] != "failed" {
		t.Fatalf("会话失效空跑不得记为 done: %v", result)
	}
	row, err := database.GetRun(runID)
	if err != nil || row == nil {
		t.Fatal(err)
	}
	if row.Status != "failed" {
		t.Fatalf("原 run 状态=%s，期望 failed", row.Status)
	}
	if !strings.Contains(row.Output, "SESSION_INVALID=yes") {
		t.Fatalf("输出缺少 SESSION_INVALID=yes 标记: %q", row.Output)
	}
	if !strings.Contains(row.Output, "No conversation found with session ID: "+oldSid) {
		t.Fatalf("原始报错被丢弃: %q", row.Output)
	}
	if !row.SessionRetry || row.InvalidSessID == nil || *row.InvalidSessID != oldSid {
		t.Fatalf("原 run 台账未记 session_retry/旧失效 id: retry=%v invalid=%v",
			row.SessionRetry, row.InvalidSessID)
	}
	// 失效 session_id 应被丢弃（复用表关闭）
	if closed, cerr := database.CLISessionIsClosed("codebuddy", oldSid); cerr != nil || !closed {
		t.Fatalf("失效 session 未关闭: closed=%v err=%v", closed, cerr)
	}
	// 恰好重试一次，且保留 session_key 作为新会话命名
	select {
	case c := <-calls:
		if c.rowID != runID {
			t.Fatalf("重试基于错误 run: %d", c.rowID)
		}
		if c.sessionKey != "fix-1" {
			t.Fatalf("应保留 named session_key 命名: %q", c.sessionKey)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未触发失效会话自动重试")
	}
	// 重试 run 台账同样登记 session_retry=true + 旧失效 id（异步落库，轮询等待）
	deadline := time.Now().Add(2 * time.Second)
	for {
		retryRow, gerr := database.GetRun(runID + 1)
		if gerr == nil && retryRow != nil && retryRow.SessionRetry &&
			retryRow.InvalidSessID != nil && *retryRow.InvalidSessID == oldSid {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("重试 run 未登记 session_retry 台账")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// 正常完成不受影响：输出无会话失效特征 → 保持 done，不触发重试。
func TestFinalizeRunFromEventNormalDoneNoRetry(t *testing.T) {
	e, database := newFinalizeTestEngine(t)
	const sid = "11111111-2222-3333-4444-555555555555"
	runID, err := database.InsertRun("default", 0, "codebuddy", "任务", "prompt", "cmd",
		"/tmp", strPtr(sid), true, "running", "cli:"+sid)
	if err != nil {
		t.Fatal(err)
	}
	calls := make(chan struct{}, 4)
	origDispatch := dispatchSessionRetry
	dispatchSessionRetry = func(e *Engine, row *db.Run, sessionKey, taskID, model string) (*RunSummary, error) {
		calls <- struct{}{}
		return &RunSummary{RunID: row.ID + 1}, nil
	}
	t.Cleanup(func() { dispatchSessionRetry = origDispatch })

	result := e.FinalizeRunFromEvent(map[string]any{
		"run_id": float64(runID), "status": "done", "exit_code": float64(0),
		"duration_ms": float64(60000), "output": "任务已按要求完成，输出了结果。",
	})
	if result == nil || result["status"] != "done" {
		t.Fatalf("正常完成不应改判: %v", result)
	}
	row, _ := database.GetRun(runID)
	if row == nil || row.Status != "done" {
		t.Fatalf("正常 run 状态被改写: %+v", row)
	}
	select {
	case <-calls:
		t.Fatal("正常完成不应触发会话重试")
	case <-time.After(200 * time.Millisecond):
	}
}

// 重试仍失败：按 failed 落账、输出带 SESSION_INVALID=yes 与原始报错，
// 且不得再次自动重试（只兜底一次）。
func TestFinalizeRunFromEventRetryStillFailed(t *testing.T) {
	e, database := newFinalizeTestEngine(t)
	// 重试 run：全新会话（session_reused=false）
	runID, err := database.InsertRun("default", 0, "codebuddy", "任务", "prompt", "cmd",
		"/tmp", nil, false, "running", "conversation:default")
	if err != nil {
		t.Fatal(err)
	}
	calls := make(chan struct{}, 4)
	origDispatch := dispatchSessionRetry
	dispatchSessionRetry = func(e *Engine, row *db.Run, sessionKey, taskID, model string) (*RunSummary, error) {
		calls <- struct{}{}
		return &RunSummary{RunID: row.ID + 1}, nil
	}
	t.Cleanup(func() { dispatchSessionRetry = origDispatch })

	result := e.FinalizeRunFromEvent(map[string]any{
		"run_id": float64(runID), "status": "failed", "exit_code": float64(1),
		"duration_ms": float64(2000),
		"output":      "SESSION_INVALID=yes\nNo conversation found with session ID: ffffffff-0000-0000-0000-000000000000",
	})
	if result == nil || result["status"] != "failed" {
		t.Fatalf("重试失败应保持 failed: %v", result)
	}
	row, _ := database.GetRun(runID)
	if row == nil || row.Status != "failed" {
		t.Fatalf("重试失败 run 状态错误: %+v", row)
	}
	if !strings.Contains(row.Output, "SESSION_INVALID=yes") ||
		!strings.Contains(row.Output, "No conversation found") {
		t.Fatalf("失败结果应含 SESSION_INVALID=yes 与原始报错: %q", row.Output)
	}
	select {
	case <-calls:
		t.Fatal("重试失败后不得再次自动重试")
	case <-time.After(200 * time.Millisecond):
	}
}

// TestResolveCwdSessionDirAbsolute cwd 重复拼接回归（run#242）：
// AGENT_HUB_WORKSPACE 为相对值时，会话目录必须解析为绝对路径，且 opcnode / omp
// 两条 ACP 路径的新建与 resume argv 里的 --cwd 都使用同一绝对路径，
// 不得出现 agent_workspace/default/agent_workspace/default 式的二次拼接。
func TestResolveCwdSessionDirAbsolute(t *testing.T) {
	base := t.TempDir()
	e := &Engine{cfg: loadTestCfg()}
	e.cfg.BaseDir = base
	e.cfg.WorkspaceDir = "agent_workspace" // 模拟历史相对配置
	cwd := e.ResolveCwd("omp", "普通任务文本，不含路径", "default", "")
	want := filepath.Join(base, "agent_workspace", "default")
	if cwd != want {
		t.Fatalf("ResolveCwd=%q，期望 %q", cwd, want)
	}
	specs := e.cfg.AgentSpecs()
	for _, name := range []string{"opcnode", "omp"} {
		argv := buildArgv(specs[name], cwd, "01a1da2a-52b3-7283-9c5f-2faaff59dcad", true)
		joined := strings.Join(argv, " ")
		if !strings.Contains(joined, "--cwd "+want) {
			t.Fatalf("%s resume argv 的 --cwd 错误: %v", name, argv)
		}
		if strings.Contains(joined, filepath.Join("agent_workspace", "default", "agent_workspace")) {
			t.Fatalf("%s argv 出现 cwd 二次拼接: %v", name, argv)
		}
		// 新建（非 resume）同样必须是绝对 cwd
		argvNew := buildArgv(specs[name], cwd, "", false)
		if !strings.Contains(strings.Join(argvNew, " "), "--cwd "+want) {
			t.Fatalf("%s 新建 argv 的 --cwd 错误: %v", name, argvNew)
		}
	}
}

// 派发 env 带 XIAOMAN_DISPATCHED=1：pi 的 xiaoman-report 扩展据此识别「本进程由
// 小满派发」（结合 XIAOMAN_RUN_ID 等上下文决定上报形态），该键是来源标记契约。
func TestDispatchEnvMarksDispatcherProcess(t *testing.T) {
	env := dispatchEnv("/tmp/npm-prefix")
	if env["npm_config_prefix"] != "/tmp/npm-prefix" {
		t.Fatalf("npm_config_prefix=%v, 期望 /tmp/npm-prefix", env["npm_config_prefix"])
	}
	if env["XIAOMAN_DISPATCHED"] != "1" {
		t.Fatalf("XIAOMAN_DISPATCHED=%v, 期望 \"1\"（pi 扩展来源标记契约）", env["XIAOMAN_DISPATCHED"])
	}
}
