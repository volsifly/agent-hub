package agentsessions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
)

func testDB(t *testing.T) *db.DB {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "t.sqlite3"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatalf("schema: %v", err)
	}
	return database
}

func TestExtractSessionKey(t *testing.T) {
	key, cleaned := ExtractSessionKey("帮我改一下代码 [session_key:quota-fix] 顺便测一下")
	if key != "quota-fix" {
		t.Fatalf("key=%q", key)
	}
	if cleaned != "帮我改一下代码 顺便测一下" {
		t.Fatalf("cleaned=%q", cleaned)
	}
	key2, _ := ExtractSessionKey("session_key=my-task 修 bug")
	if key2 != "my-task" {
		t.Fatalf("key2=%q", key2)
	}
	key3, _ := ExtractSessionKey("没有标记的任务")
	if key3 != "" {
		t.Fatalf("key3=%q", key3)
	}
}

func TestNormalizeTopicAndFollowup(t *testing.T) {
	if NormalizeTopic("  修复 BUG！！ ") != "修复 bug" {
		t.Fatalf("topic=%q", NormalizeTopic("  修复 BUG！！ "))
	}
	if !TopicIsFollowup("继续改一下") || !TopicIsFollowup("再优化一下刚才那个") {
		t.Fatalf("followup should match")
	}
	if TopicIsFollowup("全新任务：写排序") {
		t.Fatalf("new task should not match followup")
	}
}

func TestParseCLISessionID(t *testing.T) {
	cases := map[string]string{
		"session id: 0aa9d2ea-208f-47e9-a403-f95d0e5caaee\n":                                                                                                   "0aa9d2ea-208f-47e9-a403-f95d0e5caaee",
		"[mock] resume session: abcdef01-1111-2222-3333-444455556666\nsession_id=12345678-1234-1234-1234-123456789abc\n":                                       "12345678-1234-1234-1234-123456789abc",
		"session_id=ses_a1b2c3d4e5f6a7b8":                                                                                                                      "ses_a1b2c3d4e5f6a7b8",
		"No conversation found with session ID: 01a29648-e657-7306-8a91-b5faf5ae6b12\n":                                                                        "",
		"SESSION_INVALID=yes\nNo conversation found with session ID: 01a29648-e657-7306-8a91-b5faf5ae6b12\nsession id: 11111111-2222-3333-4444-555555555555\n": "11111111-2222-3333-4444-555555555555",
		"没有 id 的输出": "",
	}
	for input, want := range cases {
		if got := ParseCLISessionID(input); got != want {
			t.Fatalf("parse(%q)=%q want %q", input, got, want)
		}
	}
}

func TestLooksLikeResumeFailure(t *testing.T) {
	if !LooksLikeResumeFailure("error: no session found for id") {
		t.Fatalf("should match")
	}
	if !LooksLikeResumeFailure("session does not belong to cwd") {
		t.Fatalf("cwd mismatch should match")
	}
	if LooksLikeResumeFailure("一切正常完成") {
		t.Fatalf("should not match")
	}
}

// 会话失效特征（可扩展）：codebuddy 重启后旧 session 失效输出
// "No conversation found with session ID: xxx"（注意大小写不敏感），
// 以及 codex 等同类错误；正常输出不得误报。
func TestLooksLikeInvalidSession(t *testing.T) {
	hits := []string{
		"No conversation found with session ID: 0aa9d2ea-208f-47e9-a403-f95d0e5caaee",
		"no conversation found with session id",
		"error: conversation not found",
		"no such session: abc",
		"error: no session found for id",
		"thread/resume failed: thread not found",
	}
	for _, s := range hits {
		if !LooksLikeInvalidSession(s) {
			t.Fatalf("应命中会话失效特征: %q", s)
		}
	}
	if LooksLikeInvalidSession("任务已完成，一切正常") {
		t.Fatalf("正常输出不应命中会话失效特征")
	}
}

