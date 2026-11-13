// tasks.go tasks 表读写（对应 app/db.py 任务部分 + task_queue 落库语义）。
package db

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"time"
)

// Task tasks 表行（含 Go 版补充的 channel/session_key 列）。
type Task struct {
	ID             string  `json:"id"`
	SessionID      string  `json:"session_id"`
	Content        string  `json:"content"`
	Status         string  `json:"status"`
	Attempts       int     `json:"attempts"`
	MaxAttempts    int     `json:"max_attempts"`
	MessageID      *int64  `json:"message_id"`
	ReplyMessageID *int64  `json:"reply_message_id"`
	Result         *string `json:"result"`
	Error          *string `json:"error"`
	CallbackURL    *string `json:"callback_url"`
	CreatedAt      string  `json:"created_at"`
	UpdatedAt      string  `json:"updated_at"`
	StartedAt      *string `json:"started_at"`
	FinishedAt     *string `json:"finished_at"`
	DurationMs     *int64  `json:"duration_ms"`
	SessionKey     *string `json:"session_key"`
	Channel        string  `json:"channel"`
}

func newTaskID() string {
	// 与 Python 版一致的 32 位 hex（uuid4().hex）形态
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// InsertTask 创建任务（对应 db.insert_task），返回完整行。
func (d *DB) InsertTask(sessionID, content string, maxAttempts int,
	callbackURL, sessionKey, channel string) (Task, error) {
	id := newTaskID()
	now := Now()
	_, err := d.conn.Exec(
		`INSERT INTO tasks (id, session_id, content, status, attempts, max_attempts,
		 callback_url, session_key, channel, created_at, updated_at)
		 VALUES (?, ?, ?, 'pending', 0, ?, ?, ?, ?, ?, ?)`,
		id, sessionID, content, maxAttempts, nullIfEmpty(callbackURL),
		nullIfEmpty(sessionKey), channel, now, now,
	)
	if err != nil {
		return Task{}, err
	}
	return d.GetTask(id)
}

func (d *DB) scanTask(scan func(dest ...any) error) (Task, error) {
	var t Task
	var msgID, replyID, duration sql.NullInt64
	var result, errStr, cb, started, finished, sessKey sql.NullString
	err := scan(&t.ID, &t.SessionID, &t.Content, &t.Status, &t.Attempts, &t.MaxAttempts,
		&msgID, &replyID, &result, &errStr, &cb, &t.CreatedAt, &t.UpdatedAt,
		&started, &finished, &duration, &sessKey, &t.Channel)
	if err != nil {
		return Task{}, err
	}
	if msgID.Valid {
		v := msgID.Int64
		t.MessageID = &v
	}
	if replyID.Valid {
		v := replyID.Int64
		t.ReplyMessageID = &v
	}
	if result.Valid {
		v := result.String
		t.Result = &v
	}
	if errStr.Valid {
		v := errStr.String
		t.Error = &v
	}
	if cb.Valid {
		v := cb.String
		t.CallbackURL = &v
	}
	if started.Valid {
		v := started.String
		t.StartedAt = &v
	}
	if finished.Valid {
		v := finished.String
		t.FinishedAt = &v
	}
	if duration.Valid {
		v := duration.Int64
		t.DurationMs = &v
	}
	if sessKey.Valid {
		v := sessKey.String
		t.SessionKey = &v
	}
	return t, nil
}

const taskCols = `id, session_id, content, status, attempts, max_attempts, message_id,
	reply_message_id, result, error, callback_url, created_at, updated_at,
	started_at, finished_at, duration_ms, session_key, channel`

// GetTask 按 id 取任务。
func (d *DB) GetTask(id string) (Task, error) {
	row := d.conn.QueryRow(`SELECT `+taskCols+` FROM tasks WHERE id = ?`, id)
	t, err := d.scanTask(row.Scan)
	if err != nil && err != sql.ErrNoRows {
		return Task{}, err
	}
	return t, nil
}

// ListTasks 任务台账（支持按状态过滤）。
func (d *DB) ListTasks(sessionID string, limit, offset int, status string) ([]Task, error) {
	q := `SELECT ` + taskCols + ` FROM tasks`
	var conds []string
	var args []any
	if sessionID != "" {
		conds = append(conds, "session_id = ?")
		args = append(args, sessionID)
	}
	if status != "" {
		conds = append(conds, "status = ?")
		args = append(args, status)
	}
	if len(conds) > 0 {
		q += " WHERE " + joinAND(conds)
	}
	q += ` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)
	rows, err := d.conn.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		t, err := d.scanTask(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func joinAND(conds []string) string {
	s := ""
	for i, c := range conds {
		if i > 0 {
			s += " AND "
		}
		s += c
	}
	return s
}

// joinComma SET 子句专用：逗号连接。
func joinComma(conds []string) string {
	s := ""
	for i, c := range conds {
		if i > 0 {
			s += ", "
		}
		s += c
	}
	return s
}

// CountTasksByStatus 各状态任务计数（管理页用）。
func (d *DB) CountTasksByStatus() (map[string]int64, error) {
	rows, err := d.conn.Query(`SELECT status, COUNT(*) FROM tasks GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var s string
		var n int64
		if err := rows.Scan(&s, &n); err != nil {
			return nil, err
		}
		out[s] = n
	}
	return out, rows.Err()
}

