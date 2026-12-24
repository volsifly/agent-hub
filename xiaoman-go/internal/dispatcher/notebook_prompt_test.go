package dispatcher

import (
	"path/filepath"
	"strings"
	"testing"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
	"xiaoman/internal/notebook"
)

func TestSystemPromptIncludesActiveNotebookTopics(t *testing.T) {
	dir := t.TempDir()
	database, err := db.Open(filepath.Join(dir, "t.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}

	nbDir := filepath.Join(dir, "notebook")
	store := notebook.NewStore(nbDir)
	if _, err := store.Append("hongling-401-fix", "鸿灵 401 排查", "已定位根因"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetStatus("hongling-401-fix", "in_progress"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Append("old-archived-topic", "已归档老主题", "已结束"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Archive("old-archived-topic"); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{
		DataDir:      dir,
		MemoryPath:   filepath.Join(dir, "memory.md"),
		AgentsMdPath: filepath.Join(dir, "AGENTS.md"),
		NotebookDir:  nbDir,
	}
	d := &Dispatcher{cfg: cfg, database: database}

	got := d.systemPrompt()
	if !strings.Contains(got, "## 当前记事本主题索引（active，共 1 个") {
		t.Fatalf("系统提示缺少 active 记事本主题索引头：\n%s", got)
	}
	if !strings.Contains(got, "`hongling-401-fix`｜鸿灵 401 排查 [in_progress]") {
		t.Fatalf("系统提示未包含 active 主题详情：\n%s", got)
	}
	if strings.Contains(got, "old-archived-topic") {
		t.Fatalf("系统提示不应包含已归档主题：\n%s", got)
	}
}
