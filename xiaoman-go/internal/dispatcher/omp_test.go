// omp_test.go：run_omp 工具在 tools schema 里可见、model 可选，
// 以及默认 ACP agent 开关驱动系统提示里的默认工具名（可验证的切换行为）。
package dispatcher

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/tool/utils"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
)

func newOmpTestDispatcher(t *testing.T, cfg *config.Config) *Dispatcher {
	t.Helper()
	dir := t.TempDir()
	if cfg == nil {
		cfg = &config.Config{}
	}
	cfg.DataDir = dir
	cfg.MemoryPath = filepath.Join(dir, "memory.md")
	cfg.AgentsMdPath = filepath.Join(dir, "AGENTS.md")
	cfg.CustomSkillsDir = filepath.Join(dir, "skills")
	database, err := db.Open(filepath.Join(dir, "test.sqlite3"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	return &Dispatcher{cfg: cfg, database: database}
}

// TestRunOmpToolInSchema 验证 run_omp 已注册到工具表、opcnode 仍保留，
// 且 run_omp 的 model 为可选参数（与 run_opcnode 参数形态一致）。
func TestRunOmpToolInSchema(t *testing.T) {
	d := newOmpTestDispatcher(t, &config.Config{ACPDefaultAgent: "omp"})
	_, names := d.buildTools(HandleRequest{})
	if !slices.Contains(names, "run_omp") {
		t.Fatalf("run_omp 不在 tools schema: %v", names)
	}
	if !slices.Contains(names, "run_opcnode") {
		t.Fatalf("run_opcnode 应保留可用: %v", names)
	}

	var got ompDispatchArgs
	tool, err := utils.InferTool("run_omp", "OMP", func(_ context.Context, args ompDispatchArgs) (string, error) {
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
		t.Fatalf("run_omp 的 model 应为可选属性: %s", j)
	}
	if _, err := tool.InvokableRun(t.Context(),
		`{"task":"test","model":"zhipu-coding-plan/glm-5.3-flash"}`); err != nil {
		t.Fatal(err)
	}
	if got.Task != "test" || got.Model != "zhipu-coding-plan/glm-5.3-flash" {
		t.Fatalf("run_omp 参数错误: %+v", got)
	}
	if _, err := tool.InvokableRun(t.Context(), `{"task":"test"}`); err != nil || got.Model != "" {
		t.Fatalf("省略 model 应可用: model=%q err=%v", got.Model, err)
	}
}

// TestSystemPromptDefaultACPAgent 验证默认 ACP agent 开关驱动系统提示里的默认工具名。
func TestSystemPromptDefaultACPAgent(t *testing.T) {
	for _, tc := range []struct{ agent, wantTool string }{
		{"omp", "run_omp"},
		{"opencode", "run_opcnode"},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			d := newOmpTestDispatcher(t, &config.Config{ACPDefaultAgent: tc.agent})
			prompt := d.systemPrompt()
			if strings.Contains(prompt, "{default_acp_agent}") {
				t.Fatal("占位符 {default_acp_agent} 未被替换")
			}
			if !strings.Contains(prompt, "默认 ACP 编码 agent 是 "+tc.wantTool) {
				t.Fatalf("系统提示未使用默认工具 %s", tc.wantTool)
			}
		})
	}
}
