// notebook_test.go 小满记事本数据层测试：主题按 topic_key upsert、条目时间线、
// 列表聚合（条目数/最新条目）、过滤搜索、状态/类型归一与删除。
package db

import (
	"testing"
)

func TestNotebookStatusKindNormalize(t *testing.T) {
	// 规范值原样通过
	if s, ok := NormalizeNotebookStatus("进行中"); !ok || s != NotebookStatusActive {
		t.Fatalf("normalize 进行中: %q %v", s, ok)
	}
	// 英文别名归一
	cases := map[string]string{
		"active": NotebookStatusActive, "DONE": NotebookStatusDone,
		"interrupted": NotebookStatusInterrupted, "paused": NotebookStatusPaused,
		"dropped": NotebookStatusPaused,
	}
	for in, want := range cases {
		if s, ok := NormalizeNotebookStatus(in); !ok || s != want {
			t.Fatalf("status alias %q -> %q %v, want %q", in, s, ok, want)
		}
	}
	if _, ok := NormalizeNotebookStatus("bogus"); ok {
		t.Fatal("bogus status should be rejected")
	}
	if k, ok := NormalizeNotebookKind("dispatch"); !ok || k != NotebookKindDispatch {
		t.Fatalf("kind alias dispatch: %q %v", k, ok)
	}
	if k, ok := NormalizeNotebookKind("需求"); !ok || k != NotebookKindRequest {
		t.Fatalf("kind canonical: %q %v", k, ok)
	}
	if _, ok := NormalizeNotebookKind("bogus"); ok {
		t.Fatal("bogus kind should be rejected")
	}
}

func TestNotebookTopicUpsertByKey(t *testing.T) {
	database := openTestDB(t)
	// 建档：title 缺省用 key 兜底，status 默认 进行中
	tp, err := database.UpsertNotebookTopicByKey("ui-redesign", NotebookTopicUpdate{})
	if err != nil {
		t.Fatalf("upsert create: %v", err)
	}
	if tp.ID <= 0 || tp.TopicKey != "ui-redesign" || tp.Title != "ui-redesign" || tp.Status != NotebookStatusActive {
		t.Fatalf("unexpected topic: %+v", tp)
	}
	// 同 key 再次 upsert 不重复建档；非空字段才覆盖
	same, err := database.UpsertNotebookTopicByKey("ui-redesign", NotebookTopicUpdate{
		Title: strPtr("agent-hub UI 改版"), Status: strPtr(NotebookStatusDone),
	})
	if err != nil {
		t.Fatalf("upsert update: %v", err)
	}
	if same.ID != tp.ID {
		t.Fatalf("same key should reuse row: %d vs %d", same.ID, tp.ID)
	}
	if same.Title != "agent-hub UI 改版" || same.Status != NotebookStatusDone {
		t.Fatalf("fields not updated: %+v", same)
	}
	// 空字段保留原值
	keep, err := database.UpsertNotebookTopicByKey("ui-redesign", NotebookTopicUpdate{})
	if err != nil {
		t.Fatalf("upsert keep: %v", err)
	}
	if keep.Title != "agent-hub UI 改版" || keep.Status != NotebookStatusDone {
		t.Fatalf("empty args should keep original: %+v", keep)
	}
	// 非法状态拒绝（规范值之外）
	if _, err := database.UpsertNotebookTopicByKey("bad", NotebookTopicUpdate{Status: strPtr("nope")}); err == nil {
		t.Fatal("invalid status should be rejected")
	}
	// 空 key 拒绝
	if _, err := database.UpsertNotebookTopicByKey("  ", NotebookTopicUpdate{}); err == nil {
		t.Fatal("empty key should be rejected")
	}
	// 按 key 查询一致
	byKey, err := database.GetNotebookTopicByKey("ui-redesign")
	if err != nil || byKey == nil || byKey.ID != tp.ID {
		t.Fatalf("get by key: %+v err=%v", byKey, err)
	}
	// 不存在返回 nil, nil
	miss, err := database.GetNotebookTopicByKey("no-such-key")
	if err != nil || miss != nil {
		t.Fatalf("missing key should return nil,nil: %+v err=%v", miss, err)
	}
}

