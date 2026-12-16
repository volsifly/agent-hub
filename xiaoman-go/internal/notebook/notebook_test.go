// notebook_test.go md 文件存储单元测试：安全化文件名、建档/追加、
// 标题更新、列表过滤排序、读取与删除。
package notebook

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSanitizeKey(t *testing.T) {
	cases := map[string]string{
		"codexapp-password-fix": "codexapp-password-fix",
		"  hello world  ":       "hello-world",
		"a/b\\c:d*e?f\"g<h>i|j": "a-b-c-d-e-f-g-h-i-j",
		"..":                    "topic",
		"":                      "topic",
		"。。。":                   "topic",
		"主题-测试":                 "主题-测试", // CJK 保留
		".hidden":               "hidden",
		"trailing--dash-":       "trailing--dash",
	}
	for in, want := range cases {
		if got := SanitizeKey(in); got != want {
			t.Errorf("SanitizeKey(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("ab", 60) // 120 runes
	if got := SanitizeKey(long); len([]rune(got)) != 80 {
		t.Errorf("long key should be capped to 80 runes, got %d", len([]rune(got)))
	}
}

func TestAppendCreateAndParse(t *testing.T) {
	s := NewStore(t.TempDir())
	tp, err := s.Append("codexapp-password-fix", "codexapp(5900) 密码修复", "用户要求改密码，已定位原因并修复。")
	if err != nil {
		t.Fatalf("append create: %v", err)
	}
	if tp.Title != "codexapp(5900) 密码修复" || tp.Key != "codexapp-password-fix" {
		t.Fatalf("topic meta wrong: %+v", tp)
	}
	if tp.Latest == "" || strings.Contains(tp.Latest, "**") {
		t.Fatalf("latest should be plain text: %q", tp.Latest)
	}
	if _, err := os.Stat(tp.Path); err != nil {
		t.Fatalf("file should exist: %v", err)
	}
	// 追加第二条：标题保留、latest 更新为最新一条、updatedAt 推进
	time.Sleep(1100 * time.Millisecond) // 保证时间戳分钟级可区分不必要，但 mtime 区分有益
	tp2, err := s.Append("codexapp-password-fix", "", "**新结论**：验证通过 `200`。")
	if err != nil {
		t.Fatalf("append second: %v", err)
	}
	if tp2.Title != "codexapp(5900) 密码修复" {
		t.Fatalf("title should persist: %+v", tp2)
	}
	if !strings.Contains(tp2.Latest, "验证通过") {
		t.Fatalf("latest should be newest section: %q", tp2.Latest)
	}
	_, md, err := s.Get("codexapp-password-fix")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	for _, want := range []string{"# codexapp(5900) 密码修复", "## ", "用户要求改密码", "验证通过"} {
		if !strings.Contains(md, want) {
			t.Fatalf("markdown missing %q:\n%s", want, md)
		}
	}
	if strings.Count(md, "## ") != 2 {
		t.Fatalf("expected 2 sections, md:\n%s", md)
	}
}

func TestAppendSanitizesFilename(t *testing.T) {
	s := NewStore(t.TempDir())
	tp, err := s.Append("../evil key/path", "", "内容")
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	if !strings.HasPrefix(tp.Path, s.Dir()) || strings.Contains(tp.Path, "..") {
		t.Fatalf("path escapes store dir: %s", tp.Path)
	}
	if filepath.Base(tp.Path) != "evil-key-path.md" {
		t.Fatalf("unexpected filename: %s", tp.Path)
	}
}

func TestListFilterSortLimit(t *testing.T) {
	s := NewStore(t.TempDir())
	if _, err := s.Append("task-a", "任务 A", "第一条结论"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append("task-b", "任务 B", "第二条结论"); err != nil {
		t.Fatal(err)
	}
	// 保证 mtime 有差异
	time.Sleep(20 * time.Millisecond)
	if _, err := s.Append("task-c", "钉钉通道修复", "第三条结论"); err != nil {
		t.Fatal(err)
	}
	all, err := s.List("", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("want 3 topics, got %d", len(all))
	}
	for i := 1; i < len(all); i++ {
		if all[i-1].UpdatedAt < all[i].UpdatedAt {
			t.Fatalf("list should be sorted by updated_at desc: %+v", all)
		}
	}
	// keyword 命中标题
	hit, err := s.List("钉钉", 0)
	if err != nil || len(hit) != 1 || hit[0].Key != "task-c" {
		t.Fatalf("keyword filter: %+v err=%v", hit, err)
	}
	// limit
	limited, err := s.List("", 2)
	if err != nil || len(limited) != 2 {
		t.Fatalf("limit: %+v err=%v", limited, err)
	}
	// 空目录
	empty := NewStore(filepath.Join(t.TempDir(), "none"))
	if lst, err := empty.List("", 0); err != nil || len(lst) != 0 {
		t.Fatalf("empty dir should return empty list: %+v err=%v", lst, err)
	}
}

func TestSetTitleGetDelete(t *testing.T) {
	s := NewStore(t.TempDir())
	if _, err := s.Append("k1", "原标题", "总结一"); err != nil {
		t.Fatal(err)
	}
	tp, err := s.SetTitle("k1", "新标题")
	if err != nil || tp.Title != "新标题" {
		t.Fatalf("set title: %+v err=%v", tp, err)
	}
	got, md, err := s.Get("k1")
	if err != nil || got.Title != "新标题" || !strings.HasPrefix(md, "# 新标题") {
		t.Fatalf("get after rename: %+v err=%v md=%q", got, err, md)
	}
	// 不存在的主题
	if _, _, err := s.Get("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get missing should ErrNotFound, got %v", err)
	}
	if _, err := s.SetTitle("nope", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("rename missing should ErrNotFound, got %v", err)
	}
	if ok, err := s.Delete("k1"); err != nil || !ok {
		t.Fatalf("delete: %v err=%v", ok, err)
	}
	if ok, err := s.Delete("k1"); err != nil || ok {
		t.Fatalf("delete twice: %v err=%v", ok, err)
	}
	if _, err := s.Append("", "", "x"); err == nil {
		t.Fatal("empty key should error")
	}
	if _, err := s.Append("k2", "", "  "); err == nil {
		t.Fatal("empty summary should error")
	}
}

func TestParseTopicTitle(t *testing.T) {
	const key = "notebook-display-optimization"
	const title = "记事本展示优化"
	const header = "---\nstatus: done\n---\n"
	for _, tc := range []struct {
		name, content, want string
	}{
		{"frontmatter", header + "#  " + title + "  \n", title},
		{"legacy", "# " + title + "\n<!-- status: done -->\n", title},
		{"repeated blocks", header + header + "# " + title + "\n" + header + "# 重复标题\n", title},
		{"no heading", header + "## 只有二级标题\n", "未命名主题"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewStore(t.TempDir())
			topic, err := store.parse(key, "", tc.content, false)
			if err != nil || topic.Title != tc.want {
				t.Fatalf("title = %q, err = %v; want %q", topic.Title, err, tc.want)
			}
		})
	}
}
