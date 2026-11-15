// notebook.go 小满记事本：notebook_topics / notebook_entries 表读写。
// 以「主题（topic）」为单位聚合一个事项的全部过程：用户交代（request）、
// 决定（decision）、派发（dispatch）、进展（progress）、结果（result）、
// 中断（interrupt）、备注（note），形成可回溯的时间线。
package db

import (
	"database/sql"
	"fmt"
	"strings"
)

// NotebookStatuses 合法主题状态。
var NotebookStatuses = map[string]bool{
	"active": true, "done": true, "paused": true, "dropped": true,
}

// NotebookEntryTypes 合法条目类型。
var NotebookEntryTypes = map[string]bool{
	"request": true, "decision": true, "dispatch": true, "progress": true,
	"result": true, "interrupt": true, "note": true,
}

// notebookContentMaxRunes 单条条目内容上限（与事件 content 同量级，防失控写入）。
const notebookContentMaxRunes = 20000

// NotebookTopic notebook_topics 表行；列表/详情均附条目数与最新条目摘要
//（聚合列，单主题无条目时为空串/0）。
type NotebookTopic struct {
	ID               int64  `json:"id"`
	Key              string `json:"key"`
	Title            string `json:"title"`
	Status           string `json:"status"`
	Tags             string `json:"tags"`
	Summary          string `json:"summary"`
	CreatedAt        string `json:"created_at"`
	UpdatedAt        string `json:"updated_at"`
	EntryCount       int64  `json:"entry_count"`
	LastEntryAt      string `json:"last_entry_at"`
	LastEntryType    string `json:"last_entry_type"`
	LastEntryContent string `json:"last_entry_content"`
}

// NotebookEntry notebook_entries 表行（时间线节点）。
type NotebookEntry struct {
	ID        int64  `json:"id"`
	TopicID   int64  `json:"topic_id"`
	CreatedAt string `json:"created_at"`
	Channel   string `json:"channel"`
	EntryType string `json:"entry_type"`
	Content   string `json:"content"`
	Refs      string `json:"refs"`
}

// NotebookTopicUpdate 主题写入参数：指针为 nil 表示「未提供/保留原值」，
// 非 nil（含空串）表示覆盖。与 workspaces.WorkspaceWrite 同一风格。
type NotebookTopicUpdate struct {
	Title   *string
	Status  *string
	Tags    *string
	Summary *string
}

// notebookTopicCols 主题列 + 聚合列（条目数、最新条目时间/类型/内容）。
// 聚合用相关子查询：条目量级小（单主题几十条），无需 GROUP BY 拼接。
const notebookTopicCols = `id, key, title, status, tags, summary, created_at, updated_at,
	(SELECT COUNT(*) FROM notebook_entries e WHERE e.topic_id = notebook_topics.id),
	COALESCE((SELECT e.created_at FROM notebook_entries e WHERE e.topic_id = notebook_topics.id ORDER BY e.id DESC LIMIT 1), ''),
	COALESCE((SELECT e.entry_type FROM notebook_entries e WHERE e.topic_id = notebook_topics.id ORDER BY e.id DESC LIMIT 1), ''),
	COALESCE((SELECT e.content FROM notebook_entries e WHERE e.topic_id = notebook_topics.id ORDER BY e.id DESC LIMIT 1), '')`

func scanNotebookTopic(scan func(dest ...any) error) (NotebookTopic, error) {
	var t NotebookTopic
	err := scan(&t.ID, &t.Key, &t.Title, &t.Status, &t.Tags, &t.Summary,
		&t.CreatedAt, &t.UpdatedAt, &t.EntryCount, &t.LastEntryAt,
		&t.LastEntryType, &t.LastEntryContent)
	return t, err
}

// validateNotebookTopicUpdate 校验状态合法性（nil/空串 = 不改，放行）。
func validateNotebookTopicUpdate(in NotebookTopicUpdate) error {
	if in.Status != nil {
		st := strings.TrimSpace(*in.Status)
		if st != "" && !NotebookStatuses[st] {
			return fmt.Errorf("主题状态不合法：%s（可选 active/done/paused/dropped）", st)
		}
	}
	return nil
}

