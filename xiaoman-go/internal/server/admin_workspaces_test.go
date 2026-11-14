// admin_workspaces_test.go 管理页工作区接口（/admin/api/workspaces）测试：
// 只读分页（既有）+ 新增/编辑/删除 CRUD + name 唯一冲突 + 非法 path 校验，
// 以及环境变量门控的真实 curl 验收（对真实库副本跑全流程，不污染真实数据）。
package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

// ---------- CRUD（新增/编辑/删除） ----------

// adminAPI 走真实 /admin 路由（adminHandler 的 ServeMux）发请求，返回状态码与 JSON。
func adminAPI(t *testing.T, s *Server, method, path, body string) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	s.adminHandler().ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func TestAdminCreateWorkspace(t *testing.T) {
	s := newWorkspaceTestServer(t)

	// 相对路径 → 400
	code, out := adminAPI(t, s, "POST", "/admin/api/workspaces",
		`{"name":"ws-rel","path":"relative/x"}`)
	if code != 400 || !strings.Contains(fmt.Sprint(out["error"]), "绝对路径") {
		t.Fatalf("relative path should 400: %d %s", code, out)
	}
	// 缺 name → 400
	code, out = adminAPI(t, s, "POST", "/admin/api/workspaces",
		`{"path":"/tmp/ok"}`)
	if code != 400 || !strings.Contains(fmt.Sprint(out["error"]), "name") {
		t.Fatalf("missing name should 400: %d %s", code, out)
	}
	// 正常创建（path 不存在 → 201 + warnings + path_exists=false）
	code, out = adminAPI(t, s, "POST", "/admin/api/workspaces",
		`{"name":"ws-new","path":"/tmp/definitely-missing-dir","summary":"测试新增",
		  "agents":"codex","last_task":"","task_desc":"# 说明\n- 步骤一"}`)
	if code != 201 {
		t.Fatalf("create should 201: %d %s", code, out)
	}
	ws := out["workspace"].(map[string]any)
	if ws["name"] != "ws-new" || ws["path_exists"] != false {
		t.Fatalf("create row wrong: %s", ws)
	}
	if warns, ok := out["warnings"].([]any); !ok || len(warns) == 0 {
		t.Fatalf("missing-path create should carry warnings: %s", out)
	}
	// 列表可见
	list := adminWorkspacesGet(t, s, "")
	if got := workspaceNames(t, list); len(got) != 1 || got[0] != "ws-new" {
		t.Fatalf("list after create: %v", got)
	}
	// 名称重复 → 409 name_conflict
	code, out = adminAPI(t, s, "POST", "/admin/api/workspaces",
		`{"name":"ws-new","path":"/tmp/ok"}`)
	if code != 409 || out["code"] != "name_conflict" {
		t.Fatalf("duplicate name should 409: %d %s", code, out)
	}
}

