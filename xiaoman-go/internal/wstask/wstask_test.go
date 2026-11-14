// Package wstask 单元测试：任务说明文件实时读取、缺失、截断、摘要与文件名校验。
package wstask

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFileNameDefaultsAndOverride(t *testing.T) {
	for _, empty := range []string{"", "   ", "\t"} {
		if got := FileName(empty); got != DefaultFileName {
			t.Fatalf("FileName(%q) = %q, want default %q", empty, got, DefaultFileName)
		}
	}
	if got := FileName("NOTES.md"); got != "NOTES.md" {
		t.Fatalf("custom name overridden: %q", got)
	}
}

func TestValidFileName(t *testing.T) {
	for _, ok := range []string{"TASK.md", "任务说明.md", "a.b.c", " x.md "} {
		if !ValidFileName(ok) {
			t.Fatalf("ValidFileName(%q) should be true", ok)
		}
	}
	for _, bad := range []string{"", "   ", ".", "..", "a/b", "/abs.md", "a\\b", "../x", "./x"} {
		if ValidFileName(bad) {
			t.Fatalf("ValidFileName(%q) should be false", bad)
		}
	}
}

func TestPathFor(t *testing.T) {
	got := PathFor("/tmp/ws", "")
	if want := filepath.Join("/tmp/ws", "TASK.md"); got != want {
		t.Fatalf("PathFor default = %q, want %q", got, want)
	}
	if got := PathFor("/tmp/ws", "NOTES.md"); got != filepath.Join("/tmp/ws", "NOTES.md") {
		t.Fatalf("PathFor custom = %q", got)
	}
}

// 文件缺失：不是错误，exists=false（调用方据此返回「无任务说明」）。
func TestReadMissingFile(t *testing.T) {
	dir := t.TempDir()
	_, exists, err := Read(dir, "")
	if err != nil || exists {
		t.Fatalf("missing file: exists=%v err=%v", exists, err)
	}
	_, exists, truncated, err := ReadBounded(dir, "")
	if err != nil || exists || truncated {
		t.Fatalf("missing file bounded: exists=%v truncated=%v err=%v", exists, truncated, err)
	}
}

// 实时读盘：手改文件（内容+mtime 变化）后立即重读，必须拿到新内容（无缓存）。
func TestReadRealtimeAfterEdit(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, DefaultFileName)
	if err := os.WriteFile(p, []byte("# v1\n先做 A 任务"), 0o644); err != nil {
		t.Fatal(err)
	}
	c1, exists, err := Read(dir, "")
	if err != nil || !exists || !strings.Contains(c1, "A 任务") {
		t.Fatalf("first read: exists=%v err=%v content=%q", exists, err, c1)
	}
	if err := os.WriteFile(p, []byte("# v2\n改做 B 任务"), 0o644); err != nil {
		t.Fatal(err)
	}
	c2, exists2, err2 := Read(dir, "")
	if err2 != nil || !exists2 {
		t.Fatalf("second read: exists=%v err=%v", exists2, err2)
	}
	if c1 == c2 || !strings.Contains(c2, "B 任务") {
		t.Fatalf("edit should be visible immediately: before=%q after=%q", c1, c2)
	}
	// ReadBounded 同样实时
	b2, exists3, trunc, err3 := ReadBounded(dir, "")
	if err3 != nil || !exists3 || trunc || !strings.Contains(b2, "B 任务") {
		t.Fatalf("bounded second read: exists=%v trunc=%v err=%v text=%q", exists3, trunc, err3, b2)
	}
}

// 超长截断：超过 20KB 只返回前 20KB，并带截断标注；按字节截断需落在
// UTF-8 字符边界上（多字节字符尾部不完整序列被去除）。
func TestReadBoundedTruncates(t *testing.T) {
	dir := t.TempDir()
	// ASCII：正文正好 MaxReadBytes 字节
	if err := os.WriteFile(filepath.Join(dir, "BIG.md"),
		[]byte(strings.Repeat("x", MaxReadBytes+4096)), 0o644); err != nil {
		t.Fatal(err)
	}
	text, exists, truncated, err := ReadBounded(dir, "BIG.md")
	if err != nil || !exists || !truncated {
		t.Fatalf("bounded big: exists=%v truncated=%v err=%v", exists, truncated, err)
	}
	if !strings.Contains(text, "已截断") || !strings.Contains(text, "20KB") {
		t.Fatalf("truncation note missing: tail=%q", text[max(0, len(text)-80):])
	}
	note := "\n\n…（任务说明超过 20KB 上限，已截断；完整内容请直接查看文件）"
	if got := len(text) - len(note); got != MaxReadBytes {
		t.Fatalf("body bytes = %d, want %d", got, MaxReadBytes)
	}
	// 多字节字符：截断点落在字符边界（正文字节数应为 3 的倍数）
	if err := os.WriteFile(filepath.Join(dir, "CJK.md"),
		[]byte(strings.Repeat("字", MaxReadBytes+9)), 0o644); err != nil {
		t.Fatal(err)
	}
	cjk, _, truncCJK, errCJK := ReadBounded(dir, "CJK.md")
	if errCJK != nil || !truncCJK {
		t.Fatalf("bounded cjk: truncated=%v err=%v", truncCJK, errCJK)
	}
	if body := len(cjk) - len(note); body >= MaxReadBytes || body%3 != 0 {
		t.Fatalf("cjk body should be trimmed to rune boundary: %d", body)
	}
	// 小文件不截断
	if err := os.WriteFile(filepath.Join(dir, "SMALL.md"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	small, _, trunc2, err2 := ReadBounded(dir, "SMALL.md")
	if err2 != nil || trunc2 || small != "hello" {
		t.Fatalf("bounded small: text=%q trunc=%v err=%v", small, trunc2, err2)
	}
}

func TestSummary(t *testing.T) {
	if got := Summary("a\n\nb\t c", 300); got != "a b c" {
		t.Fatalf("whitespace collapse: %q", got)
	}
	long := strings.Repeat("字", 1000)
	s := Summary(long, 300)
	if !strings.HasPrefix(s, string([]rune(long)[:300])) {
		t.Fatalf("summary should keep first 300 runes")
	}
	if !strings.Contains(s, "已截断，全文 1000 字") {
		t.Fatalf("truncation marker missing: %q", s[max(0, len(s)-40):])
	}
	if got := Summary("短内容", 300); got != "短内容" {
		t.Fatalf("short content should stay intact: %q", got)
	}
}