// UnfinishedTasks 未到终态任务（重启恢复 / 前端刷新恢复）。
func (d *DB) UnfinishedTasks(sessionID string) ([]Task, error) {
	q := `SELECT ` + taskCols + ` FROM tasks
	      WHERE status IN ('pending','running','retrying')`
	var args []any
	if sessionID != "" {
		q += ` AND session_id = ?`
		args = append(args, sessionID)
	}
	q += ` ORDER BY created_at ASC`
	rows, err := d.conn.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		t, err := d.scanTask(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// TaskUpdate 任务字段白名单更新（对应 db.update_task；updated_at 自动刷新）。
type TaskUpdate struct {
	Status         *string
	Attempts       *int
	MessageID      *int64
	ReplyMessageID *int64
	Result         *string
	Error          *string // nil=不改；指向空串=写 NULL 之外的场景用 ClearError
	ClearError     bool
	StartedAt      *string
	ClearStartedAt bool
	FinishedAt     *string
	ClearFinished  bool
	DurationMs     *int64
	SessionKey     *string
}

// UpdateTask 按字段更新任务行。
func (d *DB) UpdateTask(id string, u TaskUpdate) error {
	sets := []string{"updated_at = ?"}
	args := []any{Now()}
	if u.Status != nil {
		sets = append(sets, "status = ?")
		args = append(args, *u.Status)
	}
	if u.Attempts != nil {
		sets = append(sets, "attempts = ?")
		args = append(args, *u.Attempts)
	}
	if u.MessageID != nil {
		sets = append(sets, "message_id = ?")
		args = append(args, *u.MessageID)
	}
	if u.ReplyMessageID != nil {
		sets = append(sets, "reply_message_id = ?")
		args = append(args, *u.ReplyMessageID)
	}
	if u.Result != nil {
		sets = append(sets, "result = ?")
		args = append(args, *u.Result)
	}
	if u.Error != nil {
		sets = append(sets, "error = ?")
		args = append(args, *u.Error)
	} else if u.ClearError {
		sets = append(sets, "error = NULL")
	}
	if u.StartedAt != nil {
		sets = append(sets, "started_at = ?")
		args = append(args, *u.StartedAt)
	} else if u.ClearStartedAt {
		sets = append(sets, "started_at = NULL")
	}
	if u.FinishedAt != nil {
		sets = append(sets, "finished_at = ?")
		args = append(args, *u.FinishedAt)
	} else if u.ClearFinished {
		sets = append(sets, "finished_at = NULL")
	}
	if u.DurationMs != nil {
		sets = append(sets, "duration_ms = ?")
		args = append(args, *u.DurationMs)
	}
	if u.SessionKey != nil {
		sets = append(sets, "session_key = ?")
		args = append(args, *u.SessionKey)
	}
	args = append(args, id)
	_, err := d.conn.Exec(`UPDATE tasks SET `+joinComma(sets)+` WHERE id = ?`, args...)
	return err
}