func TestAdminUpdateWorkspace(t *testing.T) {
	s := newWorkspaceTestServer(t)
	code, out := adminAPI(t, s, "POST", "/admin/api/workspaces",
		`{"name":"ws-edit","path":"/tmp/edit","summary":"原用途","agents":"codex",
		  "task_desc":"# 原说明"}`)
	if code != 201 {
		t.Fatalf("seed create failed: %d %s", code, out)
	}
	id := int64(out["workspace"].(map[string]any)["id"].(float64))

	// 按 id 部分更新（PUT 全量字段语义：传了就覆盖；未传保留）
	code, out = adminAPI(t, s, "PUT", fmt.Sprintf("/admin/api/workspaces/%d", id),
		`{"name":"ws-edit","path":"/tmp/edit","summary":"新用途","agents":"codex",
		  "last_task":"任务1","task_desc":"# 新说明\n- 步骤2"}`)
	if code != 200 {
		t.Fatalf("update by id should 200: %d %s", code, out)
	}
	ws := out["workspace"].(map[string]any)
	if ws["summary"] != "新用途" || ws["last_task"] != "任务1" {
		t.Fatalf("update row wrong: %s", ws)
	}
	// 详情（含 task_desc 全文）
	code, out = adminAPI(t, s, "GET", fmt.Sprintf("/admin/api/workspaces/%d", id), "")
	if code != 200 {
		t.Fatalf("detail should 200: %d %s", code, out)
	}
	ws = out["workspace"].(map[string]any)
	if ws["task_desc"] != "# 新说明\n- 步骤2" {
		t.Fatalf("detail task_desc wrong: %s", ws)
	}
	// 按 name 更新（PATCH 部分字段：未传字段保留原值）
	code, out = adminAPI(t, s, "PATCH", "/admin/api/workspaces/ws-edit",
		`{"agents":"claude"}`)
	if code != 200 {
		t.Fatalf("patch by name should 200: %d %s", code, out)
	}
	ws = out["workspace"].(map[string]any)
	if ws["agents"] != "claude" || ws["summary"] != "新用途" || ws["last_task"] != "任务1" {
		t.Fatalf("patch should keep other fields: %s", ws)
	}
	// 传空串清空字段
	code, out = adminAPI(t, s, "PATCH", "/admin/api/workspaces/ws-edit", `{"summary":""}`)
	if code != 200 || out["workspace"].(map[string]any)["summary"] != "" {
		t.Fatalf("explicit clear should work: %d %s", code, out)
	}
	// 改名
	code, out = adminAPI(t, s, "PUT", fmt.Sprintf("/admin/api/workspaces/%d", id),
		`{"name":"ws-renamed"}`)
	if code != 200 || out["workspace"].(map[string]any)["name"] != "ws-renamed" {
		t.Fatalf("rename should 200: %d %s", code, out)
	}
	if row, _ := s.database.GetWorkspaceByName("ws-edit"); row != nil {
		t.Fatalf("old name should be gone: %+v", row)
	}
	// 改名撞已有名称 → 409（先造第二个）
	if code, _ := adminAPI(t, s, "POST", "/admin/api/workspaces",
		`{"name":"ws-other","path":"/tmp/other"}`); code != 201 {
		t.Fatal("seed second workspace failed")
	}
	code, out = adminAPI(t, s, "PUT", fmt.Sprintf("/admin/api/workspaces/%d", id),
		`{"name":"ws-other"}`)
	if code != 409 || out["code"] != "name_conflict" {
		t.Fatalf("rename conflict should 409: %d %s", code, out)
	}
	// 相对路径更新 → 400
	code, _ = adminAPI(t, s, "PATCH", "/admin/api/workspaces/ws-renamed",
		`{"path":"relative/x"}`)
	if code != 400 {
		t.Fatalf("relative path update should 400: %d", code)
	}
	// 不存在 → 404
	code, _ = adminAPI(t, s, "PUT", "/admin/api/workspaces/99999", `{"summary":"x"}`)
	if code != 404 {
		t.Fatalf("missing id should 404: %d", code)
	}
	code, _ = adminAPI(t, s, "PUT", "/admin/api/workspaces/不存在", `{"summary":"x"}`)
	if code != 404 {
		t.Fatalf("missing name should 404: %d", code)
	}
	// 幂等：同一份内容重复提交结果一致
	code1, out1 := adminAPI(t, s, "PUT", fmt.Sprintf("/admin/api/workspaces/%d", id),
		`{"name":"ws-renamed","path":"/tmp/edit","summary":"稳定值"}`)
	code2, out2 := adminAPI(t, s, "PUT", fmt.Sprintf("/admin/api/workspaces/%d", id),
		`{"name":"ws-renamed","path":"/tmp/edit","summary":"稳定值"}`)
	if code1 != 200 || code2 != 200 ||
		out1["workspace"].(map[string]any)["summary"] != "稳定值" ||
		out2["workspace"].(map[string]any)["summary"] != "稳定值" {
		t.Fatalf("idempotent update failed: %d %s | %d %s", code1, out1, code2, out2)
	}
}

func TestAdminDeleteWorkspace(t *testing.T) {
	s := newWorkspaceTestServer(t)
	seedWorkspace(t, s, "ws-keep", "2026-11-05 10:00:00")
	code, out := adminAPI(t, s, "POST", "/admin/api/workspaces",
		`{"name":"ws-del","path":"/tmp/del","summary":"待删除"}`)
	if code != 201 {
		t.Fatalf("seed create failed: %d %s", code, out)
	}
	id := int64(out["workspace"].(map[string]any)["id"].(float64))

	// 按 id 删除
	code, out = adminAPI(t, s, "DELETE", fmt.Sprintf("/admin/api/workspaces/%d", id), "")
	if code != 200 || out["ok"] != true {
		t.Fatalf("delete should 200: %d %s", code, out)
	}
	list := adminWorkspacesGet(t, s, "")
	got := workspaceNames(t, list)
	if len(got) != 1 || got[0] != "ws-keep" {
		t.Fatalf("list after delete should keep only ws-keep: %v", got)
	}
	// 再删 → 404
	code, _ = adminAPI(t, s, "DELETE", fmt.Sprintf("/admin/api/workspaces/%d", id), "")
	if code != 404 {
		t.Fatalf("second delete should 404: %d", code)
	}
	// 按名称删除另一条
	code, _ = adminAPI(t, s, "DELETE", "/admin/api/workspaces/ws-keep", "")
	if code != 200 {
		t.Fatalf("delete by name should 200: %d", code)
	}
	if list = adminWorkspacesGet(t, s, ""); len(workspaceNames(t, list)) != 0 {
		t.Fatalf("list should be empty: %s", list)
	}
}

