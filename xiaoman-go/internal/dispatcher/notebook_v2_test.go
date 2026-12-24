package dispatcher

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xiaoman/internal/config"
	"xiaoman/internal/notebook"
)

func TestNotebookV2(t *testing.T) {
	dir := t.TempDir()
	d := &Dispatcher{cfg: &config.Config{NotebookDir: dir}}
	ctx := t.Context()
	a := notebookWriteArgs{TopicKey: "demo", Title: "测试", Status: "done", Mode: "append", Summary: "新条目", TaskRef: "hidden-A"}
	write := func() {
		t.Helper()
		if msg, err := d.notebookWrite(ctx, a); err != nil || !strings.Contains(msg, "已记入") {
			t.Fatal(msg, err)
		}
	}
	read := func(path string) string {
		t.Helper()
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	path := filepath.Join(dir, "demo.md")
	if err := os.WriteFile(path, []byte("# 测试\n\n## 结论\n> 旧结论\n\n## 2020-01-01\n旧条目"), 0644); err != nil {
		t.Fatal(err)
	}
	write()
	old := read(path)
	if !strings.Contains(old, "新条目") || !strings.Contains(old, "旧结论") || !strings.Contains(old, "旧条目") || strings.Index(old, "旧结论") > strings.Index(old, "新条目") || strings.Index(old, "新条目") > strings.Index(old, "旧条目") {
		t.Fatal(old)
	}
	body := "## 结论（整个事项级）\n> 已完成\n\n## 关键进展\n### 2026-12-23 完成\n\n## 决策与坑\n- 去重\n\n## 附录：技术信息\n- demo"
	a.Mode = ""
	a.Summary = "---\nstatus: error\n---\n# 测试\n\n" + body
	write()
	if got := read(path); got != "---\nstatus: done\n---\n# 测试\n\n"+body+"\n" {
		t.Fatal(got)
	}
	files, err := filepath.Glob(filepath.Join(dir, ".backup", "demo-*.md"))
	if err != nil || len(files) != 1 || read(files[0]) != old {
		t.Fatal(files, err)
	}
	a.TaskRef = "hidden-B"
	write()
	list, err := d.notebookList(ctx, notebookListArgs{})
	prompt := d.notebookTopicsPromptSection()
	for _, out := range []string{list, prompt} {
		if err != nil || !strings.Contains(out, "demo") || strings.Contains(out, "hidden-") {
			t.Fatal(out, err)
		}
	}
	store := notebook.NewStore(dir)
	if _, err := store.Archive("demo"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Restore("demo"); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"demo": `["hidden-A","hidden-B"]`, "missing": "[]"} {
		got, err := d.notebookTaskIndex(ctx, notebookTaskIndexArgs{TopicKey: key})
		if err != nil || got != want {
			t.Fatal(got, err)
		}
	}
}
