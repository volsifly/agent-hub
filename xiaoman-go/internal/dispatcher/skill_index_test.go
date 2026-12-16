package dispatcher

// 迁移到 eino 原生 skill 后，本文件验证：
//  1. 自研 system prompt 索引与 read_skill 已移除（正文不进系统提示）；
//  2. 原生 skill.Backend 的 List 只返回 name/description，Get 才返回全文；
//  3. 框架 skill.NewMiddleware 的 BeforeAgent 注入 skill 工具，Info 只暴露
//     <available_skills> 名称/描述，InvokableRun 被调用时才加载 SKILL.md 全文。

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/middlewares/skill"
	"github.com/cloudwego/eino/components/tool"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
)

const (
	skillFrontmatter  = "---\nname: demo-skill\ndescription: 演示用 skill：处理 demo 类任务时必读。\n---\n"
	skillBodySentinel = "SENTINEL_SKILL_BODY_ONLY_LOADED_ON_DEMAND"
)

func newNativeSkillTestDispatcher(t *testing.T, skillsDir string) *Dispatcher {
	t.Helper()
	dir := t.TempDir()
	database, err := db.Open(filepath.Join(dir, "t.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		DataDir:         dir,
		MemoryPath:      filepath.Join(dir, "memory.md"),
		AgentsMdPath:    filepath.Join(dir, "AGENTS.md"),
		CustomSkillsDir: skillsDir,
	}
	return &Dispatcher{cfg: cfg, database: database}
}

func writeTestSkill(t *testing.T, skillsDir, name string) {
	t.Helper()
	dir := filepath.Join(skillsDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := skillFrontmatter + "\n# Demo\n\n" + skillBodySentinel + "\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestNativeSkillBackendListGet(t *testing.T) {
	skillsDir := t.TempDir()
	writeTestSkill(t, skillsDir, "demo-skill")

	b := newNativeSkillBackend(skillsDir)
	matters, err := b.List(t.Context())
	if err != nil || len(matters) != 1 {
		t.Fatalf("List()=%v err=%v", matters, err)
	}
	if matters[0].Name != "demo-skill" || !strings.Contains(matters[0].Description, "演示用 skill") {
		t.Fatalf("frontmatter 不符: %+v", matters[0])
	}
	// FrontMatter 不含正文。
	if strings.Contains(matters[0].Description, skillBodySentinel) {
		t.Fatal("List 的 description 泄漏了 skill 正文")
	}

	// Get 才返回全文。
	s, err := b.Get(t.Context(), "demo-skill")
	if err != nil || !strings.Contains(s.Content, skillBodySentinel) {
		t.Fatalf("Get() 未返回全文: err=%v content=%q", err, s.Content)
	}
	if !strings.Contains(s.BaseDirectory, "demo-skill") {
		t.Fatalf("BaseDirectory 错误: %q", s.BaseDirectory)
	}
	if _, err := b.Get(t.Context(), "missing"); err == nil {
		t.Fatal("Get 未知 skill 应报错")
	}
}

func TestSystemPromptHasNoSkillIndex(t *testing.T) {
	skillsDir := t.TempDir()
	writeTestSkill(t, skillsDir, "demo-skill")
	d := newNativeSkillTestDispatcher(t, skillsDir)
	prompt := d.systemPrompt()
	for _, banned := range []string{skillBodySentinel, "read_skill", "可用 Skills（自建"} {
		if strings.Contains(prompt, banned) {
			t.Fatalf("系统提示仍残留自研 skill 机制: %q", banned)
		}
	}
}

func TestNativeSkillMiddlewareLoadsOnDemand(t *testing.T) {
	ctx := context.Background()
	skillsDir := t.TempDir()
	writeTestSkill(t, skillsDir, "demo-skill")

	handler, err := skill.NewMiddleware(ctx, &skill.Config{
		Backend: newNativeSkillBackend(skillsDir),
	})
	if err != nil {
		t.Fatal(err)
	}

	// 框架在 BeforeAgent 把 skill 工具注入 runCtx.Tools，并追加渐进式展示说明。
	runCtx := &adk.ChatModelAgentContext{Instruction: "base instruction"}
	_, rc, err := handler.BeforeAgent(ctx, runCtx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rc.Instruction, "progressive disclosure") && !strings.Contains(rc.Instruction, "渐进式展示") {
		t.Fatalf("BeforeAgent 未注入 skill 使用说明: %q", rc.Instruction)
	}
	var skillTool tool.BaseTool
	for _, ct := range rc.Tools {
		info, ierr := ct.Info(ctx)
		if ierr == nil && info.Name == "skill" {
			skillTool = ct
			break
		}
	}
	if skillTool == nil {
		t.Fatal("BeforeAgent 未注入 skill 工具")
	}

	// Info 里的 <available_skills> 只有名称 + 描述，不含正文。
	info, err := skillTool.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(info.Desc, "<available_skills>") || !strings.Contains(info.Desc, "demo-skill") {
		t.Fatalf("skill 工具描述缺少索引: %q", info.Desc)
	}
	if strings.Contains(info.Desc, skillBodySentinel) {
		t.Fatal("skill 工具描述泄漏了正文（应为按需加载）")
	}

	// 只有模型调用 skill(name) 时，InvokableRun 才加载并返回正文。
	inv, ok := skillTool.(tool.InvokableTool)
	if !ok {
		t.Fatal("skill 工具应实现 InvokableTool")
	}
	out, err := inv.InvokableRun(ctx, `{"skill":"demo-skill"}`)
	if err != nil || !strings.Contains(out, skillBodySentinel) {
		t.Fatalf("skill 工具未按需加载正文: err=%v out=%q", err, out)
	}
}
