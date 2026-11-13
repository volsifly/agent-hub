// attachments.go attachments 表读写 + quota_snapshots（对应 app/db.py 与 io_layers）。
package db

import (
	"database/sql"
	"time"
)

// Attachment attachments 表行。
type Attachment struct {
	ID        int64   `json:"id"`
	Token     string  `json:"token"`
	OrigName  string  `json:"orig_name"`
	Mime      string  `json:"mime"`
	Size      int64   `json:"size"`
	LocalPath string  `json:"local_path"`
	Channel   string  `json:"channel"`
	Direction string  `json:"direction"`
	TaskID    *string `json:"task_id"`
	MessageID *int64  `json:"message_id"`
	CreatedAt string  `json:"created_at"`
}

// ToAPI 出参视图（对应 io_layers.Attachment.to_api）。
func (a *Attachment) ToAPI() map[string]any {
	return map[string]any{
		"token": a.Token, "filename": a.OrigName, "mime": a.Mime,
		"size": a.Size, "url": "/files/" + a.Token,
		"channel": a.Channel, "direction": a.Direction,
	}
}

const attachmentCols = `id, token, orig_name, mime, size, local_path, channel, direction,
	task_id, message_id, created_at`

func scanAttachment(scan func(dest ...any) error) (Attachment, error) {
	var a Attachment
	var taskID sql.NullString
	var msgID sql.NullInt64
	err := scan(&a.ID, &a.Token, &a.OrigName, &a.Mime, &a.Size, &a.LocalPath,
		&a.Channel, &a.Direction, &taskID, &msgID, &a.CreatedAt)
	if err != nil {
		return Attachment{}, err
	}
	if taskID.Valid {
		v := taskID.String
		a.TaskID = &v
	}
	if msgID.Valid {
		v := msgID.Int64
		a.MessageID = &v
	}
	return a, nil
}

// InsertAttachment 新增附件行，返回 id。
func (d *DB) InsertAttachment(token, origName, mime string, size int64, localPath,
	channel, direction string, taskID *string, messageID *int64) (int64, error) {
	res, err := d.conn.Exec(
		`INSERT INTO attachments (token, orig_name, mime, size, local_path,
		 channel, direction, task_id, message_id, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		token, origName, mime, size, localPath, channel, direction, taskID, messageID, Now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// GetAttachmentByToken 按 token 查附件。
func (d *DB) GetAttachmentByToken(token string) (*Attachment, error) {
	row := d.conn.QueryRow(`SELECT `+attachmentCols+` FROM attachments WHERE token = ?`, token)
	a, err := scanAttachment(row.Scan)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &a, nil
}

// AttachmentsForMessage 某消息的附件（按 id 升序）。
func (d *DB) AttachmentsForMessage(messageID int64) ([]Attachment, error) {
	return d.queryAttachments(
		`SELECT `+attachmentCols+` FROM attachments WHERE message_id = ? ORDER BY id`,
		messageID)
}

// AttachmentsForTask 某任务的附件。
func (d *DB) AttachmentsForTask(taskID string) ([]Attachment, error) {
	return d.queryAttachments(
		`SELECT `+attachmentCols+` FROM attachments WHERE task_id = ? ORDER BY id`, taskID)
}

func (d *DB) queryAttachments(q string, args ...any) ([]Attachment, error) {
	rows, err := d.conn.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Attachment
	for rows.Next() {
		a, err := scanAttachment(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// BindAttachmentsToTask 输入侧：上传后绑定 task_id。
func (d *DB) BindAttachmentsToTask(tokens []string, taskID string) error {
	if len(tokens) == 0 {
		return nil
	}
	for _, t := range tokens {
		if _, err := d.conn.Exec(
			`UPDATE attachments SET task_id = ? WHERE token = ? AND task_id IS NULL`,
			taskID, t); err != nil {
			return err
		}
	}
	return nil
}

// BindAttachmentsToMessage 消息落库后回填 message_id（按 task_id 或显式 tokens）。
func (d *DB) BindAttachmentsToMessage(taskID *string, messageID int64, tokens []string) error {
	if len(tokens) > 0 {
		for _, t := range tokens {
			if _, err := d.conn.Exec(
				`UPDATE attachments SET message_id = ? WHERE token = ? AND message_id IS NULL`,
				messageID, t); err != nil {
				return err
			}
		}
		return nil
	}
	if taskID != nil && *taskID != "" {
		_, err := d.conn.Exec(
			`UPDATE attachments SET message_id = ? WHERE task_id = ? AND message_id IS NULL`,
			messageID, *taskID)
		return err
	}
	return nil
}

// InsertQuotaSnapshot 用量快照落库（空快照跳过返回 0）。
func (d *DB) InsertQuotaSnapshot(raw string, glmUsed, glmTool, codexPrimary, codexWeekly *float64) (int64, error) {
	if glmUsed == nil && glmTool == nil && codexPrimary == nil && codexWeekly == nil && raw == "{}" {
		return 0, nil
	}
	res, err := d.conn.Exec(
		`INSERT INTO quota_snapshots (glm_used_pct, glm_tool_pct, codex_primary_pct,
		 codex_weekly_pct, raw, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
		glmUsed, glmTool, codexPrimary, codexWeekly, raw, Now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// CleanupQuotaSnapshots 删除超过保留期的快照行，返回删除数。
func (d *DB) CleanupQuotaSnapshots(retentionDays float64) (int64, error) {
	cutoff := time.Now().Add(-time.Duration(retentionDays * float64(24*time.Hour))).Format("2006-01-02T15:04:05")
	res, err := d.conn.Exec(`DELETE FROM quota_snapshots WHERE created_at < ?`, cutoff)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Vacuum 回收删除后的磁盘空间。
func (d *DB) Vacuum() error {
	_, err := d.conn.Exec("VACUUM")
	return err
}
