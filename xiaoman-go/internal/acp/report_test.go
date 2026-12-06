package acp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// ACP 完成回调契约：派发会话（XIAOMAN_RUN_ID 注入）在任务结束时主动 POST
// agent_completed 到小满事件接口，并写结果侧车文件供 hook-runner 纠偏/跳过代发。
func TestReportPostsCompletionEventAndSidecar(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		bodies = append(bodies, b)
		mu.Unlock()
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	logPath := filepath.Join(dir, "9.log")
	resultPath := filepath.Join(dir, "9.agent-result.json")
	if err := os.WriteFile(logPath, []byte("前文\n[acp] 任务结论：全部完成\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XIAOMAN_RUN_ID", "9")
	t.Setenv("XIAOMAN_AGENT", "opcnode")
	t.Setenv("XIAOMAN_HOOK_URL", srv.URL)
	t.Setenv("XIAOMAN_SESSION_ID", "default")
	t.Setenv("XIAOMAN_TASK_ID", "task-abc")
	t.Setenv("XIAOMAN_LABEL", "OpenCode (opcnode)")
	t.Setenv("XIAOMAN_TASK", "修复完成回报")
	t.Setenv("XIAOMAN_LOG_PATH", logPath)
	t.Setenv("XIAOMAN_EXIT_PATH", filepath.Join(dir, "9.exit.json"))
	t.Setenv("XIAOMAN_RESULT_PATH", resultPath)
	t.Setenv("XIAOMAN_CLI_SESSION_ID", "ses_req")
	t.Setenv("XIAOMAN_SESSION_REUSED", "1")
	t.Setenv("XIAOMAN_MODEL", "moss/nex-n2.6")

	rep := reportContextFromEnv()
	if rep == nil {
		t.Fatal("XIAOMAN_RUN_ID=9 时应解析出上报上下文")
	}
	rep.report("done", "", 0, 65000, "ses_actual")

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("完成事件应恰好 POST 1 次，实际 %d 次", len(bodies))
	}
	body := bodies[0]
	if body["event_name"] != "agent_completed" || body["channel"] != "agent_hook" {
		t.Fatalf("event/channel 错误: %v / %v", body["event_name"], body["channel"])
	}
	if body["source"] != "acp_adapter" {
		t.Fatalf("source=%v，期望 acp_adapter", body["source"])
	}
	payload, _ := body["payload"].(map[string]any)
	if payload == nil {
		t.Fatal("payload 缺失")
	}
	if v, _ := payload["run_id"].(float64); int64(v) != 9 {
		t.Fatalf("payload.run_id=%v，期望 9", payload["run_id"])
	}
	if payload["status"] != "done" || payload["agent"] != "opcnode" {
		t.Fatalf("status/agent 错误: %v / %v", payload["status"], payload["agent"])
	}
	if payload["cli_session_id"] != "ses_actual" {
		t.Fatalf("cli_session_id=%v，期望实际 ACP session id", payload["cli_session_id"])
	}
	if payload["requested_cli_session_id"] != "ses_req" {
		t.Fatalf("requested_cli_session_id=%v，期望请求值", payload["requested_cli_session_id"])
	}
	if tail, _ := payload["output_tail"].(string); tail == "" ||
		!contains(tail, "[acp] 任务结论：全部完成") {
		t.Fatalf("output_tail 应取运行日志尾部，got %q", tail)
	}
	if payload["dedup_key"] != "acp:run:9" {
		t.Fatalf("dedup_key=%v", payload["dedup_key"])
	}

	// 侧车文件：hook-runner 据此纠偏 exit.json 并跳过代发
	raw, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatalf("结果侧车未写入: %v", err)
	}
	var side map[string]any
	if err := json.Unmarshal(raw, &side); err != nil {
		t.Fatal(err)
	}
	if side["status"] != "done" || side["run_id"] != float64(9) {
		t.Fatalf("侧车内容错误: %v", side)
	}
}

// 非派发会话（无 XIAOMAN_RUN_ID）不回报：用户手动跑 xiaoman acp 不产生事件。
func TestReportContextNilWhenNotDispatched(t *testing.T) {
	t.Setenv("XIAOMAN_RUN_ID", "") // 显式清空，排除外部环境残留
	if rep := reportContextFromEnv(); rep != nil {
		t.Fatalf("无 XIAOMAN_RUN_ID 时应返回 nil，got %+v", rep)
	}
}

// 失败路径：stopReason 非 end_turn / 协议错误按 failed 上报，error 带原因。
func TestReportFailureCarriesError(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		bodies = append(bodies, b)
		mu.Unlock()
		w.WriteHeader(200)
	}))
	defer srv.Close()

	dir := t.TempDir()
	t.Setenv("XIAOMAN_RUN_ID", "10")
	t.Setenv("XIAOMAN_AGENT", "omp")
	t.Setenv("XIAOMAN_HOOK_URL", srv.URL)
	t.Setenv("XIAOMAN_SESSION_ID", "default")
	t.Setenv("XIAOMAN_LABEL", "OMP")
	t.Setenv("XIAOMAN_TASK", "t")
	t.Setenv("XIAOMAN_LOG_PATH", filepath.Join(dir, "10.log"))
	t.Setenv("XIAOMAN_EXIT_PATH", filepath.Join(dir, "10.exit.json"))
	t.Setenv("XIAOMAN_RESULT_PATH", filepath.Join(dir, "10.agent-result.json"))

	rep := reportContextFromEnv()
	rep.report("failed", "ACP stopReason=refused", 1, 1000, "ses_f")

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("应 POST 1 次，实际 %d", len(bodies))
	}
	payload := bodies[0]["payload"].(map[string]any)
	if payload["status"] != "failed" || payload["error"] != "ACP stopReason=refused" {
		t.Fatalf("失败上报错误: %v / %v", payload["status"], payload["error"])
	}
	if v, _ := payload["exit_code"].(float64); int64(v) != 1 {
		t.Fatalf("exit_code=%v，期望 1", payload["exit_code"])
	}
}

// 旧版派发方注入相对 result_path（相对小满仓库根），ACP 进程 cwd 是任务目录：
// 必须解析成绝对路径，侧车才能写到 runner 读取的位置（实测 11-21/11-22 多单踩坑）。
func TestResolveHubPathRelativeFromTaskCwd(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "data", "task_runs"), 0o755); err != nil {
		t.Fatal(err)
	}
	taskDir := filepath.Join(root, "work", "some-task")
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatal(err)
	}
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(taskDir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(old) }()

	want := filepath.Join(root, "data", "task_runs", "42.agent-result.json")
	got := resolveHubPath("data/task_runs/42.agent-result.json")
	if got != want {
		t.Fatalf("resolveHubPath=%q，期望 %q", got, want)
	}
	if abs := resolveHubPath(want); abs != want {
		t.Fatalf("绝对路径应原样返回，got %q", abs)
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 ||
		indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
