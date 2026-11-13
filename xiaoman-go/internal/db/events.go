// events.go event_logs 表读写（对应 app/db.py 的外部事件部分）。
package db

import (
	"database/sql"
	"strings"
)

// InsertEventLog 外部推送事件落库（接收即落库，处理结果另行走事件链路）。
func (d *DB) InsertEventLog(eventName, eventType, channel, content, source,
	sessionID, metadata, createdAt string) (int64, error) {
	if createdAt == "" {
		createdAt = Now()
	}
	res, err := d.conn.Exec(
		`INSERT INTO event_logs (event_name, event_type, channel, source,
		 content, session_id, metadata, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		eventName, eventType, channel, source, content, sessionID, metadata, createdAt)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListEventLogs 最近的推送事件（新→旧），可按事件名字过滤。
func (d *DB) ListEventLogs(limit int, eventName string) ([]map[string]any, error) {
	q := `SELECT id, event_name, event_type, channel, source, content, session_id, metadata, created_at
	      FROM event_logs`
	var args []any
	if eventName != "" {
		q += ` WHERE event_name = ?`
		args = append(args, eventName)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := d.conn.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var id int64
		var name, typ, channel, source, content, sessionID, metadata, createdAt string
		if err := rows.Scan(&id, &name, &typ, &channel, &source, &content,
			&sessionID, &metadata, &createdAt); err != nil {
			return nil, err
		}
		out = append(out, map[string]any{
			"id": id, "event_name": name, "event_type": typ, "channel": channel,
			"source": source, "content": content, "session_id": sessionID,
			"metadata": metadata, "created_at": createdAt,
		})
	}
	return out, rows.Err()
}

var _ = sql.ErrNoRows
var _ = strings.TrimSpace
