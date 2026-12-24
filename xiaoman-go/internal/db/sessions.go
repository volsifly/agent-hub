// sessions.go agent_sessions 表读写（CLI session 复用台账，对应 app/db.py）。
package db

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
)

// AgentSession agent_sessions 表行。
type AgentSession struct {
	ID            int64   `json:"id"`
	Agent         string  `json:"agent"`
	SessionKey    string  `json:"session_key"`
	CLISessionID  *string `json:"cli_session_id"`
	ProjectPath   string  `json:"project_path"`
	Topic         string  `json:"topic"`
	Status        string  `json:"status"`
	LastTaskID    *string `json:"last_task_id"`
	LastMessageID *int64  `json:"last_message_id"`
	ResumeCount   int     `json:"resume_count"`
	Meta          string  `json:"meta"`
	Source        string  `json:"source"`
	CreatedAt     string  `json:"created_at"`
	LastUsedAt    string  `json:"last_used_at"`
}

const sessionCols = `id, agent, session_key, cli_session_id, project_path, topic, status,
	last_task_id, last_message_id, resume_count, meta, source, created_at, last_used_at`

func scanSession(scan func(dest ...any) error) (AgentSession, error) {
	var s AgentSession
	var cliSess, lastTask sql.NullString
	var lastMsg sql.NullInt64
	err := scan(&s.ID, &s.Agent, &s.SessionKey, &cliSess, &s.ProjectPath, &s.Topic,
		&s.Status, &lastTask, &lastMsg, &s.ResumeCount, &s.Meta, &s.Source,
		&s.CreatedAt, &s.LastUsedAt)
	if err != nil {
		return AgentSession{}, err
	}
	if cliSess.Valid {
		v := cliSess.String
		s.CLISessionID = &v
	}
	if lastTask.Valid {
		v := lastTask.String
		s.LastTaskID = &v
	}
	if lastMsg.Valid {
		v := lastMsg.Int64
		s.LastMessageID = &v
	}
	return s, nil
}

// FindActiveSessionByKey 按 session_key 找 active 行。
func (d *DB) FindActiveSessionByKey(sessionKey string) (*AgentSession, error) {
	row := d.conn.QueryRow(
		`SELECT `+sessionCols+` FROM agent_sessions WHERE session_key = ? AND status = 'active'`,
		sessionKey)
	s, err := scanSession(row.Scan)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &s, nil
}

// ListActiveNamedSessions 某 agent 最近使用的命名会话（派发工具提示复用）。
func (d *DB) ListActiveNamedSessions(agent string, limit int) ([]map[string]any, error) {
	rows, err := d.conn.Query(
		`SELECT session_key, cli_session_id, topic, last_used_at FROM agent_sessions
		 WHERE agent = ? AND session_key LIKE ? AND status = 'active'
		 AND source = '' ORDER BY last_used_at DESC LIMIT ?`,
		agent, agent+"|named|%", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var key string
		var cliSess sql.NullString
		var topic, lastUsed string
		if err := rows.Scan(&key, &cliSess, &topic, &lastUsed); err != nil {
			return nil, err
		}
		var cs any
		if cliSess.Valid {
			cs = cliSess.String
		}
		out = append(out, map[string]any{
			"session_key": key, "cli_session_id": cs,
			"topic": topic, "last_used_at": lastUsed,
		})
	}
	return out, rows.Err()
}

// FindActiveSessionByTask 同一 task_id 的多轮调整：最近用过的 active session。
func (d *DB) FindActiveSessionByTask(agent, taskID string) (*AgentSession, error) {
	row := d.conn.QueryRow(
		`SELECT `+sessionCols+` FROM agent_sessions WHERE agent = ? AND last_task_id = ?
		 AND status = 'active' ORDER BY last_used_at DESC LIMIT 1`, agent, taskID)
	s, err := scanSession(row.Scan)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &s, nil
}

