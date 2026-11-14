// workspaces_test.go workspaces.task_file：迁移幂等、upsert 语义、
// 系统提示台账的任务说明摘要注入与预算控制。
package db

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xiaoman/internal/wstask"
)

// TestWorkspaceTaskFileMigrationFromLegacy 旧库（无 task_file 列）升级：
// 列自动补齐、旧数据完整保留、task_file 为空串（读取侧按默认 TASK.md 解析）；
// InitSchema 重复执行幂等。
func TestWorkspaceTaskFileMigrationFromLegacy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.sqlite3")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	legacyDDL := `CREATE TABLE workspaces (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE,
		path TEXT NOT NULL,
		summary TEXT NOT NULL DEFAULT '',
		agents TEXT NOT NULL DEFAULT '',
		last_task TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL
	)`
	if _, err := raw.Exec(legacyDDL); err != nil {
		t.Fatalf("legacy ddl: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO workspaces(name,path,summary,agents,last_task,updated_at)
		VALUES('旧工作区','/tmp/legacy','用途','codex','最近任务','2026-01-01T00:00:00')`); err != nil {
		t.Fatalf("legacy seed: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw: %v", err)
	}

	database, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatalf("migrate #1: %v", err)
	}
	// 幂等：重复执行迁移不报错
	if err := database.InitSchema(); err != nil {
		t.Fatalf("migrate #2 (idempotent): %v", err)
	}
	// 旧数据保留，task_file 默认空 → 读取侧解析为默认 TASK.md
	rows, err := database.ListWorkspaces()
	if err != nil || len(rows) != 1 {
		t.Fatalf("list after migrate: %v %+v", err, rows)
	}
	w := rows[0]
	if w.Name != "旧工作区" || w.Path != "/tmp/legacy" || w.Summary != "用途" ||
		w.Agents != "codex" || w.LastTask != "最近任务" || w.UpdatedAt != "2026-01-01T00:00:00" {
		t.Fatalf("legacy row altered: %+v", w)
	}
	if w.TaskFile != "" {
		t.Fatalf("task_file should default to empty, got %q", w.TaskFile)
	}
	if got := wstask.FileName(w.TaskFile); got != wstask.DefaultFileName {
		t.Fatalf("empty task_file should resolve to default, got %q", got)
	}
}

// TestWorkspaceTaskFileUpsertSemantics task_file 覆盖/留空保留/新记录默认。
func TestWorkspaceTaskFileUpsertSemantics(t *testing.T) {
	database := openTestDB(t)
	dir := t.TempDir()
	// 新记录：task_file 留空 → 存空串（读取侧默认 TASK.md）
	w, err := database.UpsertWorkspace("A", dir, "s", "ag", "lt", "")
	if err != nil || w.TaskFile != "" {
		t.Fatalf("default task_file: %+v err=%v", w, err)
	}
	// 覆盖为自定义文件名
	if w, err = database.UpsertWorkspace("A", dir, "", "", "", "NOTES.md"); err != nil || w.TaskFile != "NOTES.md" {
		t.Fatalf("override task_file: %+v err=%v", w, err)
	}
	// 再留空 → 保留原值（与 summary/agents/last_task 语义一致）
	if w, err = database.UpsertWorkspace("A", dir, "新用途", "", "", ""); err != nil || w.TaskFile != "NOTES.md" {
		t.Fatalf("empty keeps previous: %+v err=%v", w, err)
	}
	if w.Summary != "新用途" {
		t.Fatalf("summary update lost: %+v", w)
	}
	// 其他字段更新不得破坏 path 等
	if w.Path != filepath.Clean(dir) {
		t.Fatalf("path changed unexpectedly: %q", w.Path)
	}
}

// TestPromptSectionWithTaskDigest 台账段带任务说明摘要（实时回调取数），
// 缺失标注「无」，总长受 limit 约束，超出预算的行丢弃并提示用工具查询。
func TestPromptSectionWithTaskDigest(t *testing.T) {
	database := openTestDB(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, wstask.DefaultFileName),
		[]byte("# 任务说明\n- 先跑 go test\n- 再提交"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := database.UpsertWorkspace("有说明区", dir, "用途A", "", "", ""); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if _, err := database.UpsertWorkspace("无说明区", filepath.Join(t.TempDir(), "empty"), "", "", "", ""); err != nil {
		t.Fatalf("upsert2: %v", err)
	}
	digest := func(w Workspace) string {
		c, exists, err := wstask.Read(w.Path, w.TaskFile)
		if err != nil || !exists {
			return ""
		}
		return wstask.Summary(c, wstask.DigestRunes)
	}
	section := database.PromptSection(1500, digest)
	if !strings.Contains(section, "有说明区") || !strings.Contains(section, "先跑 go test") {
		t.Fatalf("section should contain workspace + task digest: %s", section)
	}
	if !strings.Contains(section, "无说明区") || !strings.Contains(section, "任务说明: 无") {
		t.Fatalf("missing digest should be marked 无: %s", section)
	}
	if len([]rune(section)) > 1500 {
		t.Fatalf("section exceeds budget: %d", len([]rune(section)))
	}
	// 实时性：改磁盘文件后，同一条目摘要立即变化（不缓存）
	if err := os.WriteFile(filepath.Join(dir, wstask.DefaultFileName),
		[]byte("# 任务说明\n- 改为先跑 lint"), 0o644); err != nil {
		t.Fatal(err)
	}
	section2 := database.PromptSection(1500, digest)
	if !strings.Contains(section2, "先跑 lint") {
		t.Fatalf("digest should reflect latest disk content: %s", section2)
	}
	// nil digest：不读文件，行内标注「无」
	sectionNil := database.PromptSection(1500, nil)
	if !strings.Contains(sectionNil, "任务说明: 无") {
		t.Fatalf("nil digest should mark 无: %s", sectionNil)
	}
}

// TestPromptSectionBudgetManyWorkspaces 工作区很多时台账总长不超预算，
// 并提示用 list_workspaces / find_workspace 查询其余。
func TestPromptSectionBudgetManyWorkspaces(t *testing.T) {
	database := openTestDB(t)
	dir := t.TempDir()
	longSummary := strings.Repeat("用", 200)
	for i := 0; i < 60; i++ {
		if _, err := database.UpsertWorkspace(fmt.Sprintf("ws-%02d", i), dir, longSummary, "", "", ""); err != nil {
			t.Fatalf("upsert %d: %v", i, err)
		}
	}
	section := database.PromptSection(1500, nil)
	if len([]rune(section)) > 1500 {
		t.Fatalf("section exceeds budget: %d", len([]rune(section)))
	}
	if !strings.Contains(section, "更多工作区") {
		t.Fatalf("overflow note missing: %s", section)
	}
}
