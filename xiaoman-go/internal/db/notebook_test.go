// notebook_test.go 小满记事本数据层测试：主题按 key upsert、条目时间线、
// 列表聚合（条目数/最新条目）与过滤搜索。
package db

import (
	"testing"
)

func TestNotebookTopicUpsertByKey(t *testing.T) {
	database := openTestDB(t)
	// 建档：title 缺省用 key 兜底，status 默认 active
	tp, err := database.UpsertNotebookTopicByKey("ui-redesign", NotebookTopicUpdate{})
	if err != nil {
		t.Fatalf("upsert create: %v", err)
	}
	if tp.ID <= 0 || tp.Key != "ui-redesign" || tp.Title != "ui-redesign" || tp.Status != "active" {
		t.Fatalf("unexpected topic: %+v", tp)
	}
	// 同 key 再次 upsert 不重复建档；非空字段才覆盖
	same, err := database.UpsertNotebookTopicByKey("ui-redesign", NotebookTopicUpdate{
		Title: strPtr("agent-hub UI 改版"), Status: strPtr("done"),
	})
	if err != nil {
		t.Fatalf("upsert update: %v", err)
	}
	if same.ID != tp.ID {
		t.Fatalf("same key should reuse row: %d vs %d", same.ID, tp.ID)
	}
	if same.Title != "agent-hub UI 改版" || same.Status != "done" {
		t.Fatalf("fields not updated: %+v", same)
	}
	// 空字段保留原值
	keep, err := database.UpsertNotebookTopicByKey("ui-redesign", NotebookTopicUpdate{})
	if err != nil {
		t.Fatalf("upsert keep: %v", err)
	}
	if keep.Title != "agent-hub UI 改版" || keep.Status != "done" {
		t.Fatalf("empty args should keep original: %+v", keep)
	}
	// 非法状态拒绝
	if _, err := database.UpsertNotebookTopicByKey("bad", NotebookTopicUpdate{Status: strPtr("nope")}); err == nil {
		t.Fatal("invalid status should be rejected")
	}
	// 空 key 拒绝
	if _, err := database.UpsertNotebookTopicByKey("  ", NotebookTopicUpdate{}); err == nil {
		t.Fatal("empty key should be rejected")
	}
	// 按 key / id 查询一致
	byKey, err := database.GetNotebookTopicByKey("ui-redesign")
	if err != nil || byKey == nil || byKey.ID != tp.ID {
		t.Fatalf("get by key: %+v err=%v", byKey, err)
	}
	byID, err := database.GetNotebookTopicByID(tp.ID)
	if err != nil || byID == nil || byID.Key != "ui-redesign" {
		t.Fatalf("get by id: %+v err=%v", byID, err)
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
	if _, err := database.InsertNotebookEntry(tp.ID, "web", "request", "  ", ""); err == nil {
		t.Fatal("empty content should be rejected")
	}
	if _, err := database.InsertNotebookEntry(tp.ID, "web", "bogus", "x", ""); err == nil {
		t.Fatal("invalid entry_type should be rejected")
	}
	// 追加多条不同 entry_type，时间线按 id 升序
	sequence := []struct{ channel, etype, content string }{
		{"web", "request", "用户要求新增记事本功能"},
		{"web", "decision", "以 topic 为单位聚合，表放现有 SQLite"},
		{"web", "dispatch", "派发给 codex 实现，task_id=t-123"},
		{"web", "progress", "数据层与 API 完成"},
		{"agent_hook", "result", "构建与接口验证通过，功能上线"},
	}
	for i, s := range sequence {
		e, err := database.InsertNotebookEntry(tp.ID, s.channel, s.etype, s.content, "")
		if err != nil {
			t.Fatalf("insert entry %d: %v", i, err)
		}
		if e.ID <= 0 || e.TopicID != tp.ID || e.EntryType != s.etype || e.Content != s.content {
			t.Fatalf("entry %d mismatch: %+v", i, e)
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
		if e.EntryType != sequence[i].etype || e.Content != sequence[i].content {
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
	if got.LastEntryType != "result" || got.LastEntryContent != sequence[len(sequence)-1].content {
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
		key, title, status, tags, summary string
	}{
		{"task-a", "任务 A", "active", "infra", "第一批事项"},
		{"task-b", "任务 B", "done", "infra", "已完成事项"},
		{"task-c", "任务 C", "paused", "docs", "暂停中的事项"},
		{"task-d", "任务 D", "dropped", "", "已放弃事项"},
	}
	for _, f := range fixtures {
		if _, err := database.UpsertNotebookTopicByKey(f.key, NotebookTopicUpdate{
			Title: strPtr(f.title), Status: strPtr(f.status),
			Tags: strPtr(f.tags), Summary: strPtr(f.summary),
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
	done, err := database.ListNotebookTopics("done", "", 10)
	if err != nil || len(done) != 1 || done[0].Key != "task-b" {
		t.Fatalf("filter done: %+v err=%v", done, err)
	}
	// 关键词命中 title / summary / tags
	byTitle, err := database.ListNotebookTopics("", "任务 B", 10)
	if err != nil || len(byTitle) != 1 || byTitle[0].Key != "task-b" {
		t.Fatalf("search title: %+v err=%v", byTitle, err)
	}
	bySummary, err := database.ListNotebookTopics("", "暂停中", 10)
	if err != nil || len(bySummary) != 1 || bySummary[0].Key != "task-c" {
		t.Fatalf("search summary: %+v err=%v", bySummary, err)
	}
	byTags, err := database.ListNotebookTopics("", "docs", 10)
	if err != nil || len(byTags) != 1 || byTags[0].Key != "task-c" {
		t.Fatalf("search tags: %+v err=%v", byTags, err)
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

func TestNotebookUpdateByID(t *testing.T) {
	database := openTestDB(t)
	tp, err := database.UpsertNotebookTopicByKey("patch-me", NotebookTopicUpdate{Title: strPtr("原标题")})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	// PATCH 语义：nil 保留原值
	updated, err := database.UpdateNotebookTopicByID(tp.ID, NotebookTopicUpdate{Status: strPtr("paused")})
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	if updated == nil || updated.Status != "paused" || updated.Title != "原标题" {
		t.Fatalf("patch result: %+v", updated)
	}
	// 非法状态拒绝
	if _, err := database.UpdateNotebookTopicByID(tp.ID, NotebookTopicUpdate{Status: strPtr("x")}); err == nil {
		t.Fatal("invalid status should be rejected")
	}
	// 不存在的 id 返回 nil, nil
	miss, err := database.UpdateNotebookTopicByID(99999, NotebookTopicUpdate{Title: strPtr("x")})
	if err != nil || miss != nil {
		t.Fatalf("missing id should return nil,nil: %+v err=%v", miss, err)
	}
}
