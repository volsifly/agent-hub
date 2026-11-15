// Package notebook 小满记事本 v2：纯 markdown 文件存储（不再使用 SQLite 两张表）。
// 每个主题一个文件：<dir>/<safe(topic_key)>.md，结构：
//
//	# <标题>
//	## YYYY-MM-DD HH:MM
//	<结果总结正文>
//	## YYYY-MM-DD HH:MM
//	...
//
// 旧 notebook_topics / notebook_entries 表仅作只读存档保留在库中，
// 本包与页面、工具均不再读写它们。
package notebook

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
)

// maxSummaryRunes 单条总结正文上限（防失控写入）。
const maxSummaryRunes = 20000

// timeLayout 记录段时间戳格式：YYYY-MM-DD HH:MM。
const timeLayout = "2006-01-02 15:04"

// tsHeaderRe 匹配记录段头：## YYYY-MM-DD HH:MM。
var tsHeaderRe = regexp.MustCompile(`^##\s+(\d{4}-\d{2}-\d{2} \d{2}:\d{2})`)

// ErrNotFound 主题文件不存在。
var ErrNotFound = errors.New("notebook topic not found")

// Store md 文件存储。并发安全（进程内互斥；单进程服务足够）。
type Store struct {
	dir string
	mu  sync.Mutex
}

// NewStore 创建指向 dir 的存储（目录懒创建，读操作容忍目录不存在）。
func NewStore(dir string) *Store {
	return &Store{dir: dir}
}

// Dir 返回存储目录。
func (s *Store) Dir() string { return s.dir }

// SanitizeKey 把 topic_key 安全化为文件名主干（不含 .md 扩展名）：
// 去掉路径分隔符与非法/控制字符（替换为 -），空白折叠为 -，
// 去掉首尾的 - 和 .（防 ../ 与隐藏文件），限长 80 rune；空结果兜底 topic。
func SanitizeKey(key string) string {
	key = strings.TrimSpace(key)
	var b strings.Builder
	for _, r := range key {
		switch {
		case r == '/' || r == '\\' || r == 0 || r == ':' || r == '*' || r == '?' ||
			r == '"' || r == '<' || r == '>' || r == '|' || unicode.IsControl(r):
			b.WriteRune('-')
		case unicode.IsSpace(r):
			b.WriteRune('-')
		default:
			b.WriteRune(r)
		}
	}
	out := b.String()
	out = trimEdgeRunes(out)
	if len([]rune(out)) > 80 {
		out = string([]rune(out)[:80])
	}
	out = trimEdgeRunes(out)
	if out == "" {
		return "topic"
	}
	return out
}

// trimEdgeRunes 去掉首尾的连字符、半角/全角句点（防 ../、隐藏文件与纯标点 key）。
func trimEdgeRunes(s string) string {
	return strings.Trim(s, "-.。")
}

// Topic 主题元信息（列表与详情共用）。
type Topic struct {
	Key       string `json:"topic_key"`
	Title     string `json:"title"`
	Path      string `json:"path"`
	UpdatedAt string `json:"updated_at"`
	Latest    string `json:"latest"`
}

// pathFor 主题文件路径。
func (s *Store) pathFor(topicKey string) string {
	return filepath.Join(s.dir, SanitizeKey(topicKey)+".md")
}

// Append 追加一条带时间戳的结果总结；文件不存在则先建档（首行 # 标题，
// title 缺省用 topic_key）。title 在已存在文件上会更新首行标题（提供时）。
func (s *Store) Append(topicKey, title, summary string) (*Topic, error) {
	key := strings.TrimSpace(topicKey)
	if key == "" {
		return nil, fmt.Errorf("topic_key 不能为空")
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		return nil, fmt.Errorf("summary 不能为空")
	}
	if r := []rune(summary); len(r) > maxSummaryRunes {
		summary = string(r[:maxSummaryRunes])
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	p := s.pathFor(key)
	var content string
	if data, err := os.ReadFile(p); err == nil {
		content = string(data)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if content == "" {
		t := strings.TrimSpace(title)
		if t == "" {
			t = key
		}
		content = "# " + t + "\n"
	} else if t := strings.TrimSpace(title); t != "" {
		content = replaceTitle(content, t)
	}
	// 保证段与段之间恰好一个空行
	if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	if !strings.HasSuffix(content, "\n\n") {
		content += "\n"
	}
	content += "## " + time.Now().Format(timeLayout) + "\n" + summary + "\n\n"
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		return nil, err
	}
	tp, err := s.parse(key, p, content)
	if err != nil {
		return nil, err
	}
	return &tp, nil
}

// SetTitle 更新主题标题（首行 # 行）。主题不存在返回 ErrNotFound。
func (s *Store) SetTitle(topicKey, title string) (*Topic, error) {
	key := strings.TrimSpace(topicKey)
	title = strings.TrimSpace(title)
	if key == "" {
		return nil, fmt.Errorf("topic_key 不能为空")
	}
	if title == "" {
		return nil, fmt.Errorf("title 不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pathFor(key)
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	content := replaceTitle(string(data), title)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		return nil, err
	}
	tp, err := s.parse(key, p, content)
	if err != nil {
		return nil, err
	}
	return &tp, nil
}

// Get 读取主题元信息与完整 markdown 内容。
func (s *Store) Get(topicKey string) (*Topic, string, error) {
	key := strings.TrimSpace(topicKey)
	if key == "" {
		return nil, "", fmt.Errorf("topic_key 不能为空")
	}
	p := s.pathFor(key)
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", ErrNotFound
		}
		return nil, "", err
	}
	t, err := s.parse(key, p, string(data))
	if err != nil {
		return nil, "", err
	}
	return &t, string(data), nil
}

