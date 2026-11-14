// workspaces_test.go 工作区任务说明工具链路测试 + 验收演示：
// list_workspaces 摘要 / read_workspace_task 全文 / 手改文件后实时变化 /
// 文件缺失 / 超长截断 / 路径与文件名校验。全部使用临时目录与临时 SQLite，
// 不触碰真实 workspaces 数据。
package dispatcher

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
	"xiaoman/internal/wstask"
)

func newWorkspaceTestDispatcher(t *testing.T) *Dispatcher {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "disp.sqlite3"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	return &Dispatcher{cfg: &config.Config{DataDir: t.TempDir()}, database: database}
}

func mustUpsert(t *testing.T, d *Dispatcher, name, path, taskFile string) *db.Workspace {
	t.Helper()
	w, err := d.database.UpsertWorkspace(name, path, "测试用途", "codex", "", taskFile)
	if err != nil {
		t.Fatalf("upsert workspace %s: %v", name, err)
	}
	return w
}

// TestUpsertWorkspaceToolValidation upsert_workspace：路径必须真实存在（目录）、
// task_file 必须是纯文件名；通过后返回带任务说明文件信息的视图。
func TestUpsertWorkspaceToolValidation(t *testing.T) {
	d := newWorkspaceTestDispatcher(t)
	ctx := context.Background()

	// 相对路径 → 拒绝
	out, err := d.upsertWorkspace(ctx, upsertWorkspaceArgs{Name: "坏", Path: "relative/path"})
	if err != nil || !strings.Contains(out, "失败") {
		t.Fatalf("relative path should fail: out=%q err=%v", out, err)
	}
	// 绝对路径但目录不存在 → 明确提示，不静默成功
	missing := filepath.Join(t.TempDir(), "nope")
	out, err = d.upsertWorkspace(ctx, upsertWorkspaceArgs{Name: "幽灵", Path: missing})
	if err != nil || !strings.Contains(out, "真实存在的目录") || !strings.Contains(out, missing) {
		t.Fatalf("missing dir should be rejected with hint: out=%q err=%v", out, err)
	}
	if rows, _ := d.database.ListWorkspaces(); len(rows) != 0 {
		t.Fatalf("rejected upsert must not write: %+v", rows)
	}
	// task_file 带路径分隔符 → 拒绝
	dir := t.TempDir()
	out, _ = d.upsertWorkspace(ctx, upsertWorkspaceArgs{Name: "坏名", Path: dir, TaskFile: "a/b.md"})
	if !strings.Contains(out, "纯文件名") {
		t.Fatalf("path-like task_file should fail: %q", out)
	}
	// 合法：成功并返回 task_file_path
	out, err = d.upsertWorkspace(ctx, upsertWorkspaceArgs{Name: "好区", Path: dir, TaskFile: "NOTES.md"})
	if err != nil || !strings.Contains(out, `"task_file":"NOTES.md"`) ||
		!strings.Contains(out, filepath.Join(dir, "NOTES.md")) {
		t.Fatalf("valid upsert: out=%q err=%v", out, err)
	}
}

// TestListWorkspacesTaskSummary list_workspaces 输出任务说明文件路径 +
// 摘要（超长截断并标注）；无文件时 exists=false、摘要为空。
func TestListWorkspacesTaskSummary(t *testing.T) {
	d := newWorkspaceTestDispatcher(t)
	ctx := context.Background()
	dir := t.TempDir()
	long := strings.Repeat("描", 500) // 超过 300 字摘要上限
	if err := writeFile(filepath.Join(dir, wstask.DefaultFileName), "# 说明\n"+long); err != nil {
		t.Fatal(err)
	}
	mustUpsert(t, d, "长说明区", dir, "")
	emptyDir := t.TempDir()
	mustUpsert(t, d, "无说明区", emptyDir, "")

	out, err := d.listWorkspaces(ctx, noArgs{})
	if err != nil {
		t.Fatal(err)
	}
	var views []workspaceView
	if err := json.Unmarshal([]byte(out), &views); err != nil {
		t.Fatalf("json: %v\n%s", err, out)
	}
	if len(views) != 2 {
		t.Fatalf("views: %d", len(views))
	}
	var longView, emptyView *workspaceView
	for i := range views {
		switch views[i].Name {
		case "长说明区":
			longView = &views[i]
		case "无说明区":
			emptyView = &views[i]
		}
	}
	if longView == nil || emptyView == nil {
		t.Fatalf("views missing expected entries: %+v", views)
	}
	if longView.Name != "长说明区" || longView.TaskFile != wstask.DefaultFileName ||
		longView.TaskFilePath != filepath.Join(dir, wstask.DefaultFileName) || !longView.TaskFileExists {
		t.Fatalf("long view wrong: %+v", longView)
	}
	if !strings.Contains(longView.TaskSummary, "已截断，全文") {
		t.Fatalf("summary should be truncated with marker: %q", longView.TaskSummary)
	}
	if n := len([]rune(longView.TaskSummary)); n > wstask.SummaryRunes+30 {
		t.Fatalf("summary too long: %d", n)
	}
	if emptyView.TaskFileExists || emptyView.TaskSummary != "" {
		t.Fatalf("missing file view wrong: %+v", *emptyView)
	}
}