func TestResolveSessionRules(t *testing.T) {
	database := testDB(t)
	cfg := config.Load()
	cliSession := "99999999-8888-7777-6666-555555555555"

	// 第一次派发：新建计划（key 已算好）
	resolved, err := ResolveSession(database, cfg, "codex", "写一个排序算法", "", "/tmp/w", "", "", false)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if resolved.Reused {
		t.Fatalf("first dispatch should be new")
	}
	// 落库后同主题派发 → 主题命中复用
	if _, err := database.UpsertAgentSession("codex", resolved.SessionKey,
		&cliSession, "/tmp/w", resolved.Topic, nil, nil); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	resolved2, _ := ResolveSession(database, cfg, "codex", "写一个排序算法", "", "/tmp/w", "", "", false)
	if !resolved2.Reused || resolved2.Reason != "topic" || resolved2.CLISessionID != cliSession {
		t.Fatalf("topic reuse failed: %+v", resolved2)
	}
	// 追加式表述 → 同目录最近 active session
	resolved3, _ := ResolveSession(database, cfg, "codex", "继续改一下", "", "/tmp/w", "", "", false)
	if !resolved3.Reused || resolved3.Reason != "followup" {
		t.Fatalf("followup reuse failed: %+v", resolved3)
	}
	// 同 task_id 关联
	if _, err := database.UpsertAgentSession("claude", "claude|/tmp/w|taskkey",
		nil, "/tmp/w", "other", strPtr("task-1"), nil); err != nil {
		t.Fatalf("upsert task: %v", err)
	}
	// claude 无 cli_session_id → _fresh 检查按新建处理（无 id 不可复用）
	resolved4, _ := ResolveSession(database, cfg, "claude", "另一个任务", "task-1", "/tmp/w", "", "", false)
	if resolved4.Reused {
		t.Fatalf("session without cli id should not be reused")
	}
	// force_new 跳过复用
	resolved5, _ := ResolveSession(database, cfg, "codex", "写一个排序算法", "", "/tmp/w", "", "", true)
	if resolved5.Reused {
		t.Fatalf("force_new should skip reuse")
	}
}

// 显式 session_id：按 CLI 会话 id 直接续接——复用表有该 id 时复用该行；
// 没有时也按该 id 直接 resume（session_key 与 hook 登记同构 agent|profile|<id>），
// 且优先级高于 session_key；forceNew（降级新建）时不续接。
func TestResolveSessionByExplicitSessionID(t *testing.T) {
	database := testDB(t)
	cfg := config.Load()
	const sid = "01a1e229-c643-7112-9c82-465649d244e4"

	// 复用表无该 id（外部会话/未被 hook 登记过）：仍按该 id 直接续接
	resolved, err := ResolveSession(database, cfg, "codex", "接着这个会话继续", "",
		"/tmp/w", "some-key", sid, false)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if !resolved.Reused || resolved.Reason != "session_id" || resolved.CLISessionID != sid {
		t.Fatalf("session_id direct resume failed: %+v", resolved)
	}
	if resolved.SessionKey != "codex|profile|"+sid {
		t.Fatalf("session_key 应与 hook 登记同构: %q", resolved.SessionKey)
	}

	// hook 事件登记该 id 后再解析：命中同一行（source=event_hook）
	if _, _, err := database.UpsertHookSession("codex", sid, "/tmp/w"); err != nil {
		t.Fatalf("hook upsert: %v", err)
	}
	resolved2, err := ResolveSession(database, cfg, "codex", "接着这个会话继续", "",
		"/tmp/w", "some-key", sid, false)
	if err != nil {
		t.Fatalf("resolve2: %v", err)
	}
	if !resolved2.Reused || resolved2.Reason != "session_id" || resolved2.CLISessionID != sid {
		t.Fatalf("session_id reuse from table failed: %+v", resolved2)
	}
	if resolved2.SessionRow == nil || resolved2.SessionRow.Source != "event_hook" {
		t.Fatalf("应复用 event_hook 登记行: %+v", resolved2.SessionRow)
	}

	// session_id 优先于 session_key：给了别的命名 key 也按 id 续接
	resolved3, err := ResolveSession(database, cfg, "codex", "接着这个会话继续", "",
		"/tmp/w", "other-name", sid, false)
	if err != nil || !resolved3.Reused || resolved3.Reason != "session_id" || resolved3.CLISessionID != sid {
		t.Fatalf("session_id 应优先于 session_key: %+v err=%v", resolved3, err)
	}

	// forceNew（resume 失败降级）时不按 session_id 续接
	resolved4, err := ResolveSession(database, cfg, "codex", "接着这个会话继续", "",
		"/tmp/w", "", sid, true)
	if err != nil || resolved4.Reused {
		t.Fatalf("force_new 应跳过 session_id 续接: %+v err=%v", resolved4, err)
	}
}

