// messages.go messages 表读写（对应 app/db.py 的消息部分）。
package db

import (
	"database/sql"
	"strings"
)

// Message messages 表行（JSON 字段名与 Python 版 dict(row) 一致，前端零改造）。
type Message struct {
	ID               int64   `json:"id"`
	SessionID        string  `json:"session_id"`
	Role             string  `json:"role"`
	AgentName        *string `json:"agent_name"`
	Content          string  `json:"content"`
	Channel          string  `json:"channel"`
	CreatedAt        string  `json:"created_at"`
	ReplyToMessageID *int64  `json:"reply_to_message_id,omitempty"`
}

// InsertMessage 插入一条消息，返回 id（对应 db.insert_message；agentName 传 nil 表示 NULL）。
func (d *DB) InsertMessage(sessionID, role string, agentName any, content, channel string) (int64, error) {
	return d.insertMessage(sessionID, role, agentName, content, channel, 0)
}

// InsertReply 保存助手正文及其可选引用。无效目标留空。
func (d *DB) InsertReply(sessionID, agentName, content, channel string, replyTo int64) (int64, error) {
	return d.insertMessage(sessionID, "assistant", agentName, content, channel, replyTo)
}

func (d *DB) insertMessage(sessionID, role string, agentName any, content, channel string, replyTo int64) (int64, error) {
	res, err := d.conn.Exec(
		`INSERT INTO messages (session_id, role, agent_name, content, channel, created_at, reply_to_message_id)
		 VALUES (?, ?, ?, ?, ?, ?, (SELECT id FROM messages WHERE id = ? AND session_id = ? AND role = 'user'))`,
		sessionID, role, agentName, content, channel, Now(), replyTo, sessionID,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ChannelOfSession 从 session_id 前缀派生渠道（兜底；显式 channel 优先）。
func ChannelOfSession(sessionID string) string {
	prefix := strings.SplitN(sessionID, ":", 2)[0]
	switch prefix {
	case "dingtalk", "wechat", "email":
		return prefix
	}
	return "web"
}

func scanMessage(scan func(dest ...any) error) (Message, error) {
	var m Message
	var agentName sql.NullString
	if err := scan(&m.ID, &m.SessionID, &m.Role, &agentName, &m.Content, &m.Channel, &m.CreatedAt, &m.ReplyToMessageID); err != nil {
		return Message{}, err
	}
	if agentName.Valid {
		s := agentName.String
		m.AgentName = &s
	}
	return m, nil
}

const messageCols = `id, session_id, role, agent_name, content, channel, created_at, reply_to_message_id`

// GetRecentMessages 最近 limit 条（旧→新），对应 db.get_recent_messages。
func (d *DB) GetRecentMessages(sessionID string, limit int) ([]Message, error) {
	return d.getRecentMessages(sessionID, limit, nil)
}

func (d *DB) getRecentMessages(sessionID string, limit int, beforeID *int64) ([]Message, error) {
	q := `SELECT ` + messageCols + ` FROM messages WHERE session_id = ?`
	args := []any{sessionID}
	if beforeID != nil {
		q += ` AND id < ?`
		args = append(args, *beforeID)
	}
	rows, err := d.conn.Query(q+` ORDER BY id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		m, err := scanMessage(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, rows.Err()
}

// GetHistory 页面历史：消息列表（旧→新），对应 db.get_history（runs 由调用方附）。
func (d *DB) GetHistory(sessionID string, limit int) ([]Message, error) {
	return d.GetRecentMessages(sessionID, limit)
}

// GetHistoryPage 额外读一条确定是否还有更早的消息，返回的消息仍是旧→新。
func (d *DB) GetHistoryPage(sessionID string, limit int, beforeID *int64) ([]Message, bool, error) {
	msgs, err := d.getRecentMessages(sessionID, limit+1, beforeID)
	if err != nil {
		return nil, false, err
	}
	if len(msgs) > limit {
		return msgs[1:], true, nil
	}
	return msgs, false, nil
}

// GetMessagesAfter 增量拉取 id > afterID 的消息（旧→新），对应 db.get_messages_after。
func (d *DB) GetMessagesAfter(afterID int64, sessionID string, limit int) ([]Message, error) {
	rows, err := d.conn.Query(
		`SELECT `+messageCols+` FROM messages WHERE session_id = ? AND id > ?
		 ORDER BY id ASC LIMIT ?`, sessionID, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		m, err := scanMessage(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// GetMessage 按 id 取消息（对应 db.get_message）。
func (d *DB) GetMessage(id int64) (*Message, error) {
	row := d.conn.QueryRow(`SELECT `+messageCols+` FROM messages WHERE id = ?`, id)
	m, err := scanMessage(row.Scan)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &m, nil
}

// GetMaxMessageID 当前最大消息 id（增量轮询起始水位）。
func (d *DB) GetMaxMessageID(sessionID string) (int64, error) {
	q := `SELECT COALESCE(MAX(id), 0) FROM messages`
	var args []any
	if sessionID != "" {
		q += ` WHERE session_id = ?`
		args = append(args, sessionID)
	}
	var m int64
	err := d.conn.QueryRow(q, args...).Scan(&m)
	return m, err
}