// TestReadWorkspaceTaskTool read_workspace_task：全文、缺失、截断、未知工作区。
func TestReadWorkspaceTaskTool(t *testing.T) {
	d := newWorkspaceTestDispatcher(t)
	ctx := context.Background()
	dir := t.TempDir()
	mustUpsert(t, d, "有说明区", dir, "")

	// 文件缺失 → 「无任务说明」而不是报错
	out, err := d.readWorkspaceTask(ctx, workspaceNameArgs{Name: "有说明区"})
	if err != nil || !strings.Contains(out, "无任务说明") {
		t.Fatalf("missing file: out=%q err=%v", out, err)
	}
	// 写入后读全文
	content := "# 任务说明\n\n1. 先看 README\n2. 改完跑 go test ./...\n"
	if err := writeFile(filepath.Join(dir, wstask.DefaultFileName), content); err != nil {
		t.Fatal(err)
	}
	out, err = d.readWorkspaceTask(ctx, workspaceNameArgs{Name: "有说明区"})
	if err != nil || out != content {
		t.Fatalf("full read: out=%q err=%v", out, err)
	}
	// 自定义文件名的工作区
	mustUpsert(t, d, "自定义区", t.TempDir(), "NOTES.md")
	// （该目录无 NOTES.md，读它同样返回「无任务说明」）
	if out, _ = d.readWorkspaceTask(ctx, workspaceNameArgs{Name: "自定义区"}); !strings.Contains(out, "无任务说明") {
		t.Fatalf("custom name missing: %q", out)
	}
	// 超长截断（>20KB）
	bigDir := t.TempDir()
	mustUpsert(t, d, "大文件区", bigDir, "BIG.md")
	big := strings.Repeat("x", wstask.MaxReadBytes+4096)
	if err := writeFile(filepath.Join(bigDir, "BIG.md"), big); err != nil {
		t.Fatal(err)
	}
	out, err = d.readWorkspaceTask(ctx, workspaceNameArgs{Name: "大文件区"})
	if err != nil || !strings.Contains(out, "已截断") || !strings.Contains(out, "20KB") {
		t.Fatalf("truncated read: err=%v tail=%q", err, out[max(0, len(out)-80):])
	}
	// 未知工作区
	if out, _ = d.readWorkspaceTask(ctx, workspaceNameArgs{Name: "不存在"}); !strings.Contains(out, "工作区不存在") {
		t.Fatalf("unknown workspace: %q", out)
	}
}

// TestWriteWorkspaceTaskTool write_workspace_task：写入/清空目录内说明文件。
func TestWriteWorkspaceTaskTool(t *testing.T) {
	d := newWorkspaceTestDispatcher(t)
	ctx := context.Background()
	dir := t.TempDir()
	mustUpsert(t, d, "可写区", dir, "")

	out, err := d.writeWorkspaceTask(ctx, writeWorkspaceTaskArgs{Name: "可写区", Content: "# 新说明"})
	if err != nil || !strings.Contains(out, "已更新") {
		t.Fatalf("write: out=%q err=%v", out, err)
	}
	got, err := readFile(filepath.Join(dir, wstask.DefaultFileName))
	if err != nil || got != "# 新说明" {
		t.Fatalf("file after write: %q err=%v", got, err)
	}
	// 清空
	if out, _ = d.writeWorkspaceTask(ctx, writeWorkspaceTaskArgs{Name: "可写区", Content: ""}); !strings.Contains(out, "已清空") {
		t.Fatalf("clear: %q", out)
	}
	// 未知工作区
	if out, _ = d.writeWorkspaceTask(ctx, writeWorkspaceTaskArgs{Name: "不存在", Content: "x"}); !strings.Contains(out, "工作区不存在") {
		t.Fatalf("unknown: %q", out)
	}
}

// TestWorkspaceTaskFileDemo 验收演示：真实测试数据跑通完整链路——
// 建临时目录 + TASK.md → list_workspaces 返回摘要 → read_workspace_task 返回全文
// → 手改文件后再次读取内容变化。临时目录与临时库由 t.TempDir 自动清理，
// 不污染真实 workspaces 数据。
func TestWorkspaceTaskFileDemo(t *testing.T) {
	d := newWorkspaceTestDispatcher(t)
	ctx := context.Background()

	// 1. 建临时工作区目录 + TASK.md
	wsDir := t.TempDir()
	taskPath := filepath.Join(wsDir, wstask.DefaultFileName)
	if err := writeFile(taskPath, "# demo 工作区任务说明\n- 只做演示任务 A\n- 提交前跑测试\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.database.UpsertWorkspace("demo区", wsDir, "演示用", "", "", ""); err != nil {
		t.Fatal(err)
	}

	// 2. list_workspaces 返回任务说明文件路径 + 摘要
	out, err := d.listWorkspaces(ctx, noArgs{})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("list_workspaces → %s", out)
	var views []workspaceView
	if err := json.Unmarshal([]byte(out), &views); err != nil || len(views) != 1 {
		t.Fatalf("demo list: %v %s", err, out)
	}
	if views[0].TaskFilePath != taskPath || !views[0].TaskFileExists ||
		!strings.Contains(views[0].TaskSummary, "演示任务 A") {
		t.Fatalf("demo list view wrong: %+v", views[0])
	}

	// 3. read_workspace_task 返回全文
	full, err := d.readWorkspaceTask(ctx, workspaceNameArgs{Name: "demo区"})
	if err != nil || !strings.Contains(full, "提交前跑测试") {
		t.Fatalf("demo read: %q err=%v", full, err)
	}
	t.Logf("read_workspace_task →\n%s", full)

	// 4. 用户手改 TASK.md（内容 + mtime 变化）→ 立即读到新内容
	if err := writeFile(taskPath, "# demo 工作区任务说明\n- 手改：改做任务 B\n"); err != nil {
		t.Fatal(err)
	}
	changed, err := d.readWorkspaceTask(ctx, workspaceNameArgs{Name: "demo区"})
	if err != nil || !strings.Contains(changed, "改做任务 B") || strings.Contains(changed, "任务 A") {
		t.Fatalf("demo re-read after manual edit: %q err=%v", changed, err)
	}
	t.Logf("after manual edit →\n%s", changed)
}

func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o644)
}

func readFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	return string(b), err
}