func TestSessionKeyFormats(t *testing.T) {
	k1 := MakeSessionKey("codex", "/tmp/work/", "写 排序")
	k2 := MakeSessionKey("codex", "/tmp/work", "写 排序")
	if k1 != k2 {
		t.Fatalf("path normalization failed: %q vs %q", k1, k2)
	}
	if got := NamedSessionKey("codex", "fix"); got != "codex|named|fix" {
		t.Fatalf("named key=%q", got)
	}
	id := GenerateCLISessionID()
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' {
		t.Fatalf("uuid format wrong: %q", id)
	}
}

func strPtr(s string) *string { return &s }

func TestCodexHookDoesNotShadowDispatch(t *testing.T) {
	database := testDB(t)
	cfg := config.Load()
	if _, _, err := database.UpsertHookSession("codex", "ephemeral", "/tmp/project"); err != nil {
		t.Fatal(err)
	}
	resolve := func(task, key string) *Resolved {
		r, err := ResolveSession(database, cfg, "codex", task, "", "/tmp/project", key, "", false)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	first := resolve("评比视频", "video")
	if first.Reused || first.SessionKey != "codex|named|video" {
		t.Fatal(first)
	}
	RecordUsage(database, first, "real", "", nil)
	for _, r := range []*Resolved{resolve("修改剧本", "video"), resolve("继续改一下", "")} {
		if r.CLISessionID != "real" {
			t.Fatal(r)
		}
	}
	if r := resolve("无关任务", ""); r.Reused {
		t.Fatal(r)
	}
}

// TestCodebuddyExplicitSessionIDMustExist 显式 session_id 不存在或属于其它工作目录时，
// 必须明确报错拒绝派发，禁止静默新建会话冒充续接。
func TestCodebuddyExplicitSessionIDMustExist(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	database := testDB(t)
	cfg := config.Load()
	const foreignSID = "01a29648-e657-7306-8a91-b5faf5ae6b12"
	const localSID = "01a2a12d-e401-77db-8bb1-bc4534cdf5a1"
	foreignCwd := filepath.Join(home, "work", "foreign")
	localCwd := filepath.Join(home, "work", "local")
	foreignDir := filepath.Join(home, ".codebuddy", "projects", CodebuddyProjectDir(foreignCwd))
	localDir := filepath.Join(home, ".codebuddy", "projects", CodebuddyProjectDir(localCwd))
	if err := os.MkdirAll(foreignDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	line := func(sid, cwd string) []byte {
		return []byte(`{"type":"message","sessionId":"` + sid + `","cwd":"` + cwd + `"}` + "\n")
	}
	if err := os.WriteFile(filepath.Join(foreignDir, foreignSID+".jsonl"), line(foreignSID, foreignCwd), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localDir, localSID+".jsonl"), line(localSID, localCwd), 0o600); err != nil {
		t.Fatal(err)
	}
	// 不存在的 id
	if _, err := ResolveSession(database, cfg, "codebuddy", "任务", "", localCwd, "", "ffffffff-0000-0000-0000-000000000000", false); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("不存在的显式 session_id 应报错: %v", err)
	}
	// 跨目录的 id（本次失效 ID 的真实形态）
	if _, err := ResolveSession(database, cfg, "codebuddy", "任务", "", localCwd, "", foreignSID, false); err == nil || !strings.Contains(err.Error(), "其它工作目录") {
		t.Fatalf("跨目录显式 session_id 应报错: %v", err)
	}
	// 同目录真实存在的 id 可续接
	resolved, err := ResolveSession(database, cfg, "codebuddy", "任务", "", localCwd, "", localSID, false)
	if err != nil || !resolved.Reused || resolved.Reason != "session_id" || resolved.CLISessionID != localSID {
		t.Fatalf("同目录显式 session_id 应可续接: %+v %v", resolved, err)
	}
}

