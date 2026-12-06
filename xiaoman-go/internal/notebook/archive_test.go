// archive_test.go 归档/恢复单元测试：archive/ 子目录移动存储、
// 默认列表排除、归档区列表与排序、归档态追加不丢内容且不自动恢复、
// 恢复后回到默认列表、幂等与边界。
package notebook

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mustAppend(t *testing.T, s *Store, key, title, summary string) {
	t.Helper()
	if _, err := s.Append(key, title, summary); err != nil {
		t.Fatalf("append %s: %v", key, err)
	}
}

func TestArchiveThenDefaultListHidesAndArchiveListShows(t *testing.T) {
	s := NewStore(t.TempDir())
	mustAppend(t, s, "task-a", "任务 A", "第一条结论")
	mustAppend(t, s, "task-b", "任务 B", "第二条结论")

	// 归档 task-a：文件移入 archive/ 子目录，正文原样保留
	tp, err := s.Archive("task-a")
	if err != nil {
		t.Fatalf("archive: %v", err)
	}
	if !tp.Archived {
		t.Fatalf("topic should be archived: %+v", tp)
	}
	if want := filepath.Join("archive", "task-a.md"); !strings.HasSuffix(filepath.ToSlash(tp.Path), want) {
		t.Fatalf("archived path should be in archive/: %s", tp.Path)
	}
	md, err := os.ReadFile(tp.Path)
	if err != nil {
		t.Fatalf("archived file should exist: %v", err)
	}
	if !strings.Contains(string(md), "第一条结论") || !strings.HasPrefix(string(md), "# 任务 A") {
		t.Fatalf("archived file content changed/lost:\n%s", md)
	}
	// 主目录原文件应已移走
	if _, err := os.Stat(filepath.Join(s.Dir(), "task-a.md")); !os.IsNotExist(err) {
		t.Fatalf("original file should be moved away, err=%v", err)
	}

	// 默认列表不再返回归档主题
	active, err := s.List("", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].Key != "task-b" {
		t.Fatalf("default list should only contain task-b, got %+v", active)
	}
	// 归档区列表能列出（按更新时间倒序）
	arch, err := s.ListArchived("", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(arch) != 1 || arch[0].Key != "task-a" || !arch[0].Archived {
		t.Fatalf("archived list should contain task-a: %+v", arch)
	}
	// keyword 搜索对归档区同样生效
	hit, err := s.ListArchived("任务 A", 0)
	if err != nil || len(hit) != 1 || hit[0].Key != "task-a" {
		t.Fatalf("archived keyword search: %+v err=%v", hit, err)
	}
	// 计数
	activeN, archN, err := s.Counts()
	if err != nil || activeN != 1 || archN != 1 {
		t.Fatalf("counts: active=%d archived=%d err=%v", activeN, archN, err)
	}

	// 恢复：回到默认列表，归档区清空
	tp, err = s.Restore("task-a")
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	if tp.Archived {
		t.Fatalf("restored topic should not be archived: %+v", tp)
	}
	active, _ = s.List("", 0)
	if len(active) != 2 {
		t.Fatalf("after restore default list should have 2 topics: %+v", active)
	}
	arch, _ = s.ListArchived("", 0)
	if len(arch) != 0 {
		t.Fatalf("archive should be empty after restore: %+v", arch)
	}
	if _, err := os.Stat(filepath.Join(s.Dir(), "task-a.md")); err != nil {
		t.Fatalf("restored file should be back in main dir: %v", err)
	}
}

func TestAppendToArchivedKeepsStateAndContent(t *testing.T) {
	s := NewStore(t.TempDir())
	mustAppend(t, s, "old-topic", "老主题", "早期结论")
	if _, err := s.Archive("old-topic"); err != nil {
		t.Fatal(err)
	}

	// 归档态追加：必须允许、内容完整、且不自动取消归档
	tp, err := s.Append("old-topic", "", "归档后补充的新结论")
	if err != nil {
		t.Fatalf("append to archived topic should work: %v", err)
	}
	if !tp.Archived {
		t.Fatalf("append must NOT unarchive: %+v", tp)
	}
	if tp.Latest != "归档后补充的新结论" {
		t.Fatalf("latest should be the new line: %q", tp.Latest)
	}

	// 默认列表仍看不到；归档区仍有
	active, _ := s.List("", 0)
	if len(active) != 0 {
		t.Fatalf("archived topic must stay out of default list after append: %+v", active)
	}
	arch, _ := s.ListArchived("", 0)
	if len(arch) != 1 || arch[0].Key != "old-topic" {
		t.Fatalf("archived list should still contain topic: %+v", arch)
	}

	// Get 可读且报告归档态；两段内容一字不丢，文件仍在 archive/
	got, md, err := s.Get("old-topic")
	if err != nil {
		t.Fatalf("get archived: %v", err)
	}
	if !got.Archived || !strings.HasSuffix(filepath.ToSlash(got.Path), "/archive/old-topic.md") {
		t.Fatalf("get should report archived state+path: %+v", got)
	}
	for _, want := range []string{"# 老主题", "早期结论", "归档后补充的新结论"} {
		if !strings.Contains(md, want) {
			t.Fatalf("md missing %q:\n%s", want, md)
		}
	}
}

func TestArchiveRestoreEdgeCases(t *testing.T) {
	s := NewStore(t.TempDir())
	// 不存在的主题
	if _, err := s.Archive("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("archive missing should ErrNotFound, got %v", err)
	}
	if _, err := s.Restore("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("restore missing should ErrNotFound, got %v", err)
	}
	if _, err := s.Archive(" "); err == nil {
		t.Fatal("archive empty key should error")
	}
	if _, err := s.Restore(""); err == nil {
		t.Fatal("restore empty key should error")
	}
	// 幂等：重复归档/恢复不报错、不复制文件
	mustAppend(t, s, "k1", "主题 K", "内容")
	if _, err := s.Archive("k1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Archive("k1"); err != nil {
		t.Fatalf("archive twice should be idempotent: %v", err)
	}
	if _, err := s.Restore("k1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Restore("k1"); err != nil {
		t.Fatalf("restore on active topic should be idempotent: %v", err)
	}
	// 删除会同时清理归档区
	if _, err := s.Archive("k1"); err != nil {
		t.Fatal(err)
	}
	ok, err := s.Delete("k1")
	if err != nil || !ok {
		t.Fatalf("delete archived topic: ok=%v err=%v", ok, err)
	}
	if _, _, err := s.Get("k1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get after delete should ErrNotFound, got %v", err)
	}
}

func TestListArchivedSortedByUpdatedAtDesc(t *testing.T) {
	s := NewStore(t.TempDir())
	if err := os.MkdirAll(s.ArchiveDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	// 手工放两份带不同记录时间戳的归档文件（绕开分钟级时间戳相同的等待）
	files := map[string]string{
		"old-one.md": "# 旧主题\n\n## 2026-01-01 10:00\n一月归档结论\n",
		"new-two.md": "# 新主题\n\n## 2026-06-15 09:30\n六月归档结论\n",
		"not-md.txt": "should be ignored",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(s.ArchiveDir(), name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	arch, err := s.ListArchived("", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(arch) != 2 {
		t.Fatalf("want 2 archived topics (txt ignored), got %+v", arch)
	}
	if arch[0].Key != "new-two" || arch[1].Key != "old-one" {
		t.Fatalf("archived list should be sorted by updated_at desc: %+v", arch)
	}
	for _, tp := range arch {
		if !tp.Archived {
			t.Fatalf("archived list items must be marked archived: %+v", tp)
		}
	}
}
