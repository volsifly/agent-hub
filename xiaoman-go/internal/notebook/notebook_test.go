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
	// 写入侧倒序：新条目必须在旧条目之前
	if strings.Index(md, "验证通过") > strings.Index(md, "用户要求改密码") {
		t.Fatalf("newest entry should appear before older entry:\n%s", md)
	}
}

func TestAppendPrependAfterConclusionAndBeforeFirstDate(t *testing.T) {
	s := NewStore(t.TempDir())
	seed := strings.Join([]string{
		"---",
		"status: in_progress",
		"---",
		"# 记事本写入侧倒序测试",
		"",
		"## 结论（整个事项）",
		"这是顶部结论块，顺序不能变。",
		"```markdown",
		"## 2026-01-01 00:00",
		"代码块里的假日期标题，不得误判为条目边界。",
		"```",
		"",
		"## 用户交代",
		"- 保留该段位置不变",
		"",
		"## 2026-12-16 14:50 首次记录",
		"旧条目正文第一行。",
		"",
		"## 2026-12-15 10:00 更早记录",
		"更早条目正文。",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(s.Dir(), "prepend-test.md"), []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	summary := "- 第一行保留原格式\n- 第二行 `code` 与 **粗体**"
	tp, err := s.Append("prepend-test", "", summary)
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	if !strings.Contains(tp.Latest, "第一行保留原格式") {
		t.Fatalf("latest should reflect newest prepended entry, got %q", tp.Latest)
	}
	_, md, err := s.Get("prepend-test")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	idxConclusion := strings.Index(md, "## 结论（整个事项）")
	idxFence := strings.Index(md, "代码块里的假日期标题")
	idxUser := strings.Index(md, "## 用户交代")
	idxNew := strings.Index(md, summary)
	idxOld1 := strings.Index(md, "## 2026-12-16 14:50 首次记录")
	idxOld2 := strings.Index(md, "## 2026-12-15 10:00 更早记录")
	if !(idxConclusion >= 0 && idxConclusion < idxFence && idxFence < idxUser && idxUser < idxNew && idxNew < idxOld1 && idxOld1 < idxOld2) {
		t.Fatalf("unexpected ordering (conc=%d fence=%d user=%d new=%d old1=%d old2=%d):\n%s",
			idxConclusion, idxFence, idxUser, idxNew, idxOld1, idxOld2, md)
	}
}

func TestAppendAfterConclusionWithoutExistingDateEntry(t *testing.T) {
	s := NewStore(t.TempDir())
	seed := "# 无日期条目的主题\n\n## 结论\n当前核心结论。\n\n## 备注\n一些备注。\n"
	if err := os.WriteFile(filepath.Join(s.Dir(), "no-date.md"), []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append("no-date", "", "首条带日期总结"); err != nil {
		t.Fatalf("append: %v", err)
	}
	_, md, err := s.Get("no-date")
	if err != nil {
		t.Fatal(err)
	}
	idxConc := strings.Index(md, "当前核心结论。")
	idxNew := strings.Index(md, "首条带日期总结")
	idxNote := strings.Index(md, "## 备注")
	if !(idxConc >= 0 && idxConc < idxNew && idxNew < idxNote) {
		t.Fatalf("new entry should be placed right after conclusion block and before other trailing sections:\n%s", md)
	}
}

func TestAppendArchivedPrependOrder(t *testing.T) {
	s := NewStore(t.TempDir())
	if _, err := s.Append("arch-order", "归档倒序", "最早一条"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Archive("arch-order"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append("arch-order", "", "归档后新增最新一条"); err != nil {
		t.Fatal(err)
	}
	tp, md, err := s.Get("arch-order")
	if err != nil {
		t.Fatal(err)
	}
	if !tp.Archived {
		t.Fatalf("topic should stay archived: %+v", tp)
	}
	if strings.Index(md, "归档后新增最新一条") > strings.Index(md, "最早一条") {
		t.Fatalf("archived topic should also prepend newest entry:\n%s", md)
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

func TestAppendWithTitlePreservesFrontmatterAndOrder(t *testing.T) {
	s := NewStore(t.TempDir())
	if _, err := s.Append("fm-order", "原标题", "第一条记录"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetStatus("fm-order", "in_progress"); err != nil {
		t.Fatal(err)
	}
	// 带标题再次写入并更新状态：不得叠加重复 frontmatter 或重复一级标题，且新条目位于旧条目之前
	if _, err := s.Append("fm-order", "更新后的标题", "第二条最新记录"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetStatus("fm-order", "done"); err != nil {
		t.Fatal(err)
	}
	tp, md, err := s.Get("fm-order")
	if err != nil {
		t.Fatal(err)
	}
	if tp.Title != "更新后的标题" || tp.Status != "done" {
		t.Fatalf("unexpected topic meta: %+v", tp)
	}
	if strings.Count(md, "status:") != 1 {
		t.Fatalf("frontmatter should not be duplicated:\n%s", md)
	}
	if strings.Count(md, "\n# ") != 1 {
		t.Fatalf("h1 title should not be duplicated:\n%s", md)
	}
	if strings.Index(md, "第二条最新记录") > strings.Index(md, "第一条记录") {
		t.Fatalf("newest entry should appear before older entry:\n%s", md)
	}
}

func TestSetContentKeepsUserOrderVerbatim(t *testing.T) {
	s := NewStore(t.TempDir())
	if _, err := s.Append("manual-edit", "手工编辑", "初始条目"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetStatus("manual-edit", "in_progress"); err != nil {
		t.Fatal(err)
	}
	custom := "# 手工编辑\n\n## 2026-12-01 08:00\n用户故意放前面的旧条\n\n## 2026-12-17 09:00\n用户故意放后面的新条\n"
	tp, saved, err := s.SetContent("manual-edit", custom)
	if err != nil {
		t.Fatal(err)
	}
	if tp.Status != "in_progress" {
		t.Fatalf("status should be preserved, got %q", tp.Status)
	}
	if strings.Index(saved, "用户故意放前面的旧条") > strings.Index(saved, "用户故意放后面的新条") {
		t.Fatalf("SetContent must not reorder user content:\n%s", saved)
	}
}

func TestReplaceTitleHandlesLegacyStatusCommentAndCRLF(t *testing.T) {
	s := NewStore(t.TempDir())
	seed := "---\r\nstatus: in_progress\r\n---\r\n<!-- status: in_progress -->\r\n# 旧标题\r\n\r\n## 结论（整个事项）\r\n总览结论\r\n\r\n## 2026-12-16 09:00\r\n旧条\r\n"
	if err := os.WriteFile(filepath.Join(s.Dir(), "crlf-legacy.md"), []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append("crlf-legacy", "新标题", "新条一"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetStatus("crlf-legacy", "in_progress"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append("crlf-legacy", "新标题", "新条二"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetStatus("crlf-legacy", "done"); err != nil {
		t.Fatal(err)
	}
	_, md, err := s.Get("crlf-legacy")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(md, "status:") != 1 {
		t.Fatalf("expected single status frontmatter, got:\n%s", md)
	}
	if strings.Count(md, "# 新标题") != 1 || strings.Contains(md, "# 旧标题") {
		t.Fatalf("expected single updated h1 title, got:\n%s", md)
	}
	idxConc := strings.Index(md, "## 结论（整个事项）")
	idxNew2 := strings.Index(md, "新条二")
	idxNew1 := strings.Index(md, "新条一")
	idxOld := strings.Index(md, "旧条")
	if !(idxConc >= 0 && idxConc < idxNew2 && idxNew2 < idxNew1 && idxNew1 < idxOld) {
		t.Fatalf("expected conclusion -> 新条二 -> 新条一 -> 旧条, got:\n%s", md)
	}
}
