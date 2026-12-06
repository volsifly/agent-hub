package hookrunner

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"xiaoman/internal/cliproc"
)

// writeMetaFile 把 Meta 落成 meta.json（Main 的入口格式）。
func writeMetaFile(t *testing.T, dir string, meta *Meta) string {
	t.Helper()
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, fmt.Sprintf("%d.meta.json", meta.RunID))
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// agent 自报模式（pi 扩展）：侧车命中时 runner 不代发完成事件，且 exit.json
// 按侧车真实状态纠偏——CLI 退出码 0 但模型失败 → failed，不再误记 done。
func TestHookRunnerAgentSelfReportSkipsPostAndCorrectsExit(t *testing.T) {
	t.Setenv("AGENT_HUB_DB", filepath.Join(t.TempDir(), "db.sqlite3"))
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	dir := t.TempDir()
	// fake CLI：退出码 0（模拟 pi 模型失败仍返回 0 的行为）
	cliScript := filepath.Join(dir, "fakecli.sh")
	if err := os.WriteFile(cliScript, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	resultPath := filepath.Join(dir, "77.agent-result.json")
	sidecar := `{"run_id":77,"status":"failed","exit_code":1,"error":"模型调用失败","duration_ms":1500}`
	if err := os.WriteFile(resultPath, []byte(sidecar), 0o644); err != nil {
		t.Fatal(err)
	}
	meta := &Meta{
		RunID: 77, SessionID: "default",
		Argv: []string{"/bin/sh", "-c", "exit 0"},
		Cwd:  dir, LogPath: filepath.Join(dir, "77.log"), ExitPath: filepath.Join(dir, "77.exit.json"),
		Timeout: 10, HookURL: server.URL + "/api/events",
		RetryTimes: 1, RetryIntv: 0,
		ReportMode: "agent_self_report", ResultPath: resultPath,
		Payload: map[string]any{"agent": "pi", "label": "Pi CLI", "task_id": "t-77"},
	}
	metaPath := writeMetaFile(t, dir, meta)
	if code := Main(metaPath); code != 0 {
		t.Fatalf("Main 返回 %d，期望 0", code)
	}
	if got := posts.Load(); got != 0 {
		t.Fatalf("agent 自报模式下 runner 不应代发完成事件，实际 POST %d 次", got)
	}
	exitInfo := cliproc.ReadJSON(filepath.Join(dir, "77.exit.json"))
	if s, _ := exitInfo["status"].(string); s != "failed" {
		t.Fatalf("exit.json status=%v，期望 failed（侧车纠偏，退出码 0 不得记 done）", exitInfo["status"])
	}
	if ec, _ := exitInfo["exit_code"].(float64); int64(ec) != 1 {
		t.Fatalf("exit.json exit_code=%v，期望 1", exitInfo["exit_code"])
	}
	if e, _ := exitInfo["error"].(string); e != "模型调用失败" {
		t.Fatalf("exit.json error=%v，期望 模型调用失败", exitInfo["error"])
	}
	if dms, _ := exitInfo["duration_ms"].(float64); int64(dms) != 1500 {
		t.Fatalf("exit.json duration_ms=%v，期望 1500（侧车值）", exitInfo["duration_ms"])
	}
	// 不写 hook.json：完成事件由 agent 侧上报，对账以心跳失联兜底，避免抢跑收尾
	if _, err := os.Stat(cliproc.Artifact(metaPath, "hook.json")); err == nil {
		t.Fatal("自报模式下 runner 不应写 hook.json")
	}
}

// agent 自报模式：侧车状态 done → exit.json 记 done，runner 仍不代发。
func TestHookRunnerAgentSelfReportDoneSidecar(t *testing.T) {
	t.Setenv("AGENT_HUB_DB", filepath.Join(t.TempDir(), "db.sqlite3"))
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	dir := t.TempDir()
	resultPath := filepath.Join(dir, "78.agent-result.json")
	if err := os.WriteFile(resultPath, []byte(
		`{"run_id":78,"status":"done","exit_code":0,"error":null,"duration_ms":900}`), 0o644); err != nil {
		t.Fatal(err)
	}
	meta := &Meta{
		RunID: 78, SessionID: "default",
		Argv: []string{"/bin/sh", "-c", "exit 0"},
		Cwd:  dir, LogPath: filepath.Join(dir, "78.log"), ExitPath: filepath.Join(dir, "78.exit.json"),
		Timeout: 10, HookURL: server.URL + "/api/events",
		RetryTimes: 1, RetryIntv: 0,
		ReportMode: "agent_self_report", ResultPath: resultPath,
		Payload: map[string]any{"agent": "pi"},
	}
	metaPath := writeMetaFile(t, dir, meta)
	if code := Main(metaPath); code != 0 {
		t.Fatalf("Main 返回 %d，期望 0", code)
	}
	if got := posts.Load(); got != 0 {
		t.Fatalf("侧车命中时 runner 不应代发，实际 POST %d 次", got)
	}
	exitInfo := cliproc.ReadJSON(filepath.Join(dir, "78.exit.json"))
	if s, _ := exitInfo["status"].(string); s != "done" {
		t.Fatalf("exit.json status=%v，期望 done", exitInfo["status"])
	}
}

// agent 自报模式：侧车缺失（扩展未安装/POST 重试耗尽）→ runner 不读退出码代发
// （POST-only 设计铁律：完成通知唯一来源是 pi 扩展主动 POST），完成事件等待
// agent POST、收尾靠心跳失联对账；exit.json 仍保留观察数据。
func TestHookRunnerNoFallbackWithoutSidecar(t *testing.T) {
	t.Setenv("AGENT_HUB_DB", filepath.Join(t.TempDir(), "db.sqlite3"))
	oldGrace := agentResultGrace
	agentResultGrace = 150 * time.Millisecond
	t.Cleanup(func() { agentResultGrace = oldGrace })
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	dir := t.TempDir()
	meta := &Meta{
		RunID: 79, SessionID: "default",
		Argv: []string{"/bin/sh", "-c", "exit 0"},
		Cwd:  dir, LogPath: filepath.Join(dir, "79.log"), ExitPath: filepath.Join(dir, "79.exit.json"),
		Timeout: 10, HookURL: server.URL + "/api/events",
		RetryTimes: 1, RetryIntv: 0,
		ReportMode: "agent_self_report", ResultPath: filepath.Join(dir, "79.agent-result.json"),
		Payload: map[string]any{"agent": "pi"},
	}
	metaPath := writeMetaFile(t, dir, meta)
	if code := Main(metaPath); code != 0 {
		t.Fatalf("Main 返回 %d，期望 0", code)
	}
	if got := posts.Load(); got != 0 {
		t.Fatalf("侧车缺失时按 POST-only 设计不应代发，实际 POST %d 次", got)
	}
	if _, err := os.Stat(cliproc.Artifact(metaPath, "hook.json")); err == nil {
		t.Fatal("侧车缺失不代发时不应写 hook.json")
	}
	exitInfo := cliproc.ReadJSON(filepath.Join(dir, "79.exit.json"))
	if exitInfo == nil || exitInfo["status"] == nil {
		t.Fatalf("exit.json 应保留观察数据，得到 %v", exitInfo)
	}
}

// 非 agent 自报模式（codex/omp 等）：行为不变，仍由 runner 代发。
func TestHookRunnerLegacyPostUnchanged(t *testing.T) {
	t.Setenv("AGENT_HUB_DB", filepath.Join(t.TempDir(), "db.sqlite3"))
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	dir := t.TempDir()
	meta := &Meta{
		RunID: 80, SessionID: "default",
		Argv: []string{"/bin/sh", "-c", "exit 0"},
		Cwd:  dir, LogPath: filepath.Join(dir, "80.log"), ExitPath: filepath.Join(dir, "80.exit.json"),
		Timeout: 10, HookURL: server.URL + "/api/events",
		RetryTimes: 1, RetryIntv: 0,
		Payload: map[string]any{"agent": "codex"},
	}
	metaPath := writeMetaFile(t, dir, meta)
	if code := Main(metaPath); code != 0 {
		t.Fatalf("Main 返回 %d，期望 0", code)
	}
	if got := posts.Load(); got != 1 {
		t.Fatalf("legacy 模式应代发 1 次，实际 %d 次", got)
	}
}

// waitForAgentResult：命中 / 缺失 / 宽限窗口行为。
func TestWaitForAgentResult(t *testing.T) {
	dir := t.TempDir()
	if res := waitForAgentResult("", time.Millisecond); res != nil {
		t.Fatalf("空路径应返回 nil，得到 %+v", res)
	}
	if res := waitForAgentResult(filepath.Join(dir, "missing.json"), 50*time.Millisecond); res != nil {
		t.Fatalf("缺失文件应返回 nil，得到 %+v", res)
	}
	p := filepath.Join(dir, "ok.agent-result.json")
	if err := os.WriteFile(p, []byte(`{"run_id":1,"status":"failed","exit_code":1,"error":"x"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	res := waitForAgentResult(p, time.Second)
	if res == nil || res.Status != "failed" || res.Error != "x" || res.RunID != 1 {
		t.Fatalf("侧车解析失败: %+v", res)
	}
	bad := filepath.Join(dir, "bad.agent-result.json")
	if err := os.WriteFile(bad, []byte("not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res := waitForAgentResult(bad, 50*time.Millisecond); res != nil {
		t.Fatalf("损坏侧车应按缺失处理，得到 %+v", res)
	}
}

func TestFinishStatusValid(t *testing.T) {
	for _, s := range []string{"done", "failed", "timeout", "interrupted", "terminated", "canceled"} {
		if !finishStatusValid(s) {
			t.Errorf("%q 应为合法终态", s)
		}
	}
	for _, s := range []string{"", "ok", "running", "DONE "} {
		if finishStatusValid(s) {
			t.Errorf("%q 不应为合法终态", s)
		}
	}
}
