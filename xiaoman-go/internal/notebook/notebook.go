// Package notebook 小满记事本 v2：纯 markdown 文件存储（不再使用 SQLite 两张表）。
// 每个主题一个文件：<dir>/<safe(topic_key)>.md，结构：
//
//	# <标题>
//	## YYYY-MM-DD HH:MM
//	<结果总结正文>
//	## YYYY-MM-DD HH:MM
//	...
//
// 归档：把 md 文件移入 <dir>/archive/ 子目录即归档，移回即恢复。
// 文件内容一字不改；归档状态随文件位置持久化（重启仍有效）；
// 归档主题继续 Append 时写回 archive/ 内原文件，不会自动取消归档。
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

// tsHeaderRe 匹配记录段头：## YYYY-MM-DD HH:MM 或 ## YYYY-MM-DD。
var tsHeaderRe = regexp.MustCompile(`^##[ \t]+(\d{4}-\d{2}-\d{2}(?:[ \t]+\d{2}:\d{2})?)`)

// bareTsHeaderRe 匹配由 Append 生成的纯时间戳记录段头：## YYYY-MM-DD HH:MM。
var bareTsHeaderRe = regexp.MustCompile(`^##[ \t]+(\d{4}-\d{2}-\d{2}[ \t]+\d{2}:\d{2})[ \t]*$`)

// dateEntryHeaderRe 匹配以日期开头的条目二级标题（## YYYY-MM-DD...）。
var dateEntryHeaderRe = regexp.MustCompile(`^##[ \t]+\d{4}-\d{2}-\d{2}`)

// conclusionHeaderRe 匹配结论块二级标题（如 ## 结论、## 结论（整个事项）、## 结论：...）。
var conclusionHeaderRe = regexp.MustCompile(`^##[ \t]+结论(?:$|[ \t（(：:·—-])`)

// h2HeaderRe 匹配任意二级标题。
var h2HeaderRe = regexp.MustCompile(`^##[ \t]+`)

// fenceMarkerRe 匹配 Markdown 围栏代码块起止标记（``` 或 ~~~）。
var fenceMarkerRe = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")

// statusCommentRe 兼容旧版注释行：<!-- status: in_progress|done|error -->。
var statusCommentRe = regexp.MustCompile(`(?m)^<!--\s*status:\s*([a-zA-Z_]+)\s*-->\s*\n?`)

// yamlFrontmatterRe 匹配文件开头标准 YAML Frontmatter（--- ... ---）。
var yamlFrontmatterRe = regexp.MustCompile(`(?s)^---\n(.*?)\n---\n?`)
var yamlStatusLineRe = regexp.MustCompile(`(?m)^status:\s*([a-zA-Z_]+)\s*$`)

// NormalizeStatus 归一化主题状态值（in_progress / done / error），不识别返回空串。
func NormalizeStatus(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "in_progress", "running", "active", "doing", "进行中":
		return "in_progress"
	case "done", "completed", "finished", "已完成", "完成":
		return "done"
	case "error", "failed", "interrupted", "aborted", "错误", "失败", "中断", "异常":
		return "error"
	default:
		return ""
	}
}

// ErrNotFound 主题文件不存在。
var ErrNotFound = errors.New("notebook topic not found")

// archiveDirName 归档子目录名（相对存储根目录）。
const archiveDirName = "archive"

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

// ArchiveDir 返回归档子目录路径（<dir>/archive/）。
func (s *Store) ArchiveDir() string { return filepath.Join(s.dir, archiveDirName) }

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
	Status    string `json:"status"`   // in_progress | done | error | ""
	Archived  bool   `json:"archived"` // true = 已归档（文件在 archive/ 子目录）
}

// pathFor 主题文件路径（未归档位置）。
func (s *Store) pathFor(topicKey string) string {
	return filepath.Join(s.dir, SanitizeKey(topicKey)+".md")
}

// archivePathFor 主题归档文件路径（archive/ 子目录内同名文件）。
func (s *Store) archivePathFor(topicKey string) string {
	return filepath.Join(s.ArchiveDir(), SanitizeKey(topicKey)+".md")
}

