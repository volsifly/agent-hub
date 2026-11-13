package dispatcher

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/cloudwego/eino/components/tool/utils"
)

func TestOpenCodeToolModelIsOptional(t *testing.T) {
	var got openCodeDispatchArgs
	tool, err := utils.InferTool("run_opcnode", "OpenCode", func(_ context.Context, args openCodeDispatchArgs) (string, error) {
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
		t.Fatalf("expected an optional model property: %s", j)
	}
	if _, err := tool.InvokableRun(t.Context(), `{"task":"test","model":"moss/nex-n2.6"}`); err != nil {
		t.Fatal(err)
	}
	if got.Task != "test" || got.Model != "moss/nex-n2.6" {
		t.Fatalf("incorrect tool arguments: %+v", got)
	}
	if _, err := tool.InvokableRun(t.Context(), `{"task":"test"}`); err != nil || got.Model != "" {
		t.Fatalf("omitting model should work: model=%q err=%v", got.Model, err)
	}
}