func TestNotebookEntryTimelineAndList(t *testing.T) {
	database := openTestDB(t)
	tp, err := database.UpsertNotebookTopicByKey("notebook-feature", NotebookTopicUpdate{
		Title: strPtr("小满记事本功能"),
	})
	if err != nil {
		t.Fatalf("create topic: %v", err)
	}
	// 空 content / 非法类型拒绝
	if _, err := database.InsertNotebookEntry(tp.ID, NotebookKindRequest, "  ", "", "", "user"); err == nil {
		t.Fatal("empty content should be rejected")
	}
	if _, err := database.InsertNotebookEntry(tp.ID, "bogus", "x", "", "", "user"); err == nil {
		t.Fatal("invalid kind should be rejected")
	}
	// 追加多条不同 kind，时间线按 id 升序
	sequence := []struct{ kind, content, taskID, agent, actor string }{
		{NotebookKindRequest, "用户要求新增记事本功能", "", "", "user"},
		{NotebookKindDispatch, "派发给 codex 实现，task_id=t-123", "t-123", "codex", "xiaoman"},
		{NotebookKindProgress, "数据层与 API 完成", "t-123", "codex", "xiaoman"},
		{NotebookKindInterrupt, "用户临时叫停去修输入框问题", "t-123", "codex", "xiaoman"},
		{NotebookKindResume, "恢复开发", "t-123", "codex", "xiaoman"},
		{NotebookKindResult, "构建与接口验证通过，功能上线", "t-123", "codex", "xiaoman"},
	}
	for i, s := range sequence {
		e, err := database.InsertNotebookEntry(tp.ID, s.kind, s.content, s.taskID, s.agent, s.actor)
		if err != nil {
			t.Fatalf("insert entry %d: %v", i, err)
		}
		if e.ID <= 0 || e.TopicID != tp.ID || e.Kind != s.kind || e.Content != s.content {
			t.Fatalf("entry %d mismatch: %+v", i, e)
		}
		if e.TaskID != s.taskID || e.Agent != s.agent || e.Actor != s.actor {
			t.Fatalf("entry %d refs mismatch: %+v", i, e)
		}
		if e.Ts == "" {
			t.Fatalf("entry %d ts should be set", i)
		}
	}
	entries, err := database.ListNotebookEntries(tp.ID, 0)
	if err != nil {
		t.Fatalf("list entries: %v", err)
	}
	if len(entries) != len(sequence) {
		t.Fatalf("expected %d entries, got %d", len(sequence), len(entries))
	}
	for i, e := range entries {
		if e.Kind != sequence[i].kind || e.Content != sequence[i].content {
			t.Fatalf("timeline order broken at %d: %+v", i, e)
		}
	}
	// 列表聚合：entry_count 与最新条目
	topics, err := database.ListNotebookTopics("", "", 10)
	if err != nil {
		t.Fatalf("list topics: %v", err)
	}
	if len(topics) != 1 {
		t.Fatalf("expected 1 topic, got %d", len(topics))
	}
	got := topics[0]
	if got.EntryCount != int64(len(sequence)) {
		t.Fatalf("entry_count=%d, want %d", got.EntryCount, len(sequence))
	}
	if got.LastEntryKind != NotebookKindResult || got.LastEntryContent != sequence[len(sequence)-1].content {
		t.Fatalf("last entry wrong: %+v", got)
	}
	if got.LastEntryAt == "" {
		t.Fatal("last_entry_at should be set")
	}
	// 追加条目应推进主题 updated_at
	if got.UpdatedAt != got.LastEntryAt {
		t.Fatalf("updated_at(%s) should track last entry(%s)", got.UpdatedAt, got.LastEntryAt)
	}
}