// locate 返回主题 md 文件当前位置：先主目录（未归档），再 archive/ 子目录
// （已归档）。两处都不存在时返回未归档路径（由调用方处理 ErrNotExist）。
func (s *Store) locate(topicKey string) (path string, archived bool) {
	p := s.pathFor(topicKey)
	if _, err := os.Stat(p); err == nil {
		return p, false
	}
	ap := s.archivePathFor(topicKey)
	if _, err := os.Stat(ap); err == nil {
		return ap, true
	}
	return p, false
}

// Append 写入一条带时间戳的结果总结（写入侧倒序：新条目插到 "## 结论" 块之后、
// 第一条已有日期条目之前，使最新条目始终位于最上方）；文件不存在则先建档（首行 # 标题，
// title 缺省用 topic_key）。title 在已存在文件上会更新首行标题（提供时）。
// 已归档主题在原位（archive/ 内）写入，不移动、不取消归档。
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

	// 已归档主题也在原位（archive/ 内）写入，不移动、不取消归档
	p, archived := s.locate(key)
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
	heading := "## " + time.Now().Format(timeLayout)
	content = insertEntry(content, heading, summary)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		return nil, err
	}
	tp, err := s.parse(key, p, content, archived)
	if err != nil {
		return nil, err
	}
	return &tp, nil
}

// insertEntry 将新条目插入到 "## 结论" 块结束之后、第一条已有日期条目之前（最新条目在最上）。
// 跳过围栏代码块内部的 "## ..." 行，保持标题、frontmatter、结论块及其它内容原位不动，
// 不修改 summary 正文内容和格式。
func insertEntry(content, heading, summary string) string {
	norm := strings.ReplaceAll(strings.ReplaceAll(content, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(norm, "\n")

	firstDateIdx := -1
	conclusionIdx := -1
	conclusionEndIdx := -1
	var fenceChar byte
	fenceLen := 0

	for i, line := range lines {
		if m := fenceMarkerRe.FindStringSubmatch(line); m != nil {
			marker := m[1]
			rest := strings.TrimSpace(m[2])
			if fenceLen > 0 {
				if marker[0] == fenceChar && len(marker) >= fenceLen && rest == "" {
					fenceChar = 0
					fenceLen = 0
				}
				continue
			}
			fenceChar = marker[0]
			fenceLen = len(marker)
			continue
		}
		if fenceLen > 0 {
			continue
		}
		if firstDateIdx == -1 && dateEntryHeaderRe.MatchString(line) {
			firstDateIdx = i
			break
		}
		if conclusionIdx == -1 && conclusionHeaderRe.MatchString(line) {
			conclusionIdx = i
			continue
		}
		if conclusionIdx != -1 && conclusionEndIdx == -1 && h2HeaderRe.MatchString(line) {
			conclusionEndIdx = i
		}
	}

	insertIdx := len(lines)
	switch {
	case firstDateIdx != -1:
		insertIdx = firstDateIdx
	case conclusionIdx != -1:
		if conclusionEndIdx != -1 {
			insertIdx = conclusionEndIdx
		} else {
			insertIdx = len(lines)
		}
	}

	entry := heading + "\n" + summary
	before := strings.TrimRight(strings.Join(lines[:insertIdx], "\n"), "\n")
	after := strings.TrimLeft(strings.Join(lines[insertIdx:], "\n"), "\n")

	var out string
	switch {
	case before == "" && after == "":
		out = entry + "\n\n"
	case before == "":
		out = entry + "\n\n" + after
	case after == "":
		out = before + "\n\n" + entry + "\n\n"
	default:
		out = before + "\n\n" + entry + "\n\n" + after
	}
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out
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
	p, archived := s.locate(key)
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
	tp, err := s.parse(key, p, content, archived)
	if err != nil {
		return nil, err
	}
	return &tp, nil
}

// Get 读取主题元信息与完整 markdown 内容（归档主题同样可读，Archived=true）。
func (s *Store) Get(topicKey string) (*Topic, string, error) {
	key := strings.TrimSpace(topicKey)
	if key == "" {
		return nil, "", fmt.Errorf("topic_key 不能为空")
	}
	p, archived := s.locate(key)
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", ErrNotFound
		}
		return nil, "", err
	}
	t, err := s.parse(key, p, string(data), archived)
	if err != nil {
		return nil, "", err
	}
	return &t, string(data), nil
}

