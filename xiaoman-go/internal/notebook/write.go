package notebook

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const indexName = ".task-index.json"

// Write 默认重写，旧 HTTP 入口通过 Append 显式沿用日期骨架。
func (s *Store) Write(key, title, summary, status, mode, ref string) (*Topic, error) {
	if strings.TrimSpace(key) == "" {
		return nil, errors.New("topic_key 不能为空")
	}
	key = SanitizeKey(key)
	summary = strings.TrimSpace(summary)
	title = strings.TrimSpace(title)
	ref = strings.TrimSpace(ref)
	status = NormalizeStatus(status)
	switch mode {
	case "", "rewrite":
		if status == "" {
			return nil, errors.New("rewrite 需提供有效 status")
		}
		summary = strings.ReplaceAll(summary, "\r\n", "\n")
		summary = strings.TrimSpace(yamlFrontmatterRe.ReplaceAllString(summary, ""))
		for strings.HasPrefix(summary, "# ") {
			_, rest, _ := strings.Cut(summary, "\n")
			summary = strings.TrimSpace(rest)
		}
	case "append":
	default:
		return nil, errors.New("mode 仅支持 rewrite 或 append")
	}
	if summary == "" || strings.ContainsAny(title, "\r\n") {
		return nil, errors.New("正文不能为空，标题须为单行")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	path, archived := s.locate(key)
	old, err := os.ReadFile(path)
	exists := err == nil
	if !exists && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var indexData []byte
	if ref != "" {
		index, err := s.readIndex()
		if err != nil {
			return nil, err
		}
		if !slices.Contains(index[key], ref) {
			index[key] = append(index[key], ref)
			indexData, err = json.MarshalIndent(index, "", "  ")
			if err != nil {
				return nil, err
			}
		}
	}
	content := string(old)
	if mode == "append" {
		content = appendEntry(content, key, title, summary)
		if status != "" {
			content = withStatus(content, status)
		}
	} else {
		if title == "" && exists {
			title = readTopicTitle(content)
		}
		if title == "" {
			title = key
		}
		if exists {
			if err := s.backup(key, old); err != nil {
				return nil, fmt.Errorf("备份失败，未覆写：%w", err)
			}
		}
		content = fmt.Sprintf("---\nstatus: %s\n---\n# %s\n\n%s\n", status, title, summary)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return nil, err
	}
	if err := replaceFile(path, []byte(content), 0644); err != nil {
		return nil, err
	}
	if mode != "append" {
		got, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("正文读回失败：%w", err)
		}
		if string(got) != content {
			return nil, errors.New("正文读回与写入不一致，请检查备份")
		}
	}
	if indexData != nil {
		if err := replaceFile(filepath.Join(s.dir, indexName), indexData, 0600); err != nil {
			return nil, fmt.Errorf("正文已写入，任务索引更新失败：%w", err)
		}
	}
	tp, err := s.parse(key, path, content, archived)
	return &tp, err
}

func (s *Store) readIndex() (map[string][]string, error) {
	index := map[string][]string{}
	data, err := os.ReadFile(filepath.Join(s.dir, indexName))
	if errors.Is(err, os.ErrNotExist) {
		return index, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(data, &index); err != nil || index == nil {
		return nil, errors.New("任务索引格式错误")
	}
	return index, nil
}

func (s *Store) TaskRefs(key string) ([]string, error) {
	if strings.TrimSpace(key) == "" {
		return nil, errors.New("topic_key 不能为空")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	index, err := s.readIndex()
	if err != nil {
		return nil, err
	}
	return append([]string{}, index[SanitizeKey(key)]...), nil
}

func replaceFile(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".notebook-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Chmod(perm)
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

func (s *Store) backup(key string, data []byte) error {
	const layout = "20060102-150405"
	dir := filepath.Join(s.dir, ".backup")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	stamp := time.Now().Truncate(time.Second)
	var names []string
	// ReadDir 已按文件名排序。严格匹配时间戳，避免误删同前缀主题。
	for _, entry := range entries {
		name := entry.Name()
		suffix, ok := strings.CutPrefix(name, key+"-")
		if !ok || !entry.Type().IsRegular() || !strings.HasSuffix(suffix, ".md") {
			continue
		}
		ts, err := time.ParseInLocation(layout, strings.TrimSuffix(suffix, ".md"), time.Local)
		if err != nil {
			continue
		}
		names = append(names, name)
		// 同秒连续写入时顺延一秒，保留每个版本。
		if !ts.Before(stamp) {
			stamp = ts.Add(time.Second)
		}
	}
	path := filepath.Join(dir, key+"-"+stamp.Format(layout)+".md")
	if err := replaceFile(path, data, 0600); err != nil {
		return err
	}
	for len(names) >= 20 {
		if err := os.Remove(filepath.Join(dir, names[0])); err != nil {
			return err
		}
		names = names[1:]
	}
	return nil
}