// FindActiveSessionByCLISessionID 按实际 CLI 会话 id（codex thread id / ACP
// session id）找 active 行：run_codex 传 session_id 直接续接、hook 事件登记
// 收敛都靠它。同 id 多行（不同 key）时取最近使用的。
func (d *DB) FindActiveSessionByCLISessionID(agent, cliSessionID string) (*AgentSession, error) {
	row := d.conn.QueryRow(
		`SELECT `+sessionCols+` FROM agent_sessions WHERE agent = ? AND cli_session_id = ?
		 AND status = 'active' ORDER BY last_used_at DESC LIMIT 1`, agent, cliSessionID)
	s, err := scanSession(row.Scan)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &s, nil
}

// FindActiveSessionIDsByPrefix 返回该 agent active 行中、cli_session_id 归一化
// （小写、去连字符）后具有给定前缀的完整 id（去重）。用于把被截断的会话 id
// 前缀（如 uuid 前 8 位短 id）解析回唯一完整 id，前缀匹配在 Go 侧完成。
func (d *DB) FindActiveSessionIDsByPrefix(agent, prefix string) ([]string, error) {
	rows, err := d.conn.Query(
		`SELECT DISTINCT cli_session_id FROM agent_sessions
		 WHERE agent = ? AND status = 'active'
		 AND cli_session_id IS NOT NULL AND cli_session_id != ''`, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		normalized := strings.ReplaceAll(strings.ToLower(s), "-", "")
		if strings.HasPrefix(normalized, prefix) {
			out = append(out, s)
		}
	}
	return out, rows.Err()
}

// FindRecentActiveSession 追加式任务：同 agent 同目录最近使用的 active session。
func (d *DB) FindRecentActiveSession(agent, projectPath string) (*AgentSession, error) {
	row := d.conn.QueryRow(
		`SELECT `+sessionCols+` FROM agent_sessions WHERE agent = ? AND project_path = ?
		 AND status = 'active' AND cli_session_id IS NOT NULL
		 AND (agent NOT IN ('codex', 'codebuddy') OR source NOT IN ('profile_scan', 'event_hook') OR topic != ''
              OR EXISTS (SELECT 1 FROM agent_runs r WHERE r.agent_name=agent_sessions.agent
                 AND r.cli_session_id=agent_sessions.cli_session_id AND r.status='done' AND r.cwd=agent_sessions.project_path))
         ORDER BY last_used_at DESC LIMIT 1`, agent, projectPath)
	s, err := scanSession(row.Scan)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &s, nil
}

// UpsertAgentSession 新建或命中复用后回写（幂等 ON CONFLICT；返回行 id）。
func (d *DB) UpsertAgentSession(agent, sessionKey string, cliSessionID *string,
	projectPath, topic string, taskID *string, messageID *int64) (int64, error) {
	now := Now()
	if _, err := d.conn.Exec(
		`INSERT INTO agent_sessions (agent, session_key, cli_session_id, project_path,
		 topic, status, last_task_id, last_message_id, resume_count, meta,
		 created_at, last_used_at)
		 VALUES (?, ?, ?, ?, ?, 'active', ?, ?, 0, '{}', ?, ?)
		 ON CONFLICT(session_key) DO UPDATE SET
		 cli_session_id = excluded.cli_session_id,
		 project_path = CASE
		   WHEN excluded.project_path != '' AND (
		     COALESCE(agent_sessions.cli_session_id, '') != COALESCE(excluded.cli_session_id, '')
		     OR agent_sessions.status != 'active'
		     OR agent_sessions.project_path = ''
		   ) THEN excluded.project_path
		   ELSE agent_sessions.project_path
		 END,
		 last_task_id = COALESCE(excluded.last_task_id, last_task_id),
		 last_message_id = COALESCE(excluded.last_message_id, last_message_id),
		 status = 'active', resume_count = resume_count + 1, last_used_at = ?`,
		agent, sessionKey, cliSessionID, projectPath, topic,
		taskID, messageID, now, now, now,
	); err != nil {
		return 0, err
	}
	var id int64
	err := d.conn.QueryRow(
		`SELECT id FROM agent_sessions WHERE session_key = ?`, sessionKey).Scan(&id)
	return id, err
}

