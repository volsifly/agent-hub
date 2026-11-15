// notebook.go 小满记事本：notebook_topics / notebook_entries 表读写。
// 以「主题（topic）」为单位聚合一个事项的全部过程：用户交代（需求）、
// 派发、进展、结果、中断、恢复、备注，形成可回溯的时间线。
// 状态与条目类型使用中文规范值（与页面徽章一致），API/工具层接受英文别名
// 并在此统一归一，避免调用方中英混杂导致过滤失效。
package db

import (
	"database/sql"
	"fmt"
	"strings"
)

// 主题状态规范值（notebook_topics.status）。
const (
	NotebookStatusActive      = "进行中"
	NotebookStatusDone        = "已完成"
	NotebookStatusInterrupted = "已中断"
	NotebookStatusPaused      = "已搁置"
)

// 条目类型规范值（notebook_entries.kind）。
const (
	NotebookKindRequest   = "需求"
	NotebookKindDispatch  = "派发"
	NotebookKindProgress  = "进展"
	NotebookKindResult    = "结果"
	NotebookKindInterrupt = "中断"
	NotebookKindResume    = "恢复"
	NotebookKindNote      = "备注"
)

// NotebookStatuses 合法主题状态集合（规范值）。
var NotebookStatuses = map[string]bool{
	NotebookStatusActive: true, NotebookStatusDone: true,
	NotebookStatusInterrupted: true, NotebookStatusPaused: true,
}

// NotebookKinds 合法条目类型集合（规范值）。
var NotebookKinds = map[string]bool{
	NotebookKindRequest: true, NotebookKindDispatch: true, NotebookKindProgress: true,
	NotebookKindResult: true, NotebookKindInterrupt: true, NotebookKindResume: true,
	NotebookKindNote: true,
}

// notebookStatusAliases 英文/别名 → 规范状态（LLM 与外部调用可能输出英文）。
var notebookStatusAliases = map[string]string{
	"active": NotebookStatusActive, "in_progress": NotebookStatusActive,
	"inprogress": NotebookStatusActive, "ongoing": NotebookStatusActive,
	"doing": NotebookStatusActive, "open": NotebookStatusActive,
	"done": NotebookStatusDone, "completed": NotebookStatusDone,
	"finished": NotebookStatusDone, "complete": NotebookStatusDone,
	"interrupted": NotebookStatusInterrupted, "interrupt": NotebookStatusInterrupted,
	"aborted": NotebookStatusInterrupted, "stopped": NotebookStatusInterrupted,
	"paused": NotebookStatusPaused, "dropped": NotebookStatusPaused,
	"hold": NotebookStatusPaused, "shelved": NotebookStatusPaused,
	"postponed": NotebookStatusPaused, "backlog": NotebookStatusPaused,
	// 中文别名（错别字/近义）兜底
	"暂停": NotebookStatusPaused, "放弃": NotebookStatusPaused, "搁置": NotebookStatusPaused,
	"完成": NotebookStatusDone, "进行": NotebookStatusActive, "中断": NotebookStatusInterrupted,
}

// notebookKindAliases 英文/别名 → 规范条目类型。
var notebookKindAliases = map[string]string{
	"request": NotebookKindRequest, "requirement": NotebookKindRequest,
	"req": NotebookKindRequest, "demand": NotebookKindRequest,
	"dispatch": NotebookKindDispatch, "assign": NotebookKindDispatch,
	"assigned": NotebookKindDispatch, "task": NotebookKindDispatch,
	"progress": NotebookKindProgress, "update": NotebookKindProgress,
	"result": NotebookKindResult, "outcome": NotebookKindResult,
	"done_note": NotebookKindResult,
	"interrupt": NotebookKindInterrupt, "interrupted": NotebookKindInterrupt,
	"resume": NotebookKindResume, "resumed": NotebookKindResume,
	"note": NotebookKindNote, "comment": NotebookKindNote, "remark": NotebookKindNote,
	// 中文近义兜底
	"要求": NotebookKindRequest, "交代": NotebookKindRequest,
	"派单": NotebookKindDispatch, "进展汇报": NotebookKindProgress,
	"完成": NotebookKindResult, "恢复": NotebookKindResume, "备注": NotebookKindNote,
}

// NormalizeNotebookStatus 状态归一：规范值原样通过，英文/别名映射为规范值。
// 返回 (规范值, 是否合法)。
func NormalizeNotebookStatus(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	if NotebookStatuses[s] {
		return s, true
	}
	if mapped, ok := notebookStatusAliases[strings.ToLower(s)]; ok {
		return mapped, true
	}
	return s, false
}

// NormalizeNotebookKind 条目类型归一：规范值原样通过，英文/别名映射为规范值。
func NormalizeNotebookKind(s string) (string, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", false
	}
	if NotebookKinds[s] {
		return s, true
	}
	if mapped, ok := notebookKindAliases[strings.ToLower(s)]; ok {
		return mapped, true
	}
	return s, false
}

