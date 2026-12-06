// antigravity_test.go：run_antigravity 工具在 tools schema 里可见、model 为可选参数，
// 与 run_omp / run_pi 的参数形态一致（ACP 接入，默认模型跟随 agy 本机配置）。
package dispatcher

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/cloudwego/eino/components/tool/utils"

	"xiaoman/internal/config"
)

// TestRunAntigravityToolInSchema 验证 run_antigravity 已注册到工具表，
// 且 model 为可选属性（省略时沿用 agy 本机默认模型）。
func TestRunAntigravityToolInSchema(t *testing.T) {
	d := newOmpTestDispatcher(t, &config.Config{ACPDefaultAgent: "omp"})
	_, names := d.buildTools(HandleRequest{})
	if !slices.Contains(names, "run_antigravity") {
		t.Fatalf("run_antigravity 不在 tools schema: %v", names)
	}

	var got antigravityDispatchArgs
	tool, err := utils.InferTool("run_antigravity", "Antigravity",
		func(_ context.Context, args antigravityDispatchArgs) (string, error) {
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
		t.Fatalf("run_antigravity 的 model 应为可选属性: %s", j)
	}
	if _, err := tool.InvokableRun(t.Context(),
		`{"task":"test","model":"gemini-4-neon-low"}`); err != nil {
		t.Fatal(err)
	}
	if got.Task != "test" || got.Model != "gemini-4-neon-low" {
		t.Fatalf("run_antigravity 参数错误: %+v", got)
	}
	if _, err := tool.InvokableRun(t.Context(), `{"task":"test"}`); err != nil || got.Model != "" {
		t.Fatalf("省略 model 应可用: model=%q err=%v", got.Model, err)
	}
}
