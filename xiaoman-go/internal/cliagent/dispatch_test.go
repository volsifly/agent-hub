package cliagent

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xiaoman/internal/db"
)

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
