// admin_workspaces_test.go 管理页工作区只读接口（/admin/api/workspaces）测试。
package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
)

func newWorkspaceTestServer(t *testing.T) *Server {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "workspaces.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}
	return &Server{cfg: &config.Config{SharedSessionID: "default"}, database: database}
}

// seedWorkspace 直接落库（updated_at 显式指定，保证分页顺序稳定）。
func seedWorkspace(t *testing.T, s *Server, name, updatedAt string) {
	t.Helper()
	_, err := s.database.Conn().Exec(
		`INSERT INTO workspaces(name,path,summary,agents,last_task,updated_at)
		 VALUES(?,?,?,?,?,?)`,
		name, "/home/volsifly/AI-WORK-SPACE/"+name, "用途："+name,
		"codex, claude", "最近任务："+name, updatedAt)
	if err != nil {
		t.Fatal(err)
	}
}

func adminWorkspacesGet(t *testing.T, s *Server, query string) map[string]any {
	t.Helper()
	w := httptest.NewRecorder()
	s.adminListWorkspaces(w, httptest.NewRequest(http.MethodGet, "/admin/api/workspaces"+query, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("%s: status=%d body=%s", query, w.Code, w.Body)
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("%s: 解析响应失败：%v", query, err)
	}
	return out
}

func workspaceNames(t *testing.T, out map[string]any) []string {
	t.Helper()
	rows, ok := out["workspaces"].([]any)
	if !ok {
		t.Fatalf("workspaces 字段缺失或类型错误：%s", out)
	}
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		m, ok := r.(map[string]any)
		if !ok {
			t.Fatalf("行类型错误：%T", r)
		}
		name, _ := m["name"].(string)
		names = append(names, name)
	}
	return names
}

func TestAdminListWorkspacesPagination(t *testing.T) {
	s := newWorkspaceTestServer(t)
	// updated_at 控制排序：ws-c 最新、ws-a 最旧（ORDER BY updated_at DESC）。
	seedWorkspace(t, s, "ws-a", "2026-11-01 10:00:00")
	seedWorkspace(t, s, "ws-b", "2026-11-02 10:00:00")
	seedWorkspace(t, s, "ws-c", "2026-11-03 10:00:00")

	first := adminWorkspacesGet(t, s, "?limit=2&offset=0")
	if got := workspaceNames(t, first); len(got) != 2 || got[0] != "ws-c" || got[1] != "ws-b" {
		t.Fatalf("首页内容/顺序错误：%v", got)
	}
	if first["has_more"] != true || first["total"] != float64(3) ||
		first["count"] != float64(2) || first["offset"] != float64(0) {
		t.Fatalf("首页分页字段错误：%s", first)
	}

	second := adminWorkspacesGet(t, s, "?limit=2&offset=2")
	if got := workspaceNames(t, second); len(got) != 1 || got[0] != "ws-a" {
		t.Fatalf("第二页内容错误：%v", got)
	}
	if second["has_more"] != false {
		t.Fatalf("第二页 has_more 应为 false：%s", second)
	}

	// 越界 offset：返回空页但不报错。
	over := adminWorkspacesGet(t, s, "?limit=2&offset=99")
	if got := workspaceNames(t, over); len(got) != 0 || over["total"] != float64(3) {
		t.Fatalf("越界页应返回空列表：%s", over)
	}
}

func TestAdminListWorkspacesRowFields(t *testing.T) {
	s := newWorkspaceTestServer(t)
	seedWorkspace(t, s, "ws-x", "2026-11-04 12:00:00")
	out := adminWorkspacesGet(t, s, "?limit=1&offset=0")
	rows := out["workspaces"].([]any)
	row := rows[0].(map[string]any)
	// 管理页只读展示字段齐全。
	for _, key := range []string{"id", "name", "path", "summary", "agents", "last_task", "updated_at"} {
		if _, ok := row[key]; !ok {
			t.Fatalf("出参缺少字段 %s：%s", key, row)
		}
	}
	// 任务说明（task_desc）不进管理页出参。
	if _, ok := row["task_desc"]; ok {
		t.Fatalf("出参不应包含 task_desc：%s", row)
	}
	if row["path"] != "/home/volsifly/AI-WORK-SPACE/ws-x" ||
		row["updated_at"] != "2026-11-04 12:00:00" {
		t.Fatalf("字段值不符：%s", row)
	}
}

func TestAdminListWorkspacesEmpty(t *testing.T) {
	s := newWorkspaceTestServer(t)
	out := adminWorkspacesGet(t, s, "")
	if got := workspaceNames(t, out); len(got) != 0 {
		t.Fatalf("空表应返回空列表：%v", got)
	}
	if out["total"] != float64(0) || out["count"] != float64(0) || out["has_more"] != false {
		t.Fatalf("空表分页字段错误：%s", out)
	}
}