// ---------- 真实接口 curl 验收（默认跳过） ----------

// dumpLiveWorkspaces 全字段快照，用于前后比对（确保原有记录一字未变）。
func dumpLiveWorkspaces(t *testing.T, database *db.DB) []string {
	t.Helper()
	rows, err := database.ListWorkspaces()
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, 0, len(rows))
	for _, w := range rows {
		out = append(out, fmt.Sprintf("%d|%s|%s|%s|%s|%s|%s|%s",
			w.ID, w.Name, w.Path, w.Summary, w.Agents, w.LastTask, w.TaskDesc, w.UpdatedAt))
	}
	return out
}

// TestAdminWorkspacesLiveProbe 真实接口 curl 验收：对真实库的【副本】起一个
// 只含 /admin 路由的 HTTP 服务，用 curl 走完整 CRUD 流程并打印请求/响应片段；
// 结束后校验原有记录（线上 5 条真实数据）原样保留、测试数据已清理。
// 默认跳过；设 AGENT_HUB_LIVE_PROBE=1 运行：
//
//	AGENT_HUB_LIVE_PROBE=1 go test ./internal/server/ -run TestAdminWorkspacesLiveProbe -v
func TestAdminWorkspacesLiveProbe(t *testing.T) {
	if os.Getenv("AGENT_HUB_LIVE_PROBE") != "1" {
		t.Skip("设 AGENT_HUB_LIVE_PROBE=1 才运行真实 curl 验收（使用真实库副本，不碰线上库）")
	}
	src := os.Getenv("AGENT_HUB_LIVE_DB")
	if src == "" {
		src = filepath.Join("..", "..", "..", "data", "agent_hub.sqlite3")
	}
	if _, err := os.Stat(src); err != nil {
		t.Skipf("找不到真实库 %s：%v", src, err)
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skipf("本机无 curl：%v", err)
	}
	dir := t.TempDir()
	dst := filepath.Join(dir, "live.sqlite3")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		in, err := os.Open(src + suffix)
		if err != nil {
			continue // -wal/-shm 可能不存在
		}
		outF, err := os.Create(dst + suffix)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(outF, in); err != nil {
			t.Fatal(err)
		}
		in.Close()
		outF.Close()
	}

	database, err := db.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &config.Config{SharedSessionID: "default",
		StaticDir: filepath.Join("..", "..", "..", "app", "static")}, database: database}

	before := dumpLiveWorkspaces(t, database)
	t.Logf("初始工作区 %d 条（应为线上真实记录）：", len(before))
	for _, line := range before {
		t.Logf("  %s", line)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: s.adminHandler()}
	go srv.Serve(ln)
	t.Cleanup(func() { _ = srv.Close() })
	base := "http://" + ln.Addr().String()

	// curl 实际执行 curl 命令（真实 HTTP 请求），打印命令与响应片段。
	curl := func(method, path, body string) (int, string) {
		t.Helper()
		args := []string{"-sS", "-w", "\nHTTP_STATUS:%{http_code}", "-X", method, base + path}
		if body != "" {
			args = append(args, "-H", "Content-Type: application/json", "--data", body)
		}
		var stdout, stderr bytes.Buffer
		cmd := exec.Command("curl", args...)
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("curl %s %s 失败：%v\n%s", method, path, err, stderr.String())
		}
		out := stdout.String()
		idx := strings.LastIndex(out, "\nHTTP_STATUS:")
		if idx < 0 {
			t.Fatalf("curl 响应缺少状态码：%q", out)
		}
		bodyStr := out[:idx]
		code := 0
		fmt.Sscanf(out[idx+len("\nHTTP_STATUS:"):], "%d", &code)
		t.Logf("$ curl -X %s '%s'%s\n→ HTTP %d\n%s", method, path, body, code, bodyStr)
		return code, bodyStr
	}
	curlJSON := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		code, bodyStr := curl(method, path, body)
		var m map[string]any
		_ = json.Unmarshal([]byte(bodyStr), &m)
		return code, m
	}

	// 0. /admin 页面可访问且含工作区 CRUD 入口（前端改动确认）
	code, html := curl("GET", "/admin", "")
	if code != 200 || !strings.Contains(html, "新增工作区") ||
		!strings.Contains(html, "task_desc") {
		t.Fatalf("/admin 页面校验失败：HTTP %d", code)
	}

	// 1. 初始列表
	code, out := curlJSON("GET", "/admin/api/workspaces?limit=100", "")
	if code != 200 || int(out["total"].(float64)) != len(before) {
		t.Fatalf("初始列表异常：%d %s", code, out)
	}

	// 2. 创建测试工作区（path 故意不存在 → 201 + 警告）
	probePath := filepath.Join(dir, "probe-ws")
	code, out = curlJSON("POST", "/admin/api/workspaces", fmt.Sprintf(
		`{"name":"__crud_probe__","path":%q,"summary":"CRUD 验收测试","agents":"probe","task_desc":"# 验收说明\n- 步骤1"}`, probePath))
	if code != 201 {
		t.Fatalf("创建应 201：%d %s", code, out)
	}
	ws := out["workspace"].(map[string]any)
	if ws["path_exists"] != false {
		t.Fatalf("不存在的 path 应 path_exists=false：%s", ws)
	}
	if warns, ok := out["warnings"].([]any); !ok || len(warns) == 0 {
		t.Fatalf("不存在的 path 应带 warnings：%s", out)
	}
	probeID := int64(ws["id"].(float64))

	// 3. 名称重复 → 409 name_conflict
	if code, out = curlJSON("POST", "/admin/api/workspaces",
		`{"name":"__crud_probe__","path":"/tmp/x"}`); code != 409 || out["code"] != "name_conflict" {
		t.Fatalf("重名应 409 name_conflict：%d %s", code, out)
	}

	// 4. 相对路径 → 400
	if code, out = curlJSON("POST", "/admin/api/workspaces",
		`{"name":"__crud_probe2__","path":"relative/x"}`); code != 400 {
		t.Fatalf("相对路径应 400：%d %s", code, out)
	}

	// 5. 按 name 更新 task_desc / summary → 200
	if code, out = curlJSON("PUT", "/admin/api/workspaces/__crud_probe__",
		`{"task_desc":"# 更新后的说明\n- 步骤2","summary":"更新后用途"}`); code != 200 {
		t.Fatalf("按 name 更新应 200：%d %s", code, out)
	}

	// 6. 详情确认 task_desc 已更新
	if code, out = curlJSON("GET", "/admin/api/workspaces/__crud_probe__", ""); code != 200 ||
		out["workspace"].(map[string]any)["task_desc"] != "# 更新后的说明\n- 步骤2" {
		t.Fatalf("详情 task_desc 未更新：%d %s", code, out)
	}

	// 7. 按 id 改名 + 更新 agents
	if code, out = curlJSON("PUT", fmt.Sprintf("/admin/api/workspaces/%d", probeID),
		`{"name":"__crud_probe_renamed__","agents":"probe-agent"}`); code != 200 {
		t.Fatalf("按 id 改名应 200：%d %s", code, out)
	}

	// 8. 列表立即可见
	code, out = curlJSON("GET", "/admin/api/workspaces?limit=100", "")
	if code != 200 || !strings.Contains(fmt.Sprint(out), "__crud_probe_renamed__") {
		t.Fatalf("更新后列表应立即可见：%d %s", code, out)
	}

	// 9. 删除（按 id）→ 200；再删 → 404
	if code, out = curlJSON("DELETE", fmt.Sprintf("/admin/api/workspaces/%d", probeID), ""); code != 200 {
		t.Fatalf("删除应 200：%d %s", code, out)
	}
	if code, _ = curlJSON("DELETE", fmt.Sprintf("/admin/api/workspaces/%d", probeID), ""); code != 404 {
		t.Fatalf("重复删除应 404：%d", code)
	}

	// 10. 列表恢复原状；原有记录（含 5 条真实数据）一字未变
	after := dumpLiveWorkspaces(t, database)
	if len(after) != len(before) {
		t.Fatalf("测试后记录数应恢复为 %d，实际 %d", len(before), len(after))
	}
	for i := range before {
		if before[i] != after[i] {
			t.Fatalf("原有记录被改动：\n前: %s\n后: %s", before[i], after[i])
		}
	}
	code, out = curlJSON("GET", "/admin/api/workspaces?limit=100", "")
	if code != 200 || int(out["total"].(float64)) != len(before) {
		t.Fatalf("恢复后的列表异常：%d %s", code, out)
	}
	t.Logf("验收通过：CRUD 全流程正常，原有 %d 条记录原样保留，测试数据已清理", len(before))
}
