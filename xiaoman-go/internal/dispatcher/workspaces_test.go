// workspaces_test.go 工作区台账工具链路测试（task_desc 入库版）：
// list/find 的 task_desc 摘要、upsert 校验（相对路径/目录不存在/留空保留）、
// read_workspace_task 全文与截断、update_workspace_task 覆写与清空、
// touch_workspace。全部使用临时 SQLite，不触碰真实 workspaces 数据。
package dispatcher

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
)

// strp 测试用：字符串转指针。
func strp(s string) *string { return &s }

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

func mustUpsert(t *testing.T, d *Dispatcher, name, path string) *db.Workspace {
	t.Helper()
	w, err := d.database.UpsertWorkspace(db.WorkspaceWrite{
		Name: name, Path: &path, Summary: strp("测试用途"),
	})
	if err != nil {
		t.Fatalf("upsert workspace %s: %v", name, err)
	}
	return w
}

// TestUpsertWorkspaceToolValidation upsert_workspace：path 必须是绝对路径且
// 真实存在的目录（否则拒绝且不落库）；合法创建返回台账字段 + task_desc 摘要位。
func TestUpsertWorkspaceToolValidation(t *testing.T) {
	d := newWorkspaceTestDispatcher(t)
	ctx := context.Background()

	// 相对路径（即便存在）→ 绝对路径校验拒绝
	out, err := d.upsertWorkspace(ctx, upsertWorkspaceArgs{Name: "坏", Path: "."})
	if err != nil || !strings.Contains(out, "失败") || !strings.Contains(out, "绝对路径") {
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
	// 合法：成功创建
	dir := t.TempDir()
	out, err = d.upsertWorkspace(ctx, upsertWorkspaceArgs{
		Name: "好区", Path: dir, Summary: "测试用途", TaskDesc: "# 任务说明\n- 步骤一"})
	if err != nil || !strings.Contains(out, `"name":"好区"`) ||
		!strings.Contains(out, `"has_task_desc":true`) ||
		!strings.Contains(out, "步骤一") {
		t.Fatalf("valid upsert: out=%q err=%v", out, err)
	}
}

// TestUpsertWorkspaceToolUpdateKeepsEmpty 按 name 更新时可选字段留空保留原值，
// 且更新后 list_workspaces 立即可见（无缓存）。
func TestUpsertWorkspaceToolUpdateKeepsEmpty(t *testing.T) {
	d := newWorkspaceTestDispatcher(t)
	ctx := context.Background()
	dir := t.TempDir()
	if _, err := d.upsertWorkspace(ctx, upsertWorkspaceArgs{
		Name: "好区", Path: dir, Summary: "原用途", Agents: "codex",
		TaskDesc: "# 原说明"}); err != nil {
		t.Fatal(err)
	}
	out, err := d.upsertWorkspace(ctx, upsertWorkspaceArgs{
		Name: "好区", Path: dir, LastTask: "任务1"})
	if err != nil || !strings.Contains(out, `"last_task":"任务1"`) ||
		!strings.Contains(out, `"summary":"原用途"`) ||
		!strings.Contains(out, "原说明") {
		t.Fatalf("empty fields should keep originals: out=%q err=%v", out, err)
	}
	// 立即可见：list 直接反映最新值
	list, err := d.listWorkspaces(ctx, noArgs{})
	if err != nil || !strings.Contains(list, "任务1") {
		t.Fatalf("list should reflect update immediately: %s err=%v", list, err)
	}
}

// TestListWorkspacesTaskPreview list_workspaces 输出 task_desc 摘要
// （超长截断并标注）；无说明时 has_task_desc=false、摘要为空。
func TestListWorkspacesTaskPreview(t *testing.T) {
	d := newWorkspaceTestDispatcher(t)
	ctx := context.Background()
	long := strings.Repeat("描", 500) // 超过 300 字摘要上限
	mustUpsert(t, d, "长说明区", t.TempDir())
	if _, err := d.database.UpsertWorkspace(db.WorkspaceWrite{
		Name: "长说明区", TaskDesc: &long}); err != nil {
		t.Fatal(err)
	}
	mustUpsert(t, d, "无说明区", t.TempDir())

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
	if !longView.HasTaskDesc || !strings.Contains(longView.TaskDescPreview, "已截断，全文") {
		t.Fatalf("long preview should be truncated with marker: %+v", longView)
	}
	if n := len([]rune(longView.TaskDescPreview)); n > taskDescPreviewRunes+30 {
		t.Fatalf("preview too long: %d", n)
	}
	if emptyView.HasTaskDesc || emptyView.TaskDescPreview != "" {
		t.Fatalf("empty view wrong: %+v", *emptyView)
	}
}

// TestReadWorkspaceTaskTool read_workspace_task：全文、为空、截断、未知工作区。
func TestReadWorkspaceTaskTool(t *testing.T) {
	d := newWorkspaceTestDispatcher(t)
	ctx := context.Background()
	mustUpsert(t, d, "有说明区", t.TempDir())

	// task_desc 为空 → 「无任务说明」而不是报错
	out, err := d.readWorkspaceTask(ctx, workspaceNameArgs{Name: "有说明区"})
	if err != nil || !strings.Contains(out, "无任务说明") {
		t.Fatalf("empty task_desc: out=%q err=%v", out, err)
	}
	// 写入后读全文
	content := "# 任务说明\n\n1. 先看 README\n2. 改完跑 go test ./...\n"
	if _, err := d.updateWorkspaceTask(ctx, updateWorkspaceTaskArgs{
		Name: "有说明区", Content: content}); err != nil {
		t.Fatal(err)
	}
	out, err = d.readWorkspaceTask(ctx, workspaceNameArgs{Name: "有说明区"})
	if err != nil || out != content {
		t.Fatalf("full read: out=%q err=%v", out, err)
	}
	// 超长截断（>20KB）
	big := strings.Repeat("x", maxTaskReadBytes+4096)
	if _, err := d.updateWorkspaceTask(ctx, updateWorkspaceTaskArgs{
		Name: "有说明区", Content: big}); err != nil {
		t.Fatal(err)
	}
	out, err = d.readWorkspaceTask(ctx, workspaceNameArgs{Name: "有说明区"})
	if err != nil || !strings.Contains(out, "已截断") || !strings.Contains(out, "20KB") {
		t.Fatalf("truncated read: err=%v tail=%q", err, out[max(0, len(out)-80):])
	}
	// 未知工作区
	if out, _ = d.readWorkspaceTask(ctx, workspaceNameArgs{Name: "不存在"}); !strings.Contains(out, "工作区不存在") {
		t.Fatalf("unknown workspace: %q", out)
	}
}

// TestUpdateWorkspaceTaskTool update_workspace_task：按 name 覆写/清空 task_desc，
// 立即落库（list / read 立即可见）。
func TestUpdateWorkspaceTaskTool(t *testing.T) {
	d := newWorkspaceTestDispatcher(t)
	ctx := context.Background()
	mustUpsert(t, d, "可写区", t.TempDir())

	out, err := d.updateWorkspaceTask(ctx, updateWorkspaceTaskArgs{
		Name: "可写区", Content: "# 新说明\n- 先测试"})
	if err != nil || !strings.Contains(out, "已更新") {
		t.Fatalf("update: out=%q err=%v", out, err)
	}
	// 立即可见（无缓存）：read 与 list 都反映新内容
	got, err := d.readWorkspaceTask(ctx, workspaceNameArgs{Name: "可写区"})
	if err != nil || got != "# 新说明\n- 先测试" {
		t.Fatalf("read after update: %q err=%v", got, err)
	}
	list, _ := d.listWorkspaces(ctx, noArgs{})
	if !strings.Contains(list, "先测试") {
		t.Fatalf("list after update should contain new desc: %s", list)
	}
	// 清空
	if out, _ = d.updateWorkspaceTask(ctx, updateWorkspaceTaskArgs{
		Name: "可写区", Content: ""}); !strings.Contains(out, "已清空") {
		t.Fatalf("clear: %q", out)
	}
	if got, _ = d.readWorkspaceTask(ctx, workspaceNameArgs{Name: "可写区"}); !strings.Contains(got, "无任务说明") {
		t.Fatalf("read after clear: %q", got)
	}
	// 未知工作区
	if out, _ = d.updateWorkspaceTask(ctx, updateWorkspaceTaskArgs{
		Name: "不存在", Content: "x"}); !strings.Contains(out, "工作区不存在") {
		t.Fatalf("unknown: %q", out)
	}
}

// TestTouchWorkspaceTool touch_workspace：更新最近任务，summary 非空才同步。
func TestTouchWorkspaceTool(t *testing.T) {
	d := newWorkspaceTestDispatcher(t)
	ctx := context.Background()
	mustUpsert(t, d, "任务区", t.TempDir())

	out, err := d.touchWorkspace(ctx, touchWorkspaceArgs{
		Name: "任务区", LastTask: "刚完成的任务", Summary: ""})
	if err != nil || !strings.Contains(out, "刚完成的任务") || !strings.Contains(out, "测试用途") {
		t.Fatalf("touch keep summary: out=%q err=%v", out, err)
	}
	out, err = d.touchWorkspace(ctx, touchWorkspaceArgs{
		Name: "任务区", LastTask: "又一个任务", Summary: "新用途"})
	if err != nil || !strings.Contains(out, "新用途") {
		t.Fatalf("touch update summary: out=%q err=%v", out, err)
	}
	if out, _ = d.touchWorkspace(ctx, touchWorkspaceArgs{
		Name: "不存在", LastTask: "x"}); !strings.Contains(out, "不存在") {
		t.Fatalf("unknown workspace: %q", out)
	}
}

// TestFindWorkspaceTool find_workspace：按关键词命中名称/路径/用途。
func TestFindWorkspaceTool(t *testing.T) {
	d := newWorkspaceTestDispatcher(t)
	ctx := context.Background()
	mustUpsert(t, d, "前端区", t.TempDir())
	backendDir := t.TempDir()
	if _, err := d.database.UpsertWorkspace(db.WorkspaceWrite{
		Name: "后端区", Path: &backendDir, Summary: strp("服务端接口")}); err != nil {
		t.Fatal(err)
	}
	out, err := d.findWorkspace(ctx, findWorkspaceArgs{Query: "服务端"})
	if err != nil || !strings.Contains(out, "后端区") || strings.Contains(out, "前端区") {
		t.Fatalf("find by summary: out=%q err=%v", out, err)
	}
	out, _ = d.findWorkspace(ctx, findWorkspaceArgs{Query: "前端"})
	if !strings.Contains(out, "前端区") {
		t.Fatalf("find by name: %q", out)
	}
}

// TestWorkspaceTaskDescDemo 验收演示：真实测试数据跑通完整链路——
// upsert 建工作区 → update_workspace_task 写说明 → list_workspaces 返回摘要
// → read_workspace_task 返回全文 → 再更新立即变化。临时库由 t.TempDir 自动清理，
// 不污染真实 workspaces 数据。
func TestWorkspaceTaskDescDemo(t *testing.T) {
	d := newWorkspaceTestDispatcher(t)
	ctx := context.Background()

	// 1. 建工作区（目录必须真实存在）
	wsDir := t.TempDir()
	if _, err := d.database.UpsertWorkspace(db.WorkspaceWrite{
		Name: "demo区", Path: &wsDir, Summary: strp("演示用")}); err != nil {
		t.Fatal(err)
	}

	// 2. 写任务说明（等效调度员调用 update_workspace_task）
	if _, err := d.updateWorkspaceTask(ctx, updateWorkspaceTaskArgs{
		Name: "demo区", Content: "# demo 工作区任务说明\n- 只做演示任务 A\n- 提交前跑测试\n"}); err != nil {
		t.Fatal(err)
	}

	// 3. list_workspaces 返回 task_desc 摘要
	out, err := d.listWorkspaces(ctx, noArgs{})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("list_workspaces → %s", out)
	var views []workspaceView
	if err := json.Unmarshal([]byte(out), &views); err != nil || len(views) != 1 {
		t.Fatalf("demo list: %v %s", err, out)
	}
	if !views[0].HasTaskDesc || !strings.Contains(views[0].TaskDescPreview, "演示任务 A") {
		t.Fatalf("demo list view wrong: %+v", views[0])
	}

	// 4. read_workspace_task 返回全文
	full, err := d.readWorkspaceTask(ctx, workspaceNameArgs{Name: "demo区"})
	if err != nil || !strings.Contains(full, "提交前跑测试") {
		t.Fatalf("demo read: %q err=%v", full, err)
	}
	t.Logf("read_workspace_task →\n%s", full)

	// 5. 再次更新 → 立即读到新内容（无缓存）
	if _, err := d.updateWorkspaceTask(ctx, updateWorkspaceTaskArgs{
		Name: "demo区", Content: "# demo 工作区任务说明\n- 改做任务 B\n"}); err != nil {
		t.Fatal(err)
	}
	changed, err := d.readWorkspaceTask(ctx, workspaceNameArgs{Name: "demo区"})
	if err != nil || !strings.Contains(changed, "改做任务 B") || strings.Contains(changed, "任务 A") {
		t.Fatalf("demo re-read after update: %q err=%v", changed, err)
	}
	t.Logf("after update →\n%s", changed)
}