// TestReadCodebuddyJSONLHeadMultiLine 验证真实 CodeBuddy JSONL 分行头部格式：
// 第 1 行 message，第 2 行 file-history-snapshot（含 cwd），第 3 行 session-meta（含 sessionId）。
func TestReadCodebuddyJSONLHeadMultiLine(t *testing.T) {
	p := filepath.Join(t.TempDir(), "01a2a12d-e401-77db-8bb1-bc4534cdf5a1.jsonl")
	content := strings.Join([]string{
		`{"id":"m1","type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}`,
		`{"type":"file-history-snapshot","cwd":"/home/volsifly/AI-WORK-SPACE/agent-hub"}`,
		`{"type":"session-meta","sessionId":"01a2a12d-e401-77db-8bb1-bc4534cdf5a1"}`,
	}, "\n") + "\n"
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	sid, cwd := ReadCodebuddyJSONLHead(p)
	if sid != "01a2a12d-e401-77db-8bb1-bc4534cdf5a1" || cwd != "/home/volsifly/AI-WORK-SPACE/agent-hub" {
		t.Fatalf("分行 JSONL 头部解析错误: sid=%q cwd=%q", sid, cwd)
	}
}

// TestCodebuddyNamedBindingResumeAndInvalidError 覆盖：
// (a) 有效绑定同 cwd 续接 + 同会话在途 running 时放行排队；
// (b) 失效/跨目录绑定明确报错（含 session_key 与失效 session_id）且不静默新建；
// (c) 空主题 event_hook/profile_scan 不劫持新命名的 session_key。
func TestCodebuddyNamedBindingResumeAndInvalidError(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	database := testDB(t)
	cfg := config.Load()

	localCwd := filepath.Join(home, "work", "agent-hub")
	otherCwd := filepath.Join(home, "work", "default")
	localDir := filepath.Join(home, ".codebuddy", "projects", CodebuddyProjectDir(localCwd))
	otherDir := filepath.Join(home, ".codebuddy", "projects", CodebuddyProjectDir(otherCwd))
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeMultiLine := func(dir, sid, cwd string) {
		body := strings.Join([]string{
			`{"type":"message","role":"user"}`,
			`{"type":"file-history-snapshot","cwd":"` + cwd + `"}`,
			`{"type":"session-meta","sessionId":"` + sid + `"}`,
		}, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(dir, sid+".jsonl"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 空主题 hook 会话不得劫持新命名 session_key
	if _, _, err := database.UpsertHookSession("codebuddy", "hook-ephemeral-id", localCwd); err != nil {
		t.Fatal(err)
	}
	first, err := ResolveSession(database, cfg, "codebuddy", "新建任务", "", localCwd, "demo-key", "", false)
	if err != nil {
		t.Fatalf("新建命名会话不应报错: %v", err)
	}
	if first.Reused || first.SessionKey != "codebuddy|named|demo-key" {
		t.Fatalf("空主题 hook 不应劫持新命名会话: %+v", first)
	}

	// 登记有效会话绑定（尚未落盘 .jsonl，但有在途 running run → 允许同会话排队）
	const validSID = "11111111-2222-3333-4444-555555555555"
	RecordUsage(database, first, validSID, "", nil)
	inFlightRunID, err := database.InsertRun("default", 0, "codebuddy", "新建任务", "prompt", "cmd",
		localCwd, strPtr(validSID), false, "running", "cli:"+validSID)
	if err != nil {
		t.Fatal(err)
	}
	queuedHit, err := ResolveSession(database, cfg, "codebuddy", "补充说明", "", localCwd, "demo-key", "", false)
	if err != nil || !queuedHit.Reused || queuedHit.CLISessionID != validSID {
		t.Fatalf("在途同会话应放行排队: %+v err=%v", queuedHit, err)
	}
	// 在途结束后若 .jsonl 仍不存在 → 必须明确报错（含 session_key 与失效 session_id）
	if _, err := database.FinishRun(inFlightRunID, "done", nil, nil, 1000, "ok"); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveSession(database, cfg, "codebuddy", "第三轮", "", localCwd, "demo-key", "", false); err == nil {
		t.Fatal("缺少 .jsonl 时应明确报错，不得静默新建")
	} else if !strings.Contains(err.Error(), "codebuddy|named|demo-key") || !strings.Contains(err.Error(), validSID) {
		t.Fatalf("报错应指明 session_key 与失效 session_id: %v", err)
	}

	// .jsonl 真实存在同 cwd → 有效续接
	writeMultiLine(localDir, validSID, localCwd)
	resumed, err := ResolveSession(database, cfg, "codebuddy", "第三轮", "", localCwd, "demo-key", "", false)
	if err != nil || !resumed.Reused || resumed.Reason != "explicit_key" || resumed.CLISessionID != validSID {
		t.Fatalf("有效绑定同 cwd 应正常续接: %+v err=%v", resumed, err)
	}

	// 跨 cwd 续接（run#854 场景）：绑定属于 otherCwd，本次 cwd=localCwd → 明确报错并指明 session_key/id/目录
	const crossSID = "01a2a12d-e401-77db-8bb1-bc4534cdf5a1"
	writeMultiLine(otherDir, crossSID, otherCwd)
	if _, err := database.UpsertAgentSession("codebuddy", "codebuddy|named|cross-key",
		strPtr(crossSID), otherCwd, "跨目录任务", nil, nil); err != nil {
		t.Fatal(err)
	}
	_, err = ResolveSession(database, cfg, "codebuddy", "继续", "", localCwd, "cross-key", "", false)
	if err == nil {
		t.Fatal("跨目录续接必须报错")
	}
	for _, want := range []string{"codebuddy|named|cross-key", crossSID, otherCwd, "其它工作目录"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("跨目录报错缺少 %q: %v", want, err)
		}
	}
	// 原绑定必须保留（未清空/未关闭）
	kept, gerr := database.FindActiveSessionByKey("codebuddy|named|cross-key")
	if gerr != nil || kept == nil || strOrEmpty(kept.CLISessionID) != crossSID {
		t.Fatalf("续接失败后应保留原绑定: %+v err=%v", kept, gerr)
	}
}

// TestCodebuddyResumeAutoAlignsBoundCwd 覆盖：
// (a) 绑定在 .../work/hongling 的 session_id，用子目录 .../work/hongling/hongling-frontend
//     派发续接时，自动将工作目录纠偏到原绑定目录 .../work/hongling，不再被 --resume 隔离拒绝；
// (b) 无 session_id 的新派发仍落在子目录 .../work/hongling/hongling-frontend，不受影响。
func TestCodebuddyResumeAutoAlignsBoundCwd(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	database := testDB(t)
	cfg := config.Load()

	boundCwd := filepath.Join(home, "work", "hongling")
	subCwd := filepath.Join(boundCwd, "hongling-frontend")
	if err := os.MkdirAll(subCwd, 0o755); err != nil {
		t.Fatal(err)
	}
	const sid = "d1c6a20d-7be4-a221-66da-87e0fc1e28ae"
	projDir := filepath.Join(home, ".codebuddy", "projects", CodebuddyProjectDir(boundCwd))
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	jsonl := `{"type":"message","sessionId":"` + sid + `","cwd":"` + boundCwd + `"}` + "\n"
	if err := os.WriteFile(filepath.Join(projDir, sid+".jsonl"), []byte(jsonl), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := database.UpsertAgentSession("codebuddy", "codebuddy|named|hongling-review",
		strPtr(sid), boundCwd, "鸿灵代码审查", nil, nil); err != nil {
		t.Fatal(err)
	}

	// (a) 显式 session_id 在子目录派发续接 → 自动纠偏到 boundCwd
	resolved, err := ResolveSession(database, cfg, "codebuddy", "续核前端代码", "", subCwd, "", sid, false)
	if err != nil {
		t.Fatalf("子目录续接应自动纠偏到原绑定目录，实际报错: %v", err)
	}
	if !resolved.Reused || resolved.CLISessionID != sid || resolved.ProjectPath != boundCwd {
		t.Fatalf("续接结果不符: reused=%v sid=%q projectPath=%q (期望 %q)",
			resolved.Reused, resolved.CLISessionID, resolved.ProjectPath, boundCwd)
	}

	// (b) 无 session_id 的全新派发 → 保持子目录 subCwd，不受影响
	fresh, err := ResolveSession(database, cfg, "codebuddy", "全新前端任务", "", subCwd, "", "", false)
	if err != nil {
		t.Fatalf("新派发不应报错: %v", err)
	}
	if fresh.Reused || fresh.ProjectPath != subCwd {
		t.Fatalf("新派发工作目录应保持 %q，实际 reused=%v projectPath=%q", subCwd, fresh.Reused, fresh.ProjectPath)
	}
}