// CloseCLISession 关闭同一实际 CLI 会话的所有复用记录。
func (d *DB) CloseCLISession(agent, cliSessionID string) error {
	_, err := d.conn.Exec(
		`UPDATE agent_sessions SET status='closed' WHERE agent=? AND cli_session_id=?`,
		agent, cliSessionID)
	return err
}

// CLISessionIsClosed 某 CLI session 是否已全部关闭（queued run 拉起时判断）。
func (d *DB) CLISessionIsClosed(agent, cliSessionID string) (bool, error) {
	var total int64
	var active sql.NullInt64
	err := d.conn.QueryRow(
		`SELECT COUNT(*), SUM(status='active') FROM agent_sessions
		 WHERE agent=? AND cli_session_id=?`, agent, cliSessionID,
	).Scan(&total, &active)
	if err != nil {
		return false, err
	}
	return total > 0 && (!active.Valid || active.Int64 == 0), nil
}

// GetAgentSession 按行 id 取 session。
func (d *DB) GetAgentSession(id int64) (*AgentSession, error) {
	row := d.conn.QueryRow(`SELECT `+sessionCols+` FROM agent_sessions WHERE id = ?`, id)
	s, err := scanSession(row.Scan)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &s, nil
}

// CloseAgentSession 显式关闭 session（原因记入 meta JSON）。
func (d *DB) CloseAgentSession(id int64, reason string) (*AgentSession, error) {
	row := d.conn.QueryRow(`SELECT meta FROM agent_sessions WHERE id = ?`, id)
	var meta string
	if err := row.Scan(&meta); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	metaMap := parseJSONMap(meta)
	if reason != "" {
		metaMap["closed_reason"] = reason
	}
	if _, err := d.conn.Exec(
		`UPDATE agent_sessions SET status = 'closed', meta = ? WHERE id = ?`,
		mustJSON(metaMap), id,
	); err != nil {
		return nil, err
	}
	return d.GetAgentSession(id)
}

// UpsertProfileSession 摸底同步：本机既有 CLI session 以 source='profile_scan' 幂等入表。
// 返回 (行 id, 动作 inserted|refreshed|skipped)。
func (d *DB) UpsertProfileSession(agent, cliSessionID, projectPath, topic,
	lastUsedAt string, metaExtra map[string]any) (int64, string, error) {
	sessionKey := agent + "|profile|" + cliSessionID
	now := Now()
	row := d.conn.QueryRow(
		`SELECT id, source, COALESCE(last_used_at, '') FROM agent_sessions WHERE session_key = ?`,
		sessionKey)
	var id int64
	var source, existingLast string
	err := row.Scan(&id, &source, &existingLast)
	if err == sql.ErrNoRows {
		meta := map[string]any{"source": "profile_scan"}
		for k, v := range metaExtra {
			meta[k] = v
		}
		res, ierr := d.conn.Exec(
			`INSERT INTO agent_sessions (agent, session_key, cli_session_id,
			 project_path, topic, status, source, meta, created_at, last_used_at)
			 VALUES (?, ?, ?, ?, ?, 'active', 'profile_scan', ?, ?, ?)`,
			agent, sessionKey, cliSessionID, projectPath, topic,
			mustJSON(meta), now, orDefault(lastUsedAt, now),
		)
		if ierr != nil {
			return 0, "", ierr
		}
		newID, _ := res.LastInsertId()
		return newID, "inserted", nil
	}
	if err != nil {
		return 0, "", err
	}
	if source != "profile_scan" {
		return id, "skipped", nil
	}
	_, uerr := d.conn.Exec(
		`UPDATE agent_sessions SET project_path = ?, topic = ?,
		 last_used_at = MAX(COALESCE(last_used_at, ''), ?) WHERE id = ?`,
		projectPath, topic, orDefault(lastUsedAt, existingLast), id)
	if uerr != nil {
		return 0, "", uerr
	}
	return id, "refreshed", nil
}