// Delete 删除主题文件。不存在返回 false。
func (s *Store) Delete(topicKey string) (bool, error) {
	key := strings.TrimSpace(topicKey)
	if key == "" {
		return false, fmt.Errorf("topic_key 不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(s.pathFor(key)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// List 扫描目录返回主题列表（按更新时间倒序），keyword 对 title/key/latest
// 做不区分大小写的子串过滤，limit <=0 时默认 50。
func (s *Store) List(keyword string, limit int) ([]Topic, error) {
	if limit <= 0 {
		limit = 50
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []Topic{}, nil
		}
		return nil, err
	}
	kw := strings.ToLower(strings.TrimSpace(keyword))
	var out []Topic
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		p := filepath.Join(s.dir, e.Name())
		data, err := os.ReadFile(p)
		if err != nil {
			continue // 单文件读失败不阻塞列表
		}
		t, err := s.parse(strings.TrimSuffix(e.Name(), ".md"), p, string(data))
		if err != nil {
			continue
		}
		if kw != "" {
			hay := strings.ToLower(t.Title + "\n" + t.Key + "\n" + t.Latest)
			if !strings.Contains(hay, kw) {
				continue
			}
		}
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UpdatedAt > out[j].UpdatedAt })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// parse 从文件内容解析主题元信息。updated_at 取最后一段记录时间，
// 无记录段时间戳时回退文件 mtime；latest 取最后一段正文的首个非空行
//（去除 markdown 标记后截断为单行摘要）。
func (s *Store) parse(key, path, content string) (Topic, error) {
	st, err := os.Stat(path)
	modTime := time.Now()
	if err == nil {
		modTime = st.ModTime()
	}
	t := Topic{Key: key, Title: key, Path: path, UpdatedAt: modTime.Format(timeLayout)}
	for _, line := range strings.Split(content, "\n") {
		if strings.HasPrefix(line, "# ") {
			if title := strings.TrimSpace(strings.TrimPrefix(line, "#")); title != "" {
				t.Title = title
			}
			break
		}
		if strings.TrimSpace(line) != "" {
			break // 首个非空行不是标题行则保持缺省
		}
	}
	if sections := splitSections(content); len(sections) > 0 {
		last := sections[len(sections)-1]
		if last.ts != "" {
			t.UpdatedAt = last.ts
		}
		if last.firstLine != "" {
			t.Latest = truncateRunes(stripMarkdown(last.firstLine), 120)
		}
	}
	return t, nil
}

// section 单条记录段。
type section struct {
	ts        string
	firstLine string
}

// splitSections 按 "## YYYY-MM-DD HH:MM" 头切分记录段，取每段首个非空正文行。
func splitSections(content string) []section {
	var out []section
	var cur *section
	for _, line := range strings.Split(content, "\n") {
		if m := tsHeaderRe.FindStringSubmatch(line); m != nil {
			if cur != nil {
				out = append(out, *cur)
			}
			cur = &section{ts: m[1]}
			continue
		}
		if cur != nil && cur.firstLine == "" && strings.TrimSpace(line) != "" {
			cur.firstLine = strings.TrimSpace(line)
		}
	}
	if cur != nil {
		out = append(out, *cur)
	}
	return out
}

// replaceTitle 替换首行 "# 标题"；无首行标题时插到最前。
func replaceTitle(content, title string) string {
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		if strings.HasPrefix(line, "# ") {
			lines[i] = "# " + title
			return strings.Join(lines, "\n")
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		break // 首个非空行不是标题行则不改（不破坏结构）
	}
	return "# " + title + "\n" + content
}

// stripMarkdown 去掉行内 markdown 标记，用于生成纯文本摘要。
func stripMarkdown(s string) string {
	s = strings.ReplaceAll(s, "**", "")
	s = strings.ReplaceAll(s, "`", "")
	s = strings.TrimLeft(s, "-*#> ")
	return strings.TrimSpace(s)
}

// truncateRunes 按 rune 截断并加省略号。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