// UpsertNotebookTopicByKey 按 key upsert 主题：同 key 不重复建档（自动归档
// 依赖此语义）。新建时 title 缺省取 key；已存在时仅覆盖提供且非空的字段。
func (d *DB) UpsertNotebookTopicByKey(key string, in NotebookTopicUpdate) (*NotebookTopic, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, fmt.Errorf("主题 key 不能为空")
	}
	if err := validateNotebookTopicUpdate(in); err != nil {
		return nil, err
	}
	existing, err := d.GetNotebookTopicByKey(key)
	if err != nil {
		return nil, err
	}
	now := Now()
	if existing == nil {
		title := ""
		if in.Title != nil {
			title = strings.TrimSpace(*in.Title)
		}
		if title == "" {
			title = key
		}
		status := "active"
		if in.Status != nil && strings.TrimSpace(*in.Status) != "" {
			status = strings.TrimSpace(*in.Status)
		}
		tags, summary := "", ""
		if in.Tags != nil {
			tags = strings.TrimSpace(*in.Tags)
		}
		if in.Summary != nil {
			summary = strings.TrimSpace(*in.Summary)
		}
		if _, err := d.conn.Exec(
			`INSERT INTO notebook_topics(key,title,status,tags,summary,created_at,updated_at)
			 VALUES(?,?,?,?,?,?,?)`,
			key, title, status, tags, summary, now, now); err != nil {
			return nil, err
		}
	} else {
		if _, err := d.conn.Exec(`UPDATE notebook_topics SET
				title = COALESCE(?, title),
				status = COALESCE(?, status),
				tags = COALESCE(?, tags),
				summary = COALESCE(?, summary),
				updated_at = ?
			WHERE key = ?`,
			nullStr(in.Title), nullStr(in.Status), nullStr(in.Tags),
			nullStr(in.Summary), now, key); err != nil {
			return nil, err
		}
	}
	return d.GetNotebookTopicByKey(key)
}

// UpdateNotebookTopicByID 按 id 更新主题（PATCH 语义：nil 保留原值）。
// 目标不存在返回 (nil, nil)。
func (d *DB) UpdateNotebookTopicByID(id int64, in NotebookTopicUpdate) (*NotebookTopic, error) {
	if id <= 0 {
		return nil, fmt.Errorf("主题 id 不合法")
	}
	if err := validateNotebookTopicUpdate(in); err != nil {
		return nil, err
	}
	res, err := d.conn.Exec(`UPDATE notebook_topics SET
			title = COALESCE(?, title),
			status = COALESCE(?, status),
			tags = COALESCE(?, tags),
			summary = COALESCE(?, summary),
			updated_at = ?
		WHERE id = ?`,
		nullStr(in.Title), nullStr(in.Status), nullStr(in.Tags),
		nullStr(in.Summary), Now(), id)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, nil
	}
	return d.GetNotebookTopicByID(id)
}

