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

func TestResolveSessionRules(t *testing.T) {
	database := testDB(t)
	cfg := config.Load()
	cliSession := "99999999-8888-7777-6666-555555555555"

	// 第一次派发：新建计划（key 已算好）
	resolved, err := ResolveSession(database, cfg, "codex", "写一个排序算法", "", "/tmp/w", "", false)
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
	resolved2, _ := ResolveSession(database, cfg, "codex", "写一个排序算法", "", "/tmp/w", "", false)
	if !resolved2.Reused || resolved2.Reason != "topic" || resolved2.CLISessionID != cliSession {
		t.Fatalf("topic reuse failed: %+v", resolved2)
	}
	// 追加式表述 → 同目录最近 active session
	resolved3, _ := ResolveSession(database, cfg, "codex", "继续改一下", "", "/tmp/w", "", false)
	if !resolved3.Reused || resolved3.Reason != "followup" {
		t.Fatalf("followup reuse failed: %+v", resolved3)
	}
	// 同 task_id 关联
	if _, err := database.UpsertAgentSession("claude", "claude|/tmp/w|taskkey",
		nil, "/tmp/w", "other", strPtr("task-1"), nil); err != nil {
		t.Fatalf("upsert task: %v", err)
	}
	// claude 无 cli_session_id → _fresh 检查按新建处理（无 id 不可复用）
	resolved4, _ := ResolveSession(database, cfg, "claude", "另一个任务", "task-1", "/tmp/w", "", false)
	if resolved4.Reused {
		t.Fatalf("session without cli id should not be reused")
	}
	// force_new 跳过复用
	resolved5, _ := ResolveSession(database, cfg, "codex", "写一个排序算法", "", "/tmp/w", "", true)
	if resolved5.Reused {
		t.Fatalf("force_new should skip reuse")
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
