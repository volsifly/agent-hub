// workspaces_test.go workspaces task_desc 入库版：迁移（补 task_desc / 清理旧
// task_file 列）、统一写入口 UpsertWorkspace 的创建/更新/改名/清空/唯一冲突/
// 非法 path 校验、touch_workspace、删除，以及系统提示台账的任务说明摘要注入
// 与预算控制。全部使用临时 SQLite，不触碰真实 workspaces 数据。
package db

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// TestWorkspaceTaskDescMigrationFromLegacy 旧库（无 task_desc 列）升级：
// 列自动补齐、旧数据完整保留、task_desc 默认空串；InitSchema 重复执行幂等。
func TestWorkspaceTaskDescMigrationFromLegacy(t *testing.T) {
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
	rows, err := database.ListWorkspaces()
	if err != nil || len(rows) != 1 {
		t.Fatalf("list after migrate: %v %+v", err, rows)
	}
	w := rows[0]
	if w.Name != "旧工作区" || w.Path != "/tmp/legacy" || w.Summary != "用途" ||
		w.Agents != "codex" || w.LastTask != "最近任务" || w.UpdatedAt != "2026-01-01T00:00:00" {
		t.Fatalf("legacy row altered: %+v", w)
	}
	if w.TaskDesc != "" {
		t.Fatalf("task_desc should default to empty, got %q", w.TaskDesc)
	}
	// 迁移后的旧行可直接写入 task_desc
	if _, err := database.UpsertWorkspace(WorkspaceWrite{
		Name: "旧工作区", TaskDesc: strPtrOrNil("# 新说明")}); err != nil {
		t.Fatalf("upsert task_desc after migrate: %v", err)
	}
	if got, _ := database.GetWorkspaceByName("旧工作区"); got == nil || got.TaskDesc != "# 新说明" {
		t.Fatalf("task_desc not written: %+v", got)
	}
}