func TestNotebookListFilterAndSearch(t *testing.T) {
	database := openTestDB(t)
	fixtures := []struct {
		key, title, status string
	}{
		{"task-a", "任务 A", NotebookStatusActive},
		{"task-b", "任务 B", NotebookStatusDone},
		{"task-c", "任务 C", NotebookStatusPaused},
		{"task-d", "任务 D", NotebookStatusInterrupted},
	}
	for _, f := range fixtures {
		if _, err := database.UpsertNotebookTopicByKey(f.key, NotebookTopicUpdate{
			Title: strPtr(f.title), Status: strPtr(f.status),
		}); err != nil {
			t.Fatalf("seed %s: %v", f.key, err)
		}
	}
	// 全量：updated_at 倒序（同一时间戳时 id 倒序）
	all, err := database.ListNotebookTopics("", "", 10)
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if len(all) != len(fixtures) {
		t.Fatalf("expected %d topics, got %d", len(fixtures), len(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i-1].UpdatedAt < all[i].UpdatedAt {
			t.Fatalf("list not sorted by updated_at desc: %+v", all)
		}
	}
	// 状态过滤
	done, err := database.ListNotebookTopics(NotebookStatusDone, "", 10)
	if err != nil || len(done) != 1 || done[0].TopicKey != "task-b" {
		t.Fatalf("filter done: %+v err=%v", done, err)
	}
	// 关键词命中 title / topic_key
	byTitle, err := database.ListNotebookTopics("", "任务 B", 10)
	if err != nil || len(byTitle) != 1 || byTitle[0].TopicKey != "task-b" {
		t.Fatalf("search title: %+v err=%v", byTitle, err)
	}
	byKey, err := database.ListNotebookTopics("", "task-c", 10)
	if err != nil || len(byKey) != 1 || byKey[0].TopicKey != "task-c" {
		t.Fatalf("search key: %+v err=%v", byKey, err)
	}
	// LIKE 通配符转义：字面 % 不应当通配符
	none, err := database.ListNotebookTopics("", "%", 10)
	if err != nil || len(none) != 0 {
		t.Fatalf("literal %% should match nothing: %+v err=%v", none, err)
	}
	// limit 生效
	limited, err := database.ListNotebookTopics("", "", 2)
	if err != nil || len(limited) != 2 {
		t.Fatalf("limit: %+v err=%v", limited, err)
	}
	// 非法状态过滤报错
	if _, err := database.ListNotebookTopics("bogus", "", 10); err == nil {
		t.Fatal("invalid status filter should be rejected")
	}
}

func TestNotebookUpdateAndDeleteByKey(t *testing.T) {
	database := openTestDB(t)
	tp, err := database.UpsertNotebookTopicByKey("patch-me", NotebookTopicUpdate{Title: strPtr("原标题")})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := database.InsertNotebookEntry(tp.ID, NotebookKindRequest, "第一条", "", "", "user"); err != nil {
		t.Fatalf("insert entry: %v", err)
	}
	// PATCH 语义：nil 保留原值
	updated, err := database.UpdateNotebookTopicByKey("patch-me", NotebookTopicUpdate{Status: strPtr(NotebookStatusPaused)})
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if updated == nil || updated.Status != NotebookStatusPaused || updated.Title != "原标题" {
		t.Fatalf("patch result: %+v", updated)
	}
	// 非法状态拒绝
	if _, err := database.UpdateNotebookTopicByKey("patch-me", NotebookTopicUpdate{Status: strPtr("x")}); err == nil {
		t.Fatal("invalid status should be rejected")
	}
	// 不存在的 key 返回 nil, nil
	miss, err := database.UpdateNotebookTopicByKey("no-such", NotebookTopicUpdate{Title: strPtr("x")})
	if err != nil || miss != nil {
		t.Fatalf("missing key should return nil,nil: %+v err=%v", miss, err)
	}
	// 删除：连条目一起删
	ok, err := database.DeleteNotebookTopic("patch-me")
	if err != nil || !ok {
		t.Fatalf("delete: %v err=%v", ok, err)
	}
	again, err := database.DeleteNotebookTopic("patch-me")
	if err != nil || again {
		t.Fatalf("delete twice should be (false,nil): %v err=%v", again, err)
	}
	left, err := database.GetNotebookTopicByKey("patch-me")
	if err != nil || left != nil {
		t.Fatalf("topic should be gone: %+v err=%v", left, err)
	}
}