// notebookContentMaxRunes 单条条目内容上限（与事件 content 同量级，防失控写入）。
const notebookContentMaxRunes = 20000

// NotebookTopic notebook_topics 表行；列表/详情均附条目数与最新条目摘要
// （聚合列，单主题无条目时为空串/0）。
type NotebookTopic struct {
	ID               int64  `json:"id"`
	TopicKey         string `json:"topic_key"`
	Title            string `json:"title"`
	Status           string `json:"status"`
	CreatedAt        string `json:"created_at"`
	UpdatedAt        string `json:"updated_at"`
	EntryCount       int64  `json:"entry_count"`
	LastEntryAt      string `json:"last_entry_at"`
	LastEntryKind    string `json:"last_entry_kind"`
	LastEntryContent string `json:"last_entry_content"`
}

// NotebookEntry notebook_entries 表行（时间线节点）。
type NotebookEntry struct {
	ID      int64  `json:"id"`
	TopicID int64  `json:"topic_id"`
	Ts      string `json:"ts"`
	Kind    string `json:"kind"`
	Content string `json:"content"`
	TaskID  string `json:"task_id"`
	Agent   string `json:"agent"`
	Actor   string `json:"actor"`
}

// NotebookTopicUpdate 主题写入参数：指针为 nil 表示「未提供/保留原值」，
// 非 nil（含空串）表示覆盖。与 workspaces.WorkspaceWrite 同一风格。
// Status 须传规范值（中文）；API/工具层先做 NormalizeNotebookStatus。
type NotebookTopicUpdate struct {
	Title  *string
	Status *string
}

// notebookTopicCols 主题列 + 聚合列（条目数、最新条目时间/类型/内容）。
// 聚合用相关子查询：条目量级小（单主题几十条），无需 GROUP BY 拼接。
const notebookTopicCols = `id, topic_key, title, status, created_at, updated_at,
	(SELECT COUNT(*) FROM notebook_entries e WHERE e.topic_id = notebook_topics.id),
	COALESCE((SELECT e.ts FROM notebook_entries e WHERE e.topic_id = notebook_topics.id ORDER BY e.id DESC LIMIT 1), ''),
	COALESCE((SELECT e.kind FROM notebook_entries e WHERE e.topic_id = notebook_topics.id ORDER BY e.id DESC LIMIT 1), ''),
	COALESCE((SELECT e.content FROM notebook_entries e WHERE e.topic_id = notebook_topics.id ORDER BY e.id DESC LIMIT 1), '')`

func scanNotebookTopic(scan func(dest ...any) error) (NotebookTopic, error) {
	var t NotebookTopic
	err := scan(&t.ID, &t.TopicKey, &t.Title, &t.Status,
		&t.CreatedAt, &t.UpdatedAt, &t.EntryCount, &t.LastEntryAt,
		&t.LastEntryKind, &t.LastEntryContent)
	return t, err
}

// validateNotebookTopicUpdate 校验状态合法性（nil/空串 = 不改，放行）。
func validateNotebookTopicUpdate(in NotebookTopicUpdate) error {
	if in.Status != nil {
		st := strings.TrimSpace(*in.Status)
		if st != "" && !NotebookStatuses[st] {
			return fmt.Errorf("主题状态不合法：%s（可选 进行中/已完成/已中断/已搁置）", st)
		}
	}
	return nil
}

// UpsertNotebookTopicByKey 按 topic_key upsert 主题：同 key 不重复建档
// （记事本自动归档依赖此语义）。新建时 title 缺省取 key；已存在时仅覆盖
// 提供且非空的字段。
func (d *DB) UpsertNotebookTopicByKey(topicKey string, in NotebookTopicUpdate) (*NotebookTopic, error) {
	topicKey = strings.TrimSpace(topicKey)
	if topicKey == "" {
		return nil, fmt.Errorf("topic_key 不能为空")
	}
	if err := validateNotebookTopicUpdate(in); err != nil {
		return nil, err
	}
	existing, err := d.GetNotebookTopicByKey(topicKey)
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
			title = topicKey
		}
		status := NotebookStatusActive
		if in.Status != nil && strings.TrimSpace(*in.Status) != "" {
			status = strings.TrimSpace(*in.Status)
		}
		if _, err := d.conn.Exec(
			`INSERT INTO notebook_topics(topic_key,title,status,created_at,updated_at)
			 VALUES(?,?,?,?,?)`,
			topicKey, title, status, now, now); err != nil {
			return nil, err
		}
	} else {
		if _, err := d.conn.Exec(`UPDATE notebook_topics SET
				title = COALESCE(?, title),
				status = COALESCE(?, status),
				updated_at = ?
			WHERE topic_key = ?`,
			nullStr(in.Title), nullStr(in.Status), now, topicKey); err != nil {
			return nil, err
		}
	}
	return d.GetNotebookTopicByKey(topicKey)
}

