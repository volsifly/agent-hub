package acp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const testModel = "moss/nex-n2.6"
const defaultTestModel = "provider/default"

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
			cmd.Env = append(os.Environ(), "XIAOMAN_ACP_TEST_PHASE=client", "XIAOMAN_ACP_TEST_CASE="+tc.name,
				"XIAOMAN_ACP_TEST_MODEL="+tc.model, "XIAOMAN_ACP_TEST_RESUME="+tc.resume, "XIAOMAN_ACP_TEST_CWD="+t.TempDir())
			b, err := cmd.CombinedOutput()
			out := string(b)
			if err != nil || !strings.Contains(out, "stopReason=end_turn") {
				t.Fatalf("prompt did not finish: %v\n%s", err, out)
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
			Cwd: os.Getenv("XIAOMAN_ACP_TEST_CWD"), Model: os.Getenv("XIAOMAN_ACP_TEST_MODEL"),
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