// Delete 删除主题文件（主目录与归档区都会尝试清理）。不存在返回 false。
func (s *Store) Delete(topicKey string) (bool, error) {
	key := strings.TrimSpace(topicKey)
	if key == "" {
		return false, fmt.Errorf("topic_key 不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := false
	for _, p := range []string{s.pathFor(key), s.archivePathFor(key)} {
		if err := os.Remove(p); err == nil {
			removed = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
	}
	return removed, nil
}

// Archive 归档主题：把 md 文件从 <dir>/ 移入 <dir>/archive/（移动即归档）。
// 不删除、不改写文件内容；已归档时幂等返回当前状态。主题不存在返回 ErrNotFound。
func (s *Store) Archive(topicKey string) (*Topic, error) {
	key := strings.TrimSpace(topicKey)
	if key == "" {
		return nil, fmt.Errorf("topic_key 不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.pathFor(key)
	ap := s.archivePathFor(key)
	if _, err := os.Stat(p); err == nil {
		if err := os.MkdirAll(s.ArchiveDir(), 0o755); err != nil {
			return nil, err
		}
		// 同名归档文件理论上不存在（同一主题只会有一份）；覆盖以主目录为准
		if err := os.Rename(p, ap); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	} else if _, err := os.Stat(ap); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return s.getLocked(key)
}

// Restore 恢复主题：把 md 文件从 <dir>/archive/ 移回 <dir>/。
// 未归档但存在的主题幂等返回；主题不存在返回 ErrNotFound。
func (s *Store) Restore(topicKey string) (*Topic, error) {
	key := strings.TrimSpace(topicKey)
	if key == "" {
		return nil, fmt.Errorf("topic_key 不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ap := s.archivePathFor(key)
	if _, err := os.Stat(ap); err == nil {
		if err := os.MkdirAll(s.dir, 0o755); err != nil {
			return nil, err
		}
		if err := os.Rename(ap, s.pathFor(key)); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	} else if _, err := os.Stat(s.pathFor(key)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return s.getLocked(key)
}

// getLocked 读取主题元信息（调用方需已持有 mu；Archive/Restore 内部用）。
func (s *Store) getLocked(topicKey string) (*Topic, error) {
	p, archived := s.locate(topicKey)
	data, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	t, err := s.parse(topicKey, p, string(data), archived)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// List 扫描主目录返回未归档主题列表（按更新时间倒序），keyword 对 title/key/latest
// 做不区分大小写的子串过滤，limit <=0 时默认 50。archive/ 子目录不在结果内。
func (s *Store) List(keyword string, limit int) ([]Topic, error) {
	return s.listDir(s.dir, keyword, limit, false)
}

// ListArchived 扫描 archive/ 子目录返回已归档主题列表（同样按更新时间倒序）。
func (s *Store) ListArchived(keyword string, limit int) ([]Topic, error) {
	return s.listDir(s.ArchiveDir(), keyword, limit, true)
}

// Counts 返回（未归档主题数, 已归档主题数）。
func (s *Store) Counts() (active, archived int, err error) {
	if active, err = countMDFiles(s.dir); err != nil {
		return 0, 0, err
	}
	if archived, err = countMDFiles(s.ArchiveDir()); err != nil {
		return 0, 0, err
	}
	return active, archived, nil
}

// countMDFiles 统计目录下的 .md 文件数（目录不存在按 0）。
func countMDFiles(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, err
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
			n++
		}
	}
	return n, nil
}

// listDir 扫描单个目录（主目录或 archive/）生成主题列表。
func (s *Store) listDir(dir, keyword string, limit int, archived bool) ([]Topic, error) {
	if limit <= 0 {
		limit = 50
	}
	entries, err := os.ReadDir(dir)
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
		p := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(p)
		if err != nil {
			continue // 单文件读失败不阻塞列表
		}
		t, err := s.parse(strings.TrimSuffix(e.Name(), ".md"), p, string(data), archived)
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

// parse 从文件内容解析主题元信息。updated_at 取最新一段记录时间
// （倒序写入下通常为首段，同分钟并列时优先最上方段），无记录段时间戳时回退文件 mtime；
// latest 取该段正文的首个非空行（去除 markdown 标记后截断为单行摘要）。
// archived 标记文件所在区（主目录/归档区）。
func (s *Store) parse(key, path, content string, archived bool) (Topic, error) {
	st, err := os.Stat(path)
	modTime := time.Now()
	if err == nil {
		modTime = st.ModTime()
	}
	t := Topic{Key: key, Title: readTopicTitle(content), Path: path, UpdatedAt: modTime.Format(timeLayout), Archived: archived}
	if fm := yamlFrontmatterRe.FindStringSubmatch(content); fm != nil {
		if sm := yamlStatusLineRe.FindStringSubmatch(fm[1]); sm != nil {
			t.Status = NormalizeStatus(sm[1])
		}
	} else if m := statusCommentRe.FindStringSubmatch(content); m != nil {
		t.Status = NormalizeStatus(m[1])
	}
	if sections := splitSections(content); len(sections) > 0 {
		best := sections[0]
		for _, sec := range sections[1:] {
			if sec.ts > best.ts {
				best = sec
			}
		}
		if best.ts != "" {
			t.UpdatedAt = best.ts
		}
		if best.firstLine != "" {
			t.Latest = truncateRunes(stripMarkdown(best.firstLine), 120)
		}
	}
	return t, nil
}

// readTopicTitle ignores leading metadata and returns the first nonempty H1.
func readTopicTitle(content string) string {
	content = strings.TrimPrefix(strings.ReplaceAll(content, "\r\n", "\n"), "\ufeff")
	for {
		content = strings.TrimLeft(content, " \t\n")
		header := yamlFrontmatterRe.FindStringIndex(content)
		if header == nil {
			break
		}
		content = content[header[1]:]
	}
	for _, line := range strings.Split(content, "\n") {
		if text, ok := strings.CutPrefix(line, "# "); ok {
			if title := strings.TrimSpace(text); title != "" {
				return title
			}
		}
	}
	return "未命名主题"
}

// section 单条记录段。
type section struct {
	ts        string
	firstLine string
	bare      bool
}

// splitSections 按日期二级标题（## YYYY-MM-DD HH:MM 或 ## YYYY-MM-DD）切分记录段，
// 跳过围栏代码块，取每段首个非空正文行；若纯时间戳头下紧邻或同日内嵌二级小标题，归属当前段。
func splitSections(content string) []section {
	norm := strings.ReplaceAll(strings.ReplaceAll(content, "\r\n", "\n"), "\r", "\n")
	var out []section
	var cur *section
	var fenceChar byte
	fenceLen := 0
	for _, line := range strings.Split(norm, "\n") {
		if m := fenceMarkerRe.FindStringSubmatch(line); m != nil {
			marker := m[1]
			rest := strings.TrimSpace(m[2])
			if fenceLen > 0 {
				if marker[0] == fenceChar && len(marker) >= fenceLen && rest == "" {
					fenceChar = 0
					fenceLen = 0
				}
			} else {
				fenceChar = marker[0]
				fenceLen = len(marker)
			}
			if cur != nil && cur.firstLine == "" && strings.TrimSpace(line) != "" {
				cur.firstLine = strings.TrimSpace(line)
			}
			continue
		}
		if fenceLen > 0 {
			if cur != nil && cur.firstLine == "" && strings.TrimSpace(line) != "" {
				cur.firstLine = strings.TrimSpace(line)
			}
			continue
		}
		if bm := bareTsHeaderRe.FindStringSubmatch(line); bm != nil {
			if cur != nil {
				out = append(out, *cur)
			}
			cur = &section{ts: strings.Join(strings.Fields(bm[1]), " "), bare: true}
			continue
		}
		if m := tsHeaderRe.FindStringSubmatch(line); m != nil {
			ts := strings.Join(strings.Fields(m[1]), " ")
			if cur != nil && cur.bare {
				sameDayNotNewer := len(cur.ts) >= 10 && len(ts) >= 10 && ts[:10] == cur.ts[:10] && (len(ts) == 10 || ts <= cur.ts)
				if cur.firstLine == "" || sameDayNotNewer {
					if cur.firstLine == "" {
						cur.firstLine = strings.TrimSpace(line)
					}
					continue
				}
			}
			if cur != nil {
				out = append(out, *cur)
			}
			cur = &section{ts: ts}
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

// SetStatus 更新主题的语义状态（in_progress / done / error），以标准 YAML Frontmatter 持久化在文件头。
func (s *Store) SetStatus(topicKey, rawStatus string) (*Topic, error) {
	st := NormalizeStatus(rawStatus)
	if st == "" {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, archived := s.locate(topicKey)
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	raw := strings.ReplaceAll(strings.ReplaceAll(string(b), "\r\n", "\n"), "\r", "\n")
	content := statusCommentRe.ReplaceAllString(raw, "")
	if fm := yamlFrontmatterRe.FindStringSubmatchIndex(content); fm != nil {
		block := content[fm[2]:fm[3]]
		if yamlStatusLineRe.MatchString(block) {
			block = yamlStatusLineRe.ReplaceAllString(block, "status: "+st)
		} else {
			block = strings.TrimRight(block, "\n") + "\nstatus: " + st
		}
		content = "---\n" + block + "\n---\n" + strings.TrimLeft(content[fm[1]:], "\n")
	} else {
		content = fmt.Sprintf("---\nstatus: %s\n---\n%s", st, strings.TrimLeft(content, "\n"))
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return nil, err
	}
	tp, err := s.parse(SanitizeKey(topicKey), path, content, archived)
	if err != nil {
		return nil, err
	}
	return &tp, nil
}

// SetContent 直接覆盖保存主题 Markdown 正文。若新正文未包含 YAML frontmatter，则自动保留原文件的 status frontmatter。
func (s *Store) SetContent(topicKey, newContent string) (*Topic, string, error) {
	key := strings.TrimSpace(topicKey)
	if key == "" {
		return nil, "", fmt.Errorf("topic_key 不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, archived := s.locate(key)
	oldBytes, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, "", ErrNotFound
		}
		return nil, "", err
	}
	content := strings.ReplaceAll(newContent, "\r\n", "\n")
	if yamlFrontmatterRe.FindStringSubmatchIndex(content) == nil {
		if oldTp, parseErr := s.parse(key, p, string(oldBytes), archived); parseErr == nil && oldTp.Status != "" {
			content = fmt.Sprintf("---\nstatus: %s\n---\n%s", oldTp.Status, strings.TrimLeft(content, "\n"))
		}
	}
	if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		return nil, "", err
	}
	tp, err := s.parse(key, p, content, archived)
	if err != nil {
		return nil, "", err
	}
	return &tp, content, nil
}

// replaceTitle 替换正文首行 "# 标题"（自动保留文件开头的 YAML frontmatter 与旧版 status 注释）；
// 已有 "# 标题" 时原地替换不再重复写入，无首行标题时插在 frontmatter 之后。
func replaceTitle(content, title string) string {
	return replaceTitlePreservingFrontmatter(content, title)
}

// replaceTitlePreservingFrontmatter 保留顶部 YAML frontmatter（及旧版 status 注释），
// 仅在其后正文首行原地更新 "# 标题"，防止 Append + SetStatus 重复叠写 header。
func replaceTitlePreservingFrontmatter(content, title string) string {
	norm := strings.ReplaceAll(strings.ReplaceAll(content, "\r\n", "\n"), "\r", "\n")
	bom := ""
	if strings.HasPrefix(norm, "\ufeff") {
		bom = "\ufeff"
		norm = strings.TrimPrefix(norm, "\ufeff")
	}
	prefix := ""
	body := norm
	if loc := yamlFrontmatterRe.FindStringIndex(body); loc != nil {
		prefix = body[:loc[1]]
		body = body[loc[1]:]
		if !strings.HasSuffix(prefix, "\n") {
			prefix += "\n"
		}
	}
	lines := strings.Split(body, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || statusCommentRe.MatchString(line) {
			continue
		}
		if strings.HasPrefix(line, "# ") {
			lines[i] = "# " + title
			return bom + prefix + strings.Join(lines, "\n")
		}
		return bom + prefix + "# " + title + "\n" + body
	}
	return bom + prefix + "# " + title + "\n"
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