// UpdateNotebookTopicByKey 按 topic_key 更新主题（PATCH 语义：nil 保留原值）。
// 目标不存在返回 (nil, nil)。
func (d *DB) UpdateNotebookTopicByKey(topicKey string, in NotebookTopicUpdate) (*NotebookTopic, error) {
	topicKey = strings.TrimSpace(topicKey)
	if topicKey == "" {
		return nil, fmt.Errorf("topic_key 不能为空")
	}
	if err := validateNotebookTopicUpdate(in); err != nil {
		return nil, err
	}
	res, err := d.conn.Exec(`UPDATE notebook_topics SET
			title = COALESCE(?, title),
			status = COALESCE(?, status),
			updated_at = ?
		WHERE topic_key = ?`,
		nullStr(in.Title), nullStr(in.Status), Now(), topicKey)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, nil
	}
	return d.GetNotebookTopicByKey(topicKey)
}

// ListNotebookTopics 主题列表（updated_at 倒序），附条目数与最新条目摘要。
// status / keyword 可选过滤（keyword 模糊匹配 title/topic_key）。
func (d *DB) ListNotebookTopics(status, keyword string, limit int) ([]NotebookTopic, error) {
	if limit <= 0 {
		limit = 50
	}
	status = strings.TrimSpace(status)
	keyword = strings.TrimSpace(keyword)
	if status != "" && !NotebookStatuses[status] {
		return nil, fmt.Errorf("主题状态不合法：%s（可选 进行中/已完成/已中断/已搁置）", status)
	}
	var args []any
	query := `SELECT ` + notebookTopicCols + ` FROM notebook_topics WHERE 1=1`
	if status != "" {
		query += ` AND status = ?`
		args = append(args, status)
	}
	if keyword != "" {
		pattern := "%" + escapeLike(keyword) + "%"
		query += ` AND (title LIKE ? ESCAPE '\' OR topic_key LIKE ? ESCAPE '\')`
		args = append(args, pattern, pattern)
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
func (d *DB) GetNotebookTopicByKey(topicKey string) (*NotebookTopic, error) {
	topicKey = strings.TrimSpace(topicKey)
	if topicKey == "" {
		return nil, nil
	}
	row := d.conn.QueryRow(`SELECT `+notebookTopicCols+` FROM notebook_topics WHERE topic_key = ?`, topicKey)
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
// 追加即置顶）。content 超长截断；kind 缺省兜底为「备注」；actor 兜底 user。
func (d *DB) InsertNotebookEntry(topicID int64, kind, content, taskID, agent, actor string) (*NotebookEntry, error) {
	if topicID <= 0 {
		return nil, fmt.Errorf("主题 id 不合法")
	}
	kind = strings.TrimSpace(kind)
	if kind == "" {
		kind = NotebookKindNote
	}
	if !NotebookKinds[kind] {
		return nil, fmt.Errorf("条目类型不合法：%s（可选 需求/派发/进展/结果/中断/恢复/备注）", kind)
	}
	content = strings.TrimSpace(content)
	if content == "" {
		return nil, fmt.Errorf("条目内容不能为空")
	}
	if r := []rune(content); len(r) > notebookContentMaxRunes {
		content = string(r[:notebookContentMaxRunes])
	}
	actor = strings.TrimSpace(actor)
	if actor == "" {
		actor = "user"
	}
	now := Now()
	res, err := d.conn.Exec(
		`INSERT INTO notebook_entries(topic_id,ts,kind,content,task_id,agent,actor)
		 VALUES(?,?,?,?,?,?,?)`,
		topicID, now, kind, content, strings.TrimSpace(taskID), strings.TrimSpace(agent), actor)
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	if _, err := d.conn.Exec(
		`UPDATE notebook_topics SET updated_at = ? WHERE id = ?`, now, topicID); err != nil {
		return nil, err
	}
	return &NotebookEntry{
		ID: id, TopicID: topicID, Ts: now, Kind: kind, Content: content,
		TaskID: strings.TrimSpace(taskID), Agent: strings.TrimSpace(agent), Actor: actor,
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
		`SELECT id, topic_id, ts, kind, content, task_id, agent, actor
		 FROM notebook_entries WHERE topic_id = ? ORDER BY id ASC LIMIT ?`,
		topicID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NotebookEntry
	for rows.Next() {
		var e NotebookEntry
		if err := rows.Scan(&e.ID, &e.TopicID, &e.Ts, &e.Kind, &e.Content,
			&e.TaskID, &e.Agent, &e.Actor); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// DeleteNotebookTopic 按 topic_key 删除主题及其全部条目（事务保证一致性）。
// 目标不存在返回 (false, nil)。
func (d *DB) DeleteNotebookTopic(topicKey string) (bool, error) {
	topicKey = strings.TrimSpace(topicKey)
	if topicKey == "" {
		return false, fmt.Errorf("topic_key 不能为空")
	}
	topic, err := d.GetNotebookTopicByKey(topicKey)
	if err != nil || topic == nil {
		return false, err
	}
	tx, err := d.conn.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM notebook_entries WHERE topic_id = ?`, topic.ID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(`DELETE FROM notebook_topics WHERE id = ?`, topic.ID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
