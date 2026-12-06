// pi_test.go：run_pi 工具在 tools schema 里可见、model 可选；
// 系统提示包含 run_pi，且不再残留「omp 与 opcnode 同一套 GLM 模型」的旧表述。
package dispatcher

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/tool/utils"

	"xiaoman/internal/config"
)

// TestRunPiToolInSchema 验证 run_pi 已注册到工具表，model 为可选参数，
// 省略 model 与显式传模型都可用（显式模型走 pi 本体 --model）。
func TestRunPiToolInSchema(t *testing.T) {
	d := newOmpTestDispatcher(t, &config.Config{})
	_, names := d.buildTools(HandleRequest{})
	if !slices.Contains(names, "run_pi") {
		t.Fatalf("run_pi 不在 tools schema: %v", names)
	}

	var got piDispatchArgs
	tool, err := utils.InferTool("run_pi", "pi", func(_ context.Context, args piDispatchArgs) (string, error) {
		got = args
		return "", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	info, err := tool.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	schema, err := info.ParamsOneOf.ToJSONSchema()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := schema.Properties.Get("model"); !ok || slices.Contains(schema.Required, "model") {
		j, _ := json.Marshal(schema)
		t.Fatalf("run_pi 的 model 应为可选属性: %s", j)
	}
	const model = "zai-coding-cn/glm-5.3-flash"
	if _, err := tool.InvokableRun(t.Context(),
		`{"task":"test","model":"`+model+`"}`); err != nil {
		t.Fatal(err)
	}
	if got.Task != "test" || got.Model != model {
		t.Fatalf("run_pi 参数错误: %+v", got)
	}
	if _, err := tool.InvokableRun(t.Context(), `{"task":"test"}`); err != nil || got.Model != "" {
		t.Fatalf("省略 model 应可用: model=%q err=%v", got.Model, err)
	}
}

// TestSystemPromptMentionsPi 系统提示应包含 run_pi 的派发说明。
func TestSystemPromptMentionsPi(t *testing.T) {
	d := newOmpTestDispatcher(t, &config.Config{ACPDefaultAgent: "omp"})
	prompt := d.systemPrompt()
	if !strings.Contains(prompt, "run_pi") {
		t.Fatal("系统提示未包含 run_pi")
	}
	if strings.Contains(prompt, "同一套 GLM 模型") {
		t.Fatal("系统提示仍残留 omp/opcnode 同一套 GLM 模型的旧表述")
	}
}
