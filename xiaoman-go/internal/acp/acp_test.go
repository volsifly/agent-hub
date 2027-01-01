package acp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testModel = "moss/nex-n2.6"
const defaultTestModel = "provider/default"

// cleanTestEnv 过滤掉宿主环境中的 XIAOMAN_* 变量（如派发 run 注入的
// XIAOMAN_RUN_ID / XIAOMAN_HOOK_URL / XIAOMAN_RESULT_PATH），防止测试子进程
// 误将假 ACP 用例的事件上报到真实调度器或覆写真实 run 的侧车文件。
func cleanTestEnv(extra ...string) []string {
	env := make([]string, 0, len(os.Environ())+len(extra))
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "XIAOMAN_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, extra...)
}

func TestRunModelSelection(t *testing.T) {
	for _, tc := range []struct {
		name, model, resume, wantModel, wantFailure string
	}{
		{name: "no override"},
		{name: "new session", model: testModel, wantModel: testModel},
		{name: "resumed session", model: testModel, resume: "ses_test", wantModel: testModel},
		{name: "model rejected", model: testModel, wantModel: defaultTestModel, wantFailure: "unsupported model"},
		{name: "missing readback", model: testModel, wantModel: "未能确认"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestACPTestProcess$")
			cmd.Stdin = strings.NewReader("test prompt")
			cwd := t.TempDir()
			cmd.Env = cleanTestEnv("XIAOMAN_ACP_TEST_PHASE=client", "XIAOMAN_ACP_TEST_CASE="+tc.name,
				"XIAOMAN_ACP_TEST_MODEL="+tc.model, "XIAOMAN_ACP_TEST_RESUME="+tc.resume, "XIAOMAN_ACP_TEST_CWD="+cwd)
			b, err := cmd.CombinedOutput()
			out := string(b)
			if err != nil || !strings.Contains(out, "stopReason=end_turn") {
				t.Fatalf("prompt did not finish: %v\n%s", err, out)
			}
			// 启动日志必须打印最终解析后的绝对 cwd
			if !strings.Contains(out, "cwd="+cwd) {
				t.Fatalf("startup log missing absolute cwd %s: %s", cwd, out)
			}
			if tc.model == "" {
				if strings.Contains(out, "请求模型：") || strings.Contains(out, "实际生效模型：") {
					t.Fatalf("unrequested model reporting: %s", out)
				}
				return
			}
			_, tail, _ := strings.Cut(out, "stopReason=end_turn")
			if !strings.Contains(tail, "请求模型："+tc.model) || !strings.Contains(tail, "实际生效模型："+tc.wantModel) {
				t.Fatalf("missing model result at end of output: %s", out)
			}
			if tc.wantFailure != "" && (!strings.Contains(out, "WARNING 模型设置失败：") ||
				!strings.Contains(tail, "模型设置失败：") || !strings.Contains(tail, tc.wantFailure)) {
				t.Fatalf("missing rejection warning in result: %s", out)
			}
		})
	}
}

func TestACPTestProcess(t *testing.T) {
	switch os.Getenv("XIAOMAN_ACP_TEST_PHASE") {
	case "client":
		_ = os.Setenv("XIAOMAN_ACP_TEST_PHASE", "agent")
		os.Exit(Run(Options{
			RequireModel: os.Getenv("XIAOMAN_ACP_STRICT") == "1", Cwd: os.Getenv("XIAOMAN_ACP_TEST_CWD"), Model: os.Getenv("XIAOMAN_ACP_TEST_MODEL"),
			Resume: os.Getenv("XIAOMAN_ACP_TEST_RESUME"), Command: os.Args[0],
			AgentArgs: []string{"-test.run=^TestACPTestProcess$"}, InitTimeout: 2 * time.Second, PromptTimeout: 2 * time.Second,
		}))
	case "agent":
		fakeAgent()
		os.Exit(0)
	}
}

