package dispatcher

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"xiaoman/internal/config"
)

// TestSelfEvolveAgentsDynamic 验证 self_evolve 的可选 agent 动态派生自激活的 run_* 工具：
// 已下线的 opcnode 与显式停用的 agent 均不在列，codex/codebuddy 默认保留。
func TestSelfEvolveAgentsDynamic(t *testing.T) {
	cfg := &config.Config{AgentEnabledOverride: map[string]bool{
		"pi": false, "antigravity": false,
	}}
	d := newOmpTestDispatcher(t, cfg)
	got := d.selfEvolveAgents()
	for _, name := range []string{"codex", "codebuddy"} {
		if !slices.Contains(got, name) {
			t.Fatalf("self_evolve 应保留 %s，实际：%v", name, got)
		}
	}
	for _, name := range []string{"opcnode", "pi", "antigravity"} {
		if slices.Contains(got, name) {
			t.Fatalf("self_evolve 不应包含 %s，实际：%v", name, got)
		}
	}
	// 用户显式点名已下线/停用的 agent → 拒绝并列出当前可用清单。
	text, _ := d.makeSelfEvolve(HandleRequest{})(context.Background(),
		selfEvolveArgs{Goal: "x", Agent: "antigravity"})
	if !strings.Contains(text, "不支持的 agent") || !strings.Contains(text, "当前可用") {
		t.Fatalf("拒绝信息不清晰：%q", text)
	}
}

// TestFileToolsRegisteredInToolList 验证四个文件工具确实进入 buildTools 产物（即 dispatcher
// 每轮发给 LLM 的工具清单）。此前一次 self_evolve 只验证了 handler，没验证注册，
// 导致"build/vet/test 全过但工具清单里根本没有这四个工具"的假成功。此用例堵住该缺口。
func TestFileToolsRegisteredInToolList(t *testing.T) {
	d := newOmpTestDispatcher(t, &config.Config{})
	_, names := d.buildTools(HandleRequest{SessionID: "test"})
	for _, name := range []string{"file_read", "file_write", "file_append", "list_dir"} {
		if !slices.Contains(names, name) {
			t.Fatalf("工具 %q 未出现在 dispatcher 工具清单：%v", name, names)
		}
	}
}

// TestFileToolsWhitelistAndGuards 验证文件工具的绝对路径、白名单、系统关键路径、
// .sync-conflict-* 与写入大小限制。
func TestFileToolsWhitelistAndGuards(t *testing.T) {
	dir := t.TempDir()
	d := &Dispatcher{cfg: &config.Config{
		FileToolRoots:      []string{dir},
		FileToolMaxWriteKB: 1,
	}}
	ctx := context.Background()

	p := filepath.Join(dir, "note.md")
	if text, _ := d.fileWrite(ctx, fileWriteArgs{Path: p, Content: "hello"}); strings.Contains(text, "失败") {
		t.Fatalf("白名单内写入失败：%q", text)
	}
	if text, _ := d.fileRead(ctx, filePathArgs{Path: p}); !strings.Contains(text, "hello") {
		t.Fatalf("读回内容不符：%q", text)
	}
	if text, _ := d.fileAppend(ctx, fileAppendArgs{Path: p, Content: "\nworld"}); strings.Contains(text, "失败") {
		t.Fatalf("追加失败：%q", text)
	}
	if text, _ := d.listDir(ctx, listDirArgs{Path: dir}); !strings.Contains(text, "note.md") {
		t.Fatalf("列目录缺少文件：%q", text)
	}

	cases := []struct {
		name string
		call func() string
		want string
	}{
		{"相对路径", func() string { s, _ := d.fileRead(ctx, filePathArgs{Path: "a.md"}); return s }, "仅接受绝对路径"},
		{"系统关键路径", func() string { s, _ := d.fileRead(ctx, filePathArgs{Path: "/etc/passwd"}); return s }, "系统关键路径"},
		{"越界路径", func() string {
			s, _ := d.fileRead(ctx, filePathArgs{Path: filepath.Join(os.TempDir(), "outside.md")})
			return s
		}, "白名单"},
		{"同步冲突副本", func() string {
			s, _ := d.fileWrite(ctx, fileWriteArgs{Path: filepath.Join(dir, ".sync-conflict-note.md"), Content: "x"})
			return s
		}, "sync-conflict"},
		{"写入超限", func() string {
			s, _ := d.fileWrite(ctx, fileWriteArgs{Path: filepath.Join(dir, "big.md"), Content: strings.Repeat("x", 1025)})
			return s
		}, "超过单次上限"},
	}
	for _, tc := range cases {
		if got := tc.call(); !strings.Contains(got, tc.want) {
			t.Fatalf("%s：期望包含 %q，实际 %q", tc.name, tc.want, got)
		}
	}
}