// normalizeProjectPathForHook hook 事件带的 cwd 规范化：绝对路径、去尾斜杠
// （与 agentsessions.NormalizePath 同规则；db 包不能反向依赖该包，就地实现）。
func normalizeProjectPathForHook(path string) string {
	if path == "" {
		return ""
	}
	if strings.HasPrefix(path, "~") {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, path[1:])
		}
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return strings.TrimRight(path, "/")
	}
	return abs
}

// UpsertHookSession hook 事件源头登记：codex hook / 外部 TUI 会话事件自带
// session_id 时，幂等登记进复用表（source='event_hook'），后续派发可凭该 id
// 直接 resume，不再依赖 profile_scan 扫文件反推。
// session_key 与 profile_scan 同构（agent|profile|<cli_session_id>），两条来源
// 在同一行上收敛；topic 留空——hook 事件拿不到任务主题，留空使
// FindProfileSession 按「同 agent 同项目路径」命中（与空主题 profile 行同语义）。
// 返回 (行 id, 动作 inserted|refreshed)。
func (d *DB) UpsertHookSession(agent, cliSessionID, projectPath string) (int64, string, error) {
	sessionKey := agent + "|profile|" + cliSessionID
	now := Now()
	action := "inserted"
	var existing int64
	if err := d.conn.QueryRow(
		`SELECT id FROM agent_sessions WHERE session_key = ?`, sessionKey).Scan(&existing); err == nil {
		action = "refreshed"
	}
	if _, err := d.conn.Exec(
		`INSERT INTO agent_sessions (agent, session_key, cli_session_id,
		 project_path, topic, status, source, meta, created_at, last_used_at)
		 VALUES (?, ?, ?, ?, '', 'active', 'event_hook', '{}', ?, ?)
		 ON CONFLICT(session_key) DO UPDATE SET
		 cli_session_id = excluded.cli_session_id,
		 project_path = CASE WHEN excluded.project_path != '' THEN excluded.project_path ELSE agent_sessions.project_path END,
		 source = 'event_hook', last_used_at = ?`,
		agent, sessionKey, cliSessionID, normalizeProjectPathForHook(projectPath), now, now, now); err != nil {
		return 0, "", err
	}
	var id int64
	err := d.conn.QueryRow(
		`SELECT id FROM agent_sessions WHERE session_key = ?`, sessionKey).Scan(&id)
	return id, action, err
}

// FindProfileSession 派发匹配：按项目路径 + 主题找摸底扫描或 hook 事件登记的
// 既有本机 session（profile_scan / event_hook 两种来源均可直接 resume）。
func (d *DB) FindProfileSession(agent, projectPath, topic string) (*AgentSession, error) {
	row := d.conn.QueryRow(
		`SELECT `+sessionCols+` FROM agent_sessions WHERE agent = ?
		 AND source IN ('profile_scan', 'event_hook')
		 AND status = 'active' AND project_path = ? AND cli_session_id IS NOT NULL
		 AND (topic = ? OR topic = '')
		 ORDER BY (topic = ?) DESC, last_used_at DESC LIMIT 1`,
		agent, projectPath, topic, topic)
	s, err := scanSession(row.Scan)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &s, nil
}

// ListAgentSessions session 台账（管理页用）。
func (d *DB) ListAgentSessions(status, agent, source string, limit int) ([]AgentSession, error) {
	q := `SELECT ` + sessionCols + ` FROM agent_sessions`
	var conds []string
	var args []any
	if status != "" {
		conds = append(conds, "status = ?")
		args = append(args, status)
	}
	if agent != "" {
		conds = append(conds, "agent = ?")
		args = append(args, agent)
	}
	if source != "" {
		conds = append(conds, "source = ?")
		args = append(args, source)
	}
	if len(conds) > 0 {
		q += " WHERE " + joinAND(conds)
	}
	q += ` ORDER BY last_used_at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := d.conn.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentSession
	for rows.Next() {
		s, err := scanSession(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