func fakeAgent() {
	model := os.Getenv("XIAOMAN_ACP_TEST_MODEL")
	setup := "session/new"
	if os.Getenv("XIAOMAN_ACP_TEST_RESUME") != "" {
		setup = "session/load"
	}
	steps := []string{"initialize", setup}
	if model != "" {
		steps = append(steps, "session/set_config_option")
	}
	steps = append(steps, "session/prompt")
	modelConfig := func(value string) map[string]any {
		return map[string]any{"sessionId": "ses_test", "configOptions": []map[string]any{{"id": "model", "currentValue": value}}}
	}
	scanner := bufio.NewScanner(os.Stdin)
	for _, want := range steps {
		var req struct {
			ID     int
			Method string
			Params map[string]any
		}
		if !scanner.Scan() || json.Unmarshal(scanner.Bytes(), &req) != nil || req.Method != want {
			fmt.Fprintf(os.Stderr, "expected %s, got %s\n", want, scanner.Text())
			os.Exit(1)
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		switch want {
		case "initialize":
			reply["result"] = map[string]any{"protocolVersion": 1}
		case "session/new", "session/load":
			reply["result"] = modelConfig(defaultTestModel)
		case "session/set_config_option":
			if req.Params["sessionId"] != "ses_test" || req.Params["configId"] != "model" || req.Params["value"] != model {
				fmt.Fprintln(os.Stderr, "incorrect model parameters")
				os.Exit(1)
			}
			switch os.Getenv("XIAOMAN_ACP_TEST_CASE") {
			case "model rejected":
				reply["error"] = map[string]any{"code": -32602, "message": "unsupported model"}
			case "missing readback":
				reply["result"] = map[string]any{}
			default:
				reply["result"] = modelConfig(model)
			}
		case "session/prompt":
			reply["result"] = map[string]any{"stopReason": "end_turn"}
		}
		_ = json.NewEncoder(os.Stdout).Encode(reply)
	}
	for scanner.Scan() { // wait for the adapter to close stdin
	}
}

// TestAbsPathSingleResolution cwd 单次解析契约（run#242 回归）：
// 相对 --cwd 基于当前进程 cwd 只解析一次；解析出的绝对路径再次解析必须原样直通——
// --resume 复用会话时 argv 携带的已是绝对路径，不得二次叠加成
// …/agent_workspace/default/agent_workspace/default。
func TestAbsPathSingleResolution(t *testing.T) {
	base := t.TempDir()
	t.Chdir(base)
	rel := filepath.Join("agent_workspace", "default")
	once, err := absPath(rel)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(base, "agent_workspace", "default")
	if once != want {
		t.Fatalf("首次解析=%q，期望 %q", once, want)
	}
	// resume 场景：再次解析绝对路径必须不变（不得二次叠加）
	twice, err := absPath(once)
	if err != nil {
		t.Fatal(err)
	}
	if twice != once {
		t.Fatalf("绝对 cwd 被二次叠加: %q -> %q", once, twice)
	}
	// ~/ 展开
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("无法获取 HOME: %v", err)
	}
	got, err := absPath("~/agent_workspace")
	if err != nil {
		t.Fatal(err)
	}
	if got != filepath.Join(home, "agent_workspace") {
		t.Fatalf("~/ 展开=%q，期望 %q", got, filepath.Join(home, "agent_workspace"))
	}
}

// testWriteCloser 用内存缓冲承接 writeMessage 的输出，避免 io.Pipe 同步写阻塞。
type testWriteCloser struct{ *bytes.Buffer }

func (testWriteCloser) Close() error { return nil }

// TestPermissionRequestIDCompatibility 验证权限请求 id 为字符串/数字/缺失时都能回
// selected=allow，且字符串 id 原样回传（JSON-RPC 要求响应 id 与请求 id 同类型同值）。
func TestPermissionRequestIDCompatibility(t *testing.T) {
	params := map[string]any{
		"options": []any{
			map[string]any{"kind": "allow_once", "name": "Allow", "optionId": "allow"},
			map[string]any{"kind": "reject_once", "name": "Deny", "optionId": "deny"},
		},
	}
	cases := []struct {
		name string
		id   any
		want string // 响应 id 的期望 JSON 表示
	}{
		{"string id", "perm-1", `"perm-1"`},
		{"numeric id", float64(7), `7`},
		{"missing id", nil, `null`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := testWriteCloser{&bytes.Buffer{}}
			c := &Connection{stdin: buf, pending: map[int]chan map[string]any{}}
			msg := map[string]any{
				"jsonrpc": "2.0", "method": "session/request_permission", "params": params,
			}
			if tc.id != nil {
				msg["id"] = tc.id
			}
			c.dispatch(msg)
			var got map[string]any
			if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
				t.Fatalf("应答非 JSON (%q): %v", buf.String(), err)
			}
			result, _ := got["result"].(map[string]any)
			outcome, _ := result["outcome"].(map[string]any)
			if outcome["outcome"] != "selected" || outcome["optionId"] != "allow" {
				t.Fatalf("期望 selected=allow，实得 %v（完整应答 %s）", outcome, buf.String())
			}
			b, _ := json.Marshal(got["id"])
			if string(b) != tc.want {
				t.Fatalf("响应 id 应原样回传 %s，实得 %s", tc.want, b)
			}
		})
	}
}

func TestRequireModelStopsBeforePrompt(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestACPTestProcess$")
	cmd.Stdin = strings.NewReader("test prompt")
	cmd.Env = cleanTestEnv("XIAOMAN_ACP_TEST_PHASE=client", "XIAOMAN_ACP_TEST_CASE=model rejected", "XIAOMAN_ACP_STRICT=1", "XIAOMAN_ACP_TEST_MODEL="+testModel, "XIAOMAN_ACP_TEST_CWD="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if err == nil || strings.Contains(string(out), "prompt 已发送") || !strings.Contains(string(out), "unsupported model") {
		t.Fatalf("unexpected result: %v %s", err, out)
	}
}
