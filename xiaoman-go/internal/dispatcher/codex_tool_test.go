package dispatcher

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/cloudwego/eino/components/tool/utils"
)

// run_codex 工具参数契约：session_id（CLI 会话/线程 id，直接续接既有对话）
// 为可选参数，与 session_key 同传时以 session_id 优先（优先级写在工具说明里）。
func TestCodexToolSessionIDArg(t *testing.T) {
	var got dispatchArgs
	tool, err := utils.InferTool("run_codex", "Codex", func(_ context.Context, args dispatchArgs) (string, error) {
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
	if _, ok := schema.Properties.Get("session_id"); !ok {
		j, _ := json.Marshal(schema)
		t.Fatalf("run_codex 缺少 session_id 参数: %s", j)
	}
	if slices.Contains(schema.Required, "session_id") {
		t.Fatalf("session_id 应为可选参数")
	}
	const sid = "01a1e234-94ac-7800-ad0a-6b333c9922fa"
	if _, err := tool.InvokableRun(t.Context(),
		`{"task":"接着上个会话继续","session_id":"`+sid+`","session_key":"k"}`); err != nil {
		t.Fatal(err)
	}
	if got.SessionID != sid || got.SessionKey != "k" {
		t.Fatalf("session_id 未随参数解析: %+v", got)
	}
}
