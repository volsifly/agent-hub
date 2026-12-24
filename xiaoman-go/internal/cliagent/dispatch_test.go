package cliagent

import (
	"os"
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

// 失效会话自动兜底回归（非 codex/codebuddy 通用 CLI，如 claude）：
// CLI 复用旧 session 派发，输出 "No conversation found with session ID: xxx"
// 且退出码 0——不得记为 done；应强制 failed、打 SESSION_INVALID=yes 标记、
// 关闭（丢弃）失效会话，并用全新会话（去掉 session_id、保留 session_key 命名）
// 自动重试恰好一次，重试 run 与原 run 台账均记 session_retry=true + 旧失效 id。
func TestFinalizeRunFromEventInvalidSessionRetriesOnce(t *testing.T) {
	e, database := newFinalizeTestEngine(t)
	const oldSid = "abcdef01-1111-2222-3333-444455556666"
	// 预置复用表：旧 session 处于 active（兜底后应被关闭丢弃）
	if _, err := database.UpsertAgentSession("claude", "claude|named|fix-1",
		strPtr(oldSid), "/tmp", "任务", nil, nil); err != nil {
		t.Fatal(err)
	}
	runID, err := database.InsertRun("default", 0, "claude", "任务", "prompt", "cmd",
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
		"session_key": "claude|named|fix-1",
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
	if closed, cerr := database.CLISessionIsClosed("claude", oldSid); cerr != nil || !closed {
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

func TestReconcileCodexKeepsNamedThread(t *testing.T) {
	e, d := newFinalizeTestEngine(t)
	dir := t.TempDir()
	id, err := d.InsertRun("default", 0, "codex", "video", "prompt", "cmd", dir, nil, false, "running", "session:codex|named|video")
	if err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(dir, "1")
	if err = d.SetRunPaths(id, base+".log", base+".exit.json"); err != nil {
		t.Fatal(err)
	}
	for suffix, body := range map[string]string{
		".meta.json": `{"payload":{"session_key":"codex|named|video","task_id":"video-task"}}`,
		".exit.json": `{"status":"done","cli_session_id":"actual"}`,
		".log":       "session_id=wrong",
		".hook.json": "{}",
	} {
		if err = os.WriteFile(base+suffix, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	e.ReconcileStaleRuns()
	r, err := d.FindActiveSessionByTask("codex", "video-task")
	if err != nil || r == nil || r.SessionKey != "codex|named|video" || strOrEmpty(r.CLISessionID) != "actual" {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestCodexRejectedResumeKeepsBinding(t *testing.T) {
	e, d := newFinalizeTestEngine(t)
	sid := "original"
	id, err := d.InsertRun("default", 0, "codex", "video", "prompt", "cmd", "/tmp/project", &sid, true, "running", "cli:"+sid)
	if err != nil {
		t.Fatal(err)
	}
	key := "codex|named|video"
	if _, err = d.UpsertAgentSession("codex", key, &sid, "/tmp/project", "video", nil, nil); err != nil {
		t.Fatal(err)
	}
	e.FinalizeRunFromEvent(map[string]any{"run_id": float64(id), "status": "failed", "resume_failed": true, "cli_session_id": sid, "output": "no session found: original", "session_key": key})
	row, err := d.GetRun(id)
	if err != nil || row.SessionReused || row.SessionRetry || row.Status != "failed" {
		t.Fatalf("%+v %v", row, err)
	}
	r, err := d.FindActiveSessionByKey(key)
	if err != nil || r == nil || strOrEmpty(r.CLISessionID) != sid {
		t.Fatalf("%+v %v", r, err)
	}
}

// TestExplicitResumeFailureKeepsBinding 显式 session_id 续接失败必须上报原因、
// 保留原绑定，禁止自愈新建会话冒充续接（与 codex app-server 口径一致）。
func TestExplicitResumeFailureKeepsBinding(t *testing.T) {
	e, database := newFinalizeTestEngine(t)
	const sid = "01a29648-e657-7306-8a91-b5faf5ae6b12"
	key := "codebuddy|named|hongling-spec-ai-auto-dev-4h"
	if _, err := database.UpsertAgentSession("codebuddy", key, strPtr(sid), "/tmp/project", "任务", nil, nil); err != nil {
		t.Fatal(err)
	}
	runID, err := database.InsertRun("default", 0, "codebuddy", "任务", "prompt", "cmd",
		"/tmp/project", strPtr(sid), true, "running", "cli:"+sid)
	if err != nil {
		t.Fatal(err)
	}
	retryCalled := false
	origDispatch := dispatchSessionRetry
	dispatchSessionRetry = func(e *Engine, row *db.Run, sessionKey, taskID, model string) (*RunSummary, error) {
		retryCalled = true
		return &RunSummary{RunID: row.ID + 1}, nil
	}
	origScan, origInterval := profileScanFallback, fallbackScanInterval
	profileScanFallback = func(agent, cwd string) string {
		t.Fatal("显式续接失败不得走兜底扫描")
		return ""
	}
	t.Cleanup(func() {
		dispatchSessionRetry = origDispatch
		profileScanFallback = origScan
		fallbackScanInterval = origInterval
	})

	result := e.FinalizeRunFromEvent(map[string]any{
		"run_id":                     float64(runID),
		"status":                     "done",
		"exit_code":                  float64(0),
		"duration_ms":                float64(3000),
		"output":                     "No conversation found with session ID: " + sid,
		"session_key":                key,
		"explicit_resume_session_id": sid,
	})
	if result == nil || result["status"] != "failed" || result["resume_explicit_failed"] != true {
		t.Fatalf("显式续接空跑不得记为成功: %v", result)
	}
	row, _ := database.GetRun(runID)
	if row.Status != "failed" || row.Error == nil || !strings.Contains(*row.Error, "未自动新建会话") || !strings.Contains(row.Output, "SESSION_INVALID=yes") {
		t.Fatalf("失败原因未如实上报: status=%s error=%v output=%q", row.Status, row.Error, row.Output)
	}
	if row.SessionRetry {
		t.Fatal("显式续接失败不得触发 session_retry 自动新建")
	}
	if retryCalled {
		t.Fatal("显式续接失败不得自动另开会话")
	}
	r, err := database.FindActiveSessionByKey(key)
	if err != nil || r == nil || strOrEmpty(r.CLISessionID) != sid {
		t.Fatalf("显式续接失败应保留原绑定: %+v %v", r, err)
	}
}

// TestInvalidSessionNeverRebindsFallback 会话失效的空跑不得通过兜底扫描把别的
// 会话 id 贴回本次 run（run#813→#814→#850 反复中毒的直接原因）。
func TestInvalidSessionNeverRebindsFallback(t *testing.T) {
	e, database := newFinalizeTestEngine(t)
	origScan, origInterval := profileScanFallback, fallbackScanInterval
	fallbackScanInterval = 0
	profileScanFallback = func(agent, cwd string) string {
		t.Fatal("会话失效时不得走兜底扫描重绑")
		return "01a29648-e657-7306-8a91-b5faf5ae6b12"
	}
	t.Cleanup(func() { profileScanFallback = origScan; fallbackScanInterval = origInterval })
	runID, err := database.InsertRun("default", 0, "codebuddy", "任务", "prompt", "cmd",
		"/tmp/project", nil, false, "running", "conversation:default")
	if err != nil {
		t.Fatal(err)
	}
	e.finalizeRun(runID, "done", nil, nil, 3000,
		"No conversation found with session ID: 01a29648-e657-7306-8a91-b5faf5ae6b12", nil)
	row, _ := database.GetRun(runID)
	if row.CLISessionID != nil && *row.CLISessionID != "" {
		t.Fatalf("失效 run 被兜底重绑了 session: %q", *row.CLISessionID)
	}
}

// TestCodebuddyInvalidSessionKeyResumeNeverSilentRetries 对齐 codex 先例：
// CodeBuddy 通过命名 session_key 续接失败（exit=0 + "No conversation found with session ID"）时，
// 不得静默另开会话冒充复用；必须记为 failed + session_reused=false + SESSION_INVALID=yes，
// 错误信息明确指出 session_key 与失效 session_id，且保留原绑定。
func TestCodebuddyInvalidSessionKeyResumeNeverSilentRetries(t *testing.T) {
	e, database := newFinalizeTestEngine(t)
	const invalidSID = "01a2a12d-e401-77db-8bb1-bc4534cdf5a1"
	const key = "codebuddy|named|hongling-spec-ai-auto-dev-4h"
	if _, err := database.UpsertAgentSession("codebuddy", key,
		strPtr(invalidSID), "/tmp/agent-hub", "巡检", nil, nil); err != nil {
		t.Fatal(err)
	}
	runID, err := database.InsertRun("default", 0, "codebuddy", "继续巡检", "prompt", "cmd",
		"/tmp/agent-hub", strPtr(invalidSID), true, "running", "cli:"+invalidSID)
	if err != nil {
		t.Fatal(err)
	}
	retryCalled := false
	origDispatch := dispatchSessionRetry
	dispatchSessionRetry = func(e *Engine, row *db.Run, sessionKey, taskID, model string) (*RunSummary, error) {
		retryCalled = true
		return &RunSummary{RunID: row.ID + 1}, nil
	}
	t.Cleanup(func() { dispatchSessionRetry = origDispatch })

	result := e.FinalizeRunFromEvent(map[string]any{
		"run_id":      float64(runID),
		"status":      "done",
		"exit_code":   float64(0),
		"duration_ms": float64(3100),
		"output":      "No conversation found with session ID: " + invalidSID,
		"session_key": key,
	})
	if result == nil || result["status"] != "failed" || result["resume_failed"] != true {
		t.Fatalf("CodeBuddy 续接空跑应直接判失败并标记 resume_failed: %v", result)
	}
	if retryCalled {
		t.Fatal("CodeBuddy 续接失败禁止静默触发全新会话重试")
	}
	row, err := database.GetRun(runID)
	if err != nil || row == nil {
		t.Fatal(err)
	}
	if row.Status != "failed" || row.SessionReused || row.SessionRetry {
		t.Fatalf("台账状态异常: status=%s reused=%v retry=%v", row.Status, row.SessionReused, row.SessionRetry)
	}
	if !strings.Contains(row.Output, "SESSION_INVALID=yes") {
		t.Fatalf("输出缺少 SESSION_INVALID=yes: %q", row.Output)
	}
	if row.Error == nil {
		t.Fatal("缺少失败原因 error")
	}
	for _, want := range []string{key, invalidSID, "未自动新建会话", "已保留原绑定"} {
		if !strings.Contains(*row.Error, want) {
			t.Fatalf("error 缺少 %q: %s", want, *row.Error)
		}
	}
	// 原绑定保留为 active（与 codex 先例一致）
	kept, gerr := database.FindActiveSessionByKey(key)
	if gerr != nil || kept == nil || strOrEmpty(kept.CLISessionID) != invalidSID {
		t.Fatalf("CodeBuddy 续接失败应保留原绑定: %+v err=%v", kept, gerr)
	}
}

// TestCodebuddyForceIDArgvNewAndResume 验证 codebuddy 新建带 --session-id、续接带 --resume。
func TestCodebuddyForceIDArgvNewAndResume(t *testing.T) {
	cfg := loadTestCfg()
	spec := cfg.AgentSpecs()["codebuddy"]
	const sid = "6fc09e4c-2bc7-4f85-bfac-01ff48ae8fd1"

	newArgv := buildArgv(spec, "/tmp/work", sid, false)
	if joined := strings.Join(newArgv, " "); !strings.Contains(joined, "--session-id "+sid) || strings.Contains(joined, "--resume") {
		t.Fatalf("codebuddy 新建 argv 应携带 --session-id 且不含 --resume: %v", newArgv)
	}
	resumeArgv := buildArgv(spec, "/tmp/work", sid, true)
	if joined := strings.Join(resumeArgv, " "); !strings.Contains(joined, "--resume "+sid) || strings.Contains(joined, "--session-id") {
		t.Fatalf("codebuddy 续接 argv 应携带 --resume 且不含 --session-id: %v", resumeArgv)
	}
}

// TestResolveCwdWorkspaceTag 验证 `[workspace: 名]` 优先按工作区台账精确匹配：
// 1. 纯名命中返回登记完整子目录，不被父目录关键词干扰；
// 2. 含斜杠注册名精确命中返回登记完整子目录；
// 3. 未命中时保留兼容回落旧行为（会话专属目录）。
func TestResolveCwdWorkspaceTag(t *testing.T) {
	tmp := t.TempDir()
	parentDir := filepath.Join(tmp, "codex-client-shared-backup")
	targetDir := filepath.Join(parentDir, "20261222-232240")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatalf("mkdir targetDir: %v", err)
	}
	database, err := db.Open(filepath.Join(tmp, "test.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer database.Close()
	if err := database.InitSchema(); err != nil {
		t.Fatalf("init db schema: %v", err)
	}

	for _, name := range []string{
		"codex-shared-backup-20261222",
		"codex-client-shared-backup",
		"codex-client-shared-backup/20261222-232240",
	} {
		if _, err := database.UpsertWorkspace(db.WorkspaceWrite{
			Name: name,
			Path: &targetDir,
		}); err != nil {
			t.Fatalf("upsert workspace %q: %v", name, err)
		}
	}

	// 将 CwdWorkspaceRoots 临时指向 tmp，模拟父目录 codex-client-shared-backup 位于项目根下
	origRoots := CwdWorkspaceRoots
	CwdWorkspaceRoots = []string{tmp}
	defer func() { CwdWorkspaceRoots = origRoots }()

	cfg := loadTestCfg()
	cfg.BaseDir = tmp
	cfg.WorkspaceDir = filepath.Join(tmp, "agent_workspace")
	e := &Engine{cfg: cfg, database: database}

	// 1. 纯名命中（即使正文提到父目录名 codex-client-shared-backup，也不得落到父目录）
	taskPlain := "[workspace: codex-shared-backup-20261222]\n请续接 codex-client-shared-backup 相关任务"
	if got := e.ResolveCwd("codebuddy", taskPlain, "sess-1", ""); got != targetDir {
		t.Fatalf("纯名命中期望 %q，实际 %q", targetDir, got)
	}

	// 2. 含斜杠注册名命中
	taskSlash := "[workspace: codex-client-shared-backup/20261222-232240]\n继续处理"
	if got := e.ResolveCwd("codebuddy", taskSlash, "sess-1", ""); got != targetDir {
		t.Fatalf("斜杠名命中期望 %q，实际 %q", targetDir, got)
	}

	// 3. 未命中台账：保留兼容旧行为（无其他路径/关键词时回落会话专属目录）
	taskMiss := "[workspace: not-registered-ws]\n普通任务文本"
	wantFallback := filepath.Join(cfg.WorkspaceDir, "sess-miss")
	if got := e.ResolveCwd("codebuddy", taskMiss, "sess-miss", ""); got != wantFallback {
		t.Fatalf("未命中期望回落会话目录 %q，实际 %q", wantFallback, got)
	}
}