// ListNotebookTopics 主题列表（updated_at 倒序），附条目数与最新条目摘要。
// status / keyword 可选过滤（keyword 模糊匹配 title/key/summary/tags）。
func (d *DB) ListNotebookTopics(status, keyword string, limit int) ([]NotebookTopic, error) {
	if limit <= 0 {
		limit = 50
	}
	status = strings.TrimSpace(status)
	keyword = strings.TrimSpace(keyword)
	if status != "" && !NotebookStatuses[status] {
		return nil, fmt.Errorf("主题状态不合法：%s（可选 active/done/paused/dropped）", status)
	}
	var args []any
	query := `SELECT ` + notebookTopicCols + ` FROM notebook_topics WHERE 1=1`
	if status != "" {
		query += ` AND status = ?`
		args = append(args, status)
	}
	if keyword != "" {
		pattern := "%" + escapeLike(keyword) + "%"
		query += ` AND (title LIKE ? ESCAPE '\' OR key LIKE ? ESCAPE '\'
			OR summary LIKE ? ESCAPE '\' OR tags LIKE ? ESCAPE '\')`
		args = append(args, pattern, pattern, pattern, pattern)
	}
	query += ` ORDER BY updated_at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := d.conn.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NotebookTopic
	for rows.Next() {
		t, err := scanNotebookTopic(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// GetNotebookTopicByKey 按稳定标识取主题（不存在返回 nil, nil）。
func (d *DB) GetNotebookTopicByKey(key string) (*NotebookTopic, error) {
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, nil
	}
	row := d.conn.QueryRow(`SELECT `+notebookTopicCols+` FROM notebook_topics WHERE key = ?`, key)
	t, err := scanNotebookTopic(row.Scan)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &t, nil
}

// GetNotebookTopicByID 按 id 取主题（不存在返回 nil, nil）。
func (d *DB) GetNotebookTopicByID(id int64) (*NotebookTopic, error) {
	if id <= 0 {
		return nil, nil
	}
	row := d.conn.QueryRow(`SELECT `+notebookTopicCols+` FROM notebook_topics WHERE id = ?`, id)
	t, err := scanNotebookTopic(row.Scan)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &t, nil
}

// InsertNotebookEntry 追加条目并推进主题 updated_at（列表按更新时间倒序，
// 追加即置顶）。content 超长截断；entry_type/channel 缺省兜底。
func (d *DB) InsertNotebookEntry(topicID int64, channel, entryType, content, refs string) (*NotebookEntry, error) {
	if topicID <= 0 {
		return nil, fmt.Errorf("主题 id 不合法")
	}
	channel = strings.TrimSpace(channel)
	if channel == "" {
		channel = "web"
	}
	entryType = strings.TrimSpace(entryType)
	if entryType == "" {
		entryType = "note"
	}
	if !NotebookEntryTypes[entryType] {
		return nil, fmt.Errorf("条目类型不合法：%s（可选 request/decision/dispatch/progress/result/interrupt/note）", entryType)
	}
	content = strings.TrimSpace(content)
	if content == "" {
		return nil, fmt.Errorf("条目内容不能为空")
	}
	if r := []rune(content); len(r) > notebookContentMaxRunes {
		content = string(r[:notebookContentMaxRunes])
	}
	refs = strings.TrimSpace(refs)
	now := Now()
	res, err := d.conn.Exec(
		`INSERT INTO notebook_entries(topic_id,created_at,channel,entry_type,content,refs)
		 VALUES(?,?,?,?,?,?)`,
		topicID, now, channel, entryType, content, refs)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	if _, err := d.conn.Exec(
		`UPDATE notebook_topics SET updated_at = ? WHERE id = ?`, now, topicID); err != nil {
		return nil, err
	}
	return &NotebookEntry{
		ID: id, TopicID: topicID, CreatedAt: now, Channel: channel,
		EntryType: entryType, Content: content, Refs: refs,
	}, nil
}

// ListNotebookEntries 单主题完整时间线（旧→新，读起来是事项的自然顺序）。
func (d *DB) ListNotebookEntries(topicID int64, limit int) ([]NotebookEntry, error) {
	if topicID <= 0 {
		return nil, fmt.Errorf("主题 id 不合法")
	}
	if limit <= 0 {
		limit = 1000
	}
	rows, err := d.conn.Query(
		`SELECT id, topic_id, created_at, channel, entry_type, content, refs
		 FROM notebook_entries WHERE topic_id = ? ORDER BY id ASC LIMIT ?`,
		topicID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NotebookEntry
	for rows.Next() {
		var e NotebookEntry
		if err := rows.Scan(&e.ID, &e.TopicID, &e.CreatedAt, &e.Channel,
			&e.EntryType, &e.Content, &e.Refs); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