// TestWorkspaceTaskFileColumnDropped 上一版（task_file 方案）建的表升级后：
// task_file 列被移除、task_desc 列可用、旧数据保留。
func TestWorkspaceTaskFileColumnDropped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "taskfile.sqlite3")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	oldDDL := `CREATE TABLE workspaces (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE,
		path TEXT NOT NULL,
		summary TEXT NOT NULL DEFAULT '',
		agents TEXT NOT NULL DEFAULT '',
		last_task TEXT NOT NULL DEFAULT '',
		task_file TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL
	)`
	if _, err := raw.Exec(oldDDL); err != nil {
		t.Fatalf("old ddl: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO workspaces(name,path,summary,agents,last_task,task_file,updated_at)
		VALUES('旧区','/tmp/old','用途','','','NOTES.md','2026-01-01T00:00:00')`); err != nil {
		t.Fatalf("old seed: %v", err)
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
		t.Fatalf("migrate: %v", err)
	}
	cols, err := database.tableColumns("workspaces")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cols {
		if c == "task_file" {
			t.Fatalf("legacy task_file column should be dropped, cols=%v", cols)
		}
	}
	hasTaskDesc := false
	for _, c := range cols {
		if c == "task_desc" {
			hasTaskDesc = true
		}
	}
	if !hasTaskDesc {
		t.Fatalf("task_desc column missing after migrate: %v", cols)
	}
	w, err := database.GetWorkspaceByName("旧区")
	if err != nil || w == nil {
		t.Fatalf("legacy row lost: %v %+v", err, w)
	}
	if w.Path != "/tmp/old" || w.TaskDesc != "" {
		t.Fatalf("legacy row altered: %+v", w)
	}
}

// tableColumns 读取表列名（测试断言用）。
func (d *DB) tableColumns(table string) ([]string, error) {
	rows, err := d.conn.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var cid, notNull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// TestUpsertWorkspaceSemantics 统一写入口：创建必填校验、绝对路径校验、
// nil 保留原值 / 非 nil（含空串）覆盖清空、path 更新。
func TestUpsertWorkspaceSemantics(t *testing.T) {
	database := openTestDB(t)

	// name 必填
	if _, err := database.UpsertWorkspace(WorkspaceWrite{Path: strPtrOrNil("/tmp/a")}); err == nil ||
		!strings.Contains(err.Error(), "名称") {
		t.Fatalf("empty name should fail: %v", err)
	}
	// 创建必须提供 path
	if _, err := database.UpsertWorkspace(WorkspaceWrite{Name: "A"}); err == nil ||
		!strings.Contains(err.Error(), "path") {
		t.Fatalf("create without path should fail: %v", err)
	}
	// path 必须为绝对路径
	if _, err := database.UpsertWorkspace(WorkspaceWrite{Name: "A", Path: strPtrOrNil("relative/x")}); err == nil ||
		!strings.Contains(err.Error(), "绝对路径") {
		t.Fatalf("relative path should fail: %v", err)
	}

	w, err := database.UpsertWorkspace(WorkspaceWrite{
		Name: "A", Path: strPtrOrNil("/tmp/a"), Summary: strPtrOrNil("用途A"),
		Agents: strPtrOrNil("codex"), TaskDesc: strPtrOrNil("# 说明"),
	})
	if err != nil || w == nil {
		t.Fatalf("create: %v %+v", err, w)
	}
	if w.Path != "/tmp/a" || w.Summary != "用途A" || w.Agents != "codex" ||
		w.TaskDesc != "# 说明" || w.ID <= 0 {
		t.Fatalf("create row wrong: %+v", w)
	}

	// 按 name 更新：nil 字段保留原值，last_task 覆盖
	w2, err := database.UpsertWorkspace(WorkspaceWrite{Name: "A", LastTask: strPtrOrNil("任务1")})
	if err != nil || w2.LastTask != "任务1" || w2.Summary != "用途A" ||
		w2.TaskDesc != "# 说明" || w2.Path != "/tmp/a" {
		t.Fatalf("update keep/override wrong: %+v err=%v", w2, err)
	}
	// 显式空串清空 summary（LastTask 不受影响）
	empty := ""
	w3, err := database.UpsertWorkspace(WorkspaceWrite{Name: "A", Summary: &empty})
	if err != nil || w3.Summary != "" || w3.LastTask != "任务1" {
		t.Fatalf("explicit clear wrong: %+v err=%v", w3, err)
	}
	// path 更新为另一绝对路径
	w4, err := database.UpsertWorkspace(WorkspaceWrite{Name: "A", Path: strPtrOrNil("/tmp/b")})
	if err != nil || w4.Path != "/tmp/b" {
		t.Fatalf("path update wrong: %+v err=%v", w4, err)
	}
	// 仍是同一行（upsert 不新增）
	rows, _ := database.ListWorkspaces()
	if len(rows) != 1 {
		t.Fatalf("upsert should not create new row: %+v", rows)
	}
}

// TestUpsertWorkspaceRenameAndConflict 按 id 更新/改名、名称唯一冲突、目标不存在。
func TestUpsertWorkspaceRenameAndConflict(t *testing.T) {
	database := openTestDB(t)
	wA, err := database.UpsertWorkspace(WorkspaceWrite{Name: "A", Path: strPtrOrNil("/tmp/a")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.UpsertWorkspace(WorkspaceWrite{Name: "B", Path: strPtrOrNil("/tmp/b")}); err != nil {
		t.Fatal(err)
	}

	// 按 id 改名
	up, err := database.UpsertWorkspace(WorkspaceWrite{ID: wA.ID, Name: "A2"})
	if err != nil || up == nil || up.Name != "A2" {
		t.Fatalf("rename by id: %+v err=%v", up, err)
	}
	if got, _ := database.GetWorkspaceByName("A"); got != nil {
		t.Fatalf("old name should be gone: %+v", got)
	}
	if got, _ := database.GetWorkspaceByName("A2"); got == nil {
		t.Fatal("new name missing")
	}

	// 改名撞已有名称 → ErrWorkspaceNameTaken
	_, err = database.UpsertWorkspace(WorkspaceWrite{ID: wA.ID, Name: "B"})
	if !errors.Is(err, ErrWorkspaceNameTaken) {
		t.Fatalf("rename conflict should be ErrWorkspaceNameTaken: %v", err)
	}

	// 按 id 更新不传 name → 名字保持
	up2, err := database.UpsertWorkspace(WorkspaceWrite{ID: wA.ID, Summary: strPtrOrNil("新用途")})
	if err != nil || up2.Name != "A2" || up2.Summary != "新用途" {
		t.Fatalf("update by id keep name: %+v err=%v", up2, err)
	}

	// 按名 upsert 已存在名称 → 更新同一行而非报错/新增
	up3, err := database.UpsertWorkspace(WorkspaceWrite{Name: "B", Agents: strPtrOrNil("codex")})
	if err != nil || up3 == nil || up3.Agents != "codex" {
		t.Fatalf("upsert existing by name: %+v err=%v", up3, err)
	}
	rows, _ := database.ListWorkspaces()
	if len(rows) != 2 {
		t.Fatalf("row count should stay 2: %+v", rows)
	}

	// 按 id 更新不存在的行 → (nil, nil)
	got, err := database.UpsertWorkspace(WorkspaceWrite{ID: 9999, Summary: strPtrOrNil("x")})
	if got != nil || err != nil {
		t.Fatalf("missing id should return nil,nil: %+v err=%v", got, err)
	}
}

// TestUpsertWorkspaceTaskDescTooLarge task_desc 超过上限拒绝写入。
func TestUpsertWorkspaceTaskDescTooLarge(t *testing.T) {
	database := openTestDB(t)
	big := strings.Repeat("x", MaxTaskDescBytes+1)
	_, err := database.UpsertWorkspace(WorkspaceWrite{
		Name: "A", Path: strPtrOrNil("/tmp/a"), TaskDesc: &big})
	if err == nil || !strings.Contains(err.Error(), "超过上限") {
		t.Fatalf("oversized task_desc should fail: %v", err)
	}
}

// TestGetAndDeleteWorkspace 按 id/名称查询与删除（含重复删除返回 false）。
func TestGetAndDeleteWorkspace(t *testing.T) {
	database := openTestDB(t)
	w, err := database.UpsertWorkspace(WorkspaceWrite{
		Name: "A", Path: strPtrOrNil("/tmp/a"), TaskDesc: strPtrOrNil("# 说明")})
	if err != nil {
		t.Fatal(err)
	}
	byID, err := database.GetWorkspaceByID(w.ID)
	if err != nil || byID == nil || byID.Name != "A" {
		t.Fatalf("get by id: %+v err=%v", byID, err)
	}
	byName, err := database.GetWorkspaceByName("A")
	if err != nil || byName == nil || byName.ID != w.ID {
		t.Fatalf("get by name: %+v err=%v", byName, err)
	}
	if miss, _ := database.GetWorkspaceByName("不存在"); miss != nil {
		t.Fatalf("missing name should be nil: %+v", miss)
	}
	ok, err := database.DeleteWorkspace(w.ID)
	if err != nil || !ok {
		t.Fatalf("delete: %v err=%v", ok, err)
	}
	if got, _ := database.GetWorkspaceByID(w.ID); got != nil {
		t.Fatalf("row should be gone: %+v", got)
	}
	ok2, err := database.DeleteWorkspace(w.ID)
	if err != nil || ok2 {
		t.Fatalf("second delete should be (false,nil): %v err=%v", ok2, err)
	}
}

// TestTouchWorkspace 最近任务更新：summary 非空才同步、缺行报错、参数校验。
func TestTouchWorkspace(t *testing.T) {
	database := openTestDB(t)
	if _, err := database.UpsertWorkspace(WorkspaceWrite{
		Name: "A", Path: strPtrOrNil("/tmp/a"), Summary: strPtrOrNil("用途A")}); err != nil {
		t.Fatal(err)
	}
	w, err := database.TouchWorkspace("A", "任务9", "")
	if err != nil || w.LastTask != "任务9" || w.Summary != "用途A" {
		t.Fatalf("touch keep summary: %+v err=%v", w, err)
	}
	w, err = database.TouchWorkspace("A", "任务10", "新用途")
	if err != nil || w.LastTask != "任务10" || w.Summary != "新用途" {
		t.Fatalf("touch update summary: %+v err=%v", w, err)
	}
	if _, err := database.TouchWorkspace("缺失", "x", ""); err == nil ||
		!strings.Contains(err.Error(), "不存在") {
		t.Fatalf("touch missing should fail: %v", err)
	}
	if _, err := database.TouchWorkspace("A", "", ""); err == nil {
		t.Fatal("empty last_task should fail")
	}
}

// TestPromptSectionWithTaskDigest 台账段带任务说明摘要（实时回调取数），
// 缺失标注「无」，更新后立即反映（无缓存），总长受 limit 约束。
func TestPromptSectionWithTaskDigest(t *testing.T) {
	database := openTestDB(t)
	if _, err := database.UpsertWorkspace(WorkspaceWrite{
		Name: "有说明区", Path: strPtrOrNil("/tmp/has"),
		TaskDesc: strPtrOrNil("# 任务说明\n- 先跑 go test\n- 再提交")}); err != nil {
		t.Fatal(err)
	}
	if _, err := database.UpsertWorkspace(WorkspaceWrite{
		Name: "无说明区", Path: strPtrOrNil("/tmp/none")}); err != nil {
		t.Fatal(err)
	}
	digest := func(w Workspace) string { return strings.TrimSpace(w.TaskDesc) }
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
	// 实时性：更新 task_desc 后，同一条目摘要立即变化（不缓存）
	if _, err := database.UpsertWorkspace(WorkspaceWrite{
		Name: "有说明区", TaskDesc: strPtrOrNil("# 任务说明\n- 改为先跑 lint")}); err != nil {
		t.Fatal(err)
	}
	section2 := database.PromptSection(1500, digest)
	if !strings.Contains(section2, "先跑 lint") || strings.Contains(section2, "先跑 go test") {
		t.Fatalf("digest should reflect latest task_desc: %s", section2)
	}
	// nil digest：不取数，行内标注「无」
	sectionNil := database.PromptSection(1500, nil)
	if !strings.Contains(sectionNil, "任务说明: 无") {
		t.Fatalf("nil digest should mark 无: %s", sectionNil)
	}
}

// TestPromptSectionBudgetManyWorkspaces 工作区很多时台账总长不超预算，
// 并提示用 list_workspaces / find_workspace 查询其余。
func TestPromptSectionBudgetManyWorkspaces(t *testing.T) {
	database := openTestDB(t)
	longSummary := strings.Repeat("用", 200)
	for i := 0; i < 60; i++ {
		if _, err := database.UpsertWorkspace(WorkspaceWrite{
			Name: fmt.Sprintf("ws-%02d", i), Path: strPtrOrNil("/tmp/ws"),
			Summary: strPtrOrNil(longSummary)}); err != nil {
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
