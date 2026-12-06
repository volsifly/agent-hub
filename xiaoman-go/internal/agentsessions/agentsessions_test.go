package agentsessions

import (
	"path/filepath"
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
		"session id: 0aa9d2ea-208f-47e9-a403-f95d0e5caaee\n":                                                             "0aa9d2ea-208f-47e9-a403-f95d0e5caaee",
		"[mock] resume session: abcdef01-1111-2222-3333-444455556666\nsession_id=12345678-1234-1234-1234-123456789abc\n": "12345678-1234-1234-1234-123456789abc",
		"session_id=ses_a1b2c3d4e5f6a7b8":                                                                                "ses_a1b2c3d4e5f6a7b8",
		"没有 id 的输出":                                                                                                      "",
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
