// notebook_refs.go 记事本详情页只读关联查询：按 task_ref（任务 ID / 前缀 / session_key / cli_session_id）
// 从 tasks、agent_runs、agent_sessions 补全任务与关联元数据，仅用于单主题详情接口，不暴露敏感字段。
package db

import (
	"database/sql"
	"strconv"
	"strings"
)

// NotebookTaskRecord 记事本详情页展示的单条关联任务记录。
type NotebookTaskRecord struct {
	Ref        string `json:"ref"`
	TaskID     string `json:"task_id,omitempty"`
	Agent      string `json:"agent,omitempty"`
	Status     string `json:"status,omitempty"`
	Summary    string `json:"summary,omitempty"`
	Content    string `json:"content,omitempty"`
	Result     string `json:"result,omitempty"`
	Error      string `json:"error,omitempty"`
	Time       string `json:"time,omitempty"`
	Channel    string `json:"channel,omitempty"`
	SessionKey string `json:"session_key,omitempty"`
	Workspace  string `json:"workspace,omitempty"`
	OutputPath string `json:"output_path,omitempty"`
	SourceType string `json:"source_type,omitempty"` // task | session | run | unmatched
	Matched    bool   `json:"matched"`
}

// ResolveNotebookTaskRef 按单个 task_ref 只读查询关联台账记录。
// 匹配优先级：tasks（精确 ID / 前缀 ID / session_key）-> agent_sessions -> agent_runs。
func (d *DB) ResolveNotebookTaskRef(ref string) NotebookTaskRecord {
	ref = strings.TrimSpace(ref)
	rec := NotebookTaskRecord{Ref: ref, SourceType: "unmatched"}
	if d == nil || d.conn == nil || ref == "" {
		return rec
	}

	// 1. 优先查 tasks 表
	if t, ok := d.findTaskByRef(ref); ok {
		rec.Matched = true
		rec.SourceType = "task"
		rec.TaskID = t.ID
		rec.Status = t.Status
		rec.Summary = firstLineSummary(t.Content, 120)
		rec.Content = trimRunes(t.Content, 4000)
		rec.Result = trimRunes(derefStr(t.Result), 4000)
		rec.Error = trimRunes(derefStr(t.Error), 2000)
		rec.Time = pickTime(t.UpdatedAt, t.CreatedAt)
		rec.Channel = strings.TrimSpace(t.Channel)
		if t.SessionKey != nil {
			rec.SessionKey = strings.TrimSpace(*t.SessionKey)
		}
		// 若有关联 message_id，顺便查最近一次 agent_runs 补全 agent / workspace / output_path
		if t.MessageID != nil {
			if run, rok := d.findLatestRunByMessageID(*t.MessageID); rok {
				rec.Agent = strings.TrimSpace(run.AgentName)
				rec.Workspace = strings.TrimSpace(run.Cwd)
				if run.LogPath != nil {
					rec.OutputPath = strings.TrimSpace(*run.LogPath)
				}
				if rec.SessionKey == "" && run.CLISessionID != nil {
					rec.SessionKey = strings.TrimSpace(*run.CLISessionID)
				}
				if rec.Summary == "" {
					rec.Summary = firstLineSummary(run.Task, 120)
				}
				if rec.Content == "" {
					rec.Content = trimRunes(run.Task, 4000)
				}
				if out := trimRunes(run.Output, 4000); out != "" {
					rec.Result = out
				}
				if errMsg := trimRunes(derefStr(run.Error), 2000); errMsg != "" {
					rec.Error = errMsg
				}
			}
		}
		return rec
	}

	// 2. 查 agent_sessions 表（session_key / 命名后缀 / cli_session_id）
	if sess, ok := d.findSessionByRef(ref); ok {
		rec.Matched = true
		rec.SourceType = "session"
		rec.Agent = strings.TrimSpace(sess.Agent)
		rec.Status = strings.TrimSpace(sess.Status)
		rec.Summary = firstLineSummary(sess.Topic, 120)
		rec.Content = trimRunes(sess.Topic, 4000)
		rec.Time = pickTime(sess.LastUsedAt, sess.CreatedAt)
		rec.SessionKey = strings.TrimSpace(sess.SessionKey)
		rec.Workspace = strings.TrimSpace(sess.ProjectPath)
		rec.Channel = strings.TrimSpace(sess.Source)
		if sess.LastTaskID != nil {
			rec.TaskID = strings.TrimSpace(*sess.LastTaskID)
		}
		return rec
	}

	// 3. 查 agent_runs 表（cli_session_id / queue_key）
	if run, ok := d.findRunByRef(ref); ok {
		rec.Matched = true
		rec.SourceType = "run"
		rec.Agent = strings.TrimSpace(run.AgentName)
		rec.Status = strings.TrimSpace(run.Status)
		rec.Summary = firstLineSummary(run.Task, 120)
		rec.Content = trimRunes(run.Task, 4000)
		rec.Result = trimRunes(run.Output, 4000)
		rec.Error = trimRunes(derefStr(run.Error), 2000)
		rec.Time = pickTime(derefStr(run.FinishedAt), run.CreatedAt)
		rec.Workspace = strings.TrimSpace(run.Cwd)
		if run.CLISessionID != nil {
			rec.SessionKey = strings.TrimSpace(*run.CLISessionID)
		}
		if run.LogPath != nil {
			rec.OutputPath = strings.TrimSpace(*run.LogPath)
		}
		return rec
	}

	// 4. 查 event_logs 表（非小满派发、通过外部事件/hook 通知进来的任务）
	if ev, ok := d.findEventByRef(ref); ok {
		rec.Matched = true
		rec.SourceType = "event"
		rec.Agent = firstNonEmpty(ev.Channel, ev.Source, "event")
		rec.Status = inferEventStatus(ev.EventName, ev.EventType, ev.Content)
		rec.Summary = firstLineSummary(firstNonEmpty(ev.EventName, ev.Content), 120)
		rec.Content = trimRunes(ev.Content, 4000)
		rec.Result = trimRunes(ev.Content, 4000)
		rec.Time = strings.TrimSpace(ev.CreatedAt)
		rec.Channel = firstNonEmpty(ev.Channel, ev.Source)
		rec.SessionKey = firstNonEmpty(ev.CLISessionID, ev.SessionID)
		rec.Workspace = extractEventWorkspace(ev.Content)
		return rec
	}

	return rec
}

func (d *DB) findTaskByRef(ref string) (Task, bool) {
	// 精确匹配 id
	row := d.conn.QueryRow(`SELECT `+taskCols+` FROM tasks WHERE id = ? LIMIT 1`, ref)
	if t, err := d.scanTask(row.Scan); err == nil {
		return t, true
	}
	// 短前缀匹配 id（至少 6 位，避免误匹配）
	if len(ref) >= 6 {
		row = d.conn.QueryRow(`SELECT `+taskCols+` FROM tasks WHERE id LIKE ? ORDER BY updated_at DESC LIMIT 1`, ref+"%")
		if t, err := d.scanTask(row.Scan); err == nil {
			return t, true
		}
	}
	// 按 session_key 匹配最近一条任务
	row = d.conn.QueryRow(`SELECT `+taskCols+` FROM tasks WHERE session_key = ? ORDER BY updated_at DESC LIMIT 1`, ref)
	if t, err := d.scanTask(row.Scan); err == nil {
		return t, true
	}
	return Task{}, false
}

func (d *DB) findLatestRunByMessageID(msgID int64) (Run, bool) {
	row := d.conn.QueryRow(`SELECT `+runCols+` FROM agent_runs WHERE message_id = ? ORDER BY id DESC LIMIT 1`, msgID)
	r, err := scanRun(row.Scan)
	if err != nil {
		return Run{}, false
	}
	return r, true
}

func (d *DB) findSessionByRef(ref string) (AgentSession, bool) {
	row := d.conn.QueryRow(
		`SELECT `+sessionCols+` FROM agent_sessions
		 WHERE session_key = ? OR cli_session_id = ? OR session_key LIKE ?
		 ORDER BY last_used_at DESC LIMIT 1`,
		ref, ref, "%|"+ref,
	)
	s, err := scanSession(row.Scan)
	if err != nil {
		if err != sql.ErrNoRows {
			return AgentSession{}, false
		}
		return AgentSession{}, false
	}
	return s, true
}

func (d *DB) findRunByRef(ref string) (Run, bool) {
	row := d.conn.QueryRow(
		`SELECT `+runCols+` FROM agent_runs
		 WHERE cli_session_id = ? OR queue_key = ?
		 ORDER BY id DESC LIMIT 1`,
		ref, ref,
	)
	r, err := scanRun(row.Scan)
	if err != nil {
		return Run{}, false
	}
	return r, true
}

type eventLogRow struct {
	ID           int64
	EventName    string
	EventType    string
	Channel      string
	Source       string
	Content      string
	SessionID    string
	CreatedAt    string
	CLISessionID string
}

func (d *DB) findEventByRef(ref string) (eventLogRow, bool) {
	// 支持 event:<id> 或纯数字 ID 直接定位事件
	idStr := strings.TrimPrefix(ref, "event:")
	if id, err := strconv.ParseInt(idStr, 10, 64); err == nil && id > 0 {
		row := d.conn.QueryRow(
			`SELECT id, event_name, event_type, channel, source, content, session_id, created_at, cli_session_id
			 FROM event_logs WHERE id = ? LIMIT 1`, id)
		var ev eventLogRow
		if err := row.Scan(&ev.ID, &ev.EventName, &ev.EventType, &ev.Channel, &ev.Source,
			&ev.Content, &ev.SessionID, &ev.CreatedAt, &ev.CLISessionID); err == nil {
			return ev, true
		}
	}
	// 按 cli_session_id 或 session_id 匹配最近一条外部事件通知
	row := d.conn.QueryRow(
		`SELECT id, event_name, event_type, channel, source, content, session_id, created_at, cli_session_id
		 FROM event_logs WHERE cli_session_id = ? OR session_id = ?
		 ORDER BY id DESC LIMIT 1`, ref, ref)
	var ev eventLogRow
	if err := row.Scan(&ev.ID, &ev.EventName, &ev.EventType, &ev.Channel, &ev.Source,
		&ev.Content, &ev.SessionID, &ev.CreatedAt, &ev.CLISessionID); err != nil {
		return eventLogRow{}, false
	}
	return ev, true
}

func inferEventStatus(name, typ, content string) string {
	hay := strings.ToLower(name + " " + typ + " " + firstLineSummary(content, 80))
	switch {
	case strings.Contains(hay, "fail") || strings.Contains(hay, "error") || strings.Contains(hay, "失败") || strings.Contains(hay, "错误") || strings.Contains(hay, "中断"):
		return "error"
	case strings.Contains(hay, "done") || strings.Contains(hay, "complet") || strings.Contains(hay, "完成"):
		return "done"
	default:
		return "done"
	}
}

func extractEventWorkspace(content string) string {
	for _, line := range strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		for _, prefix := range []string{"工作目录:", "工作目录：", "cwd:", "CWD:"} {
			if strings.HasPrefix(line, prefix) {
				return strings.TrimSpace(strings.TrimPrefix(line, prefix))
			}
		}
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func firstLineSummary(s string, maxRunes int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	if s == "" {
		return ""
	}
	line, _, _ := strings.Cut(s, "\n")
	line = strings.TrimSpace(line)
	r := []rune(line)
	if len(r) > maxRunes {
		return string(r[:maxRunes]) + "…"
	}
	return line
}

func pickTime(primary, fallback string) string {
	if strings.TrimSpace(primary) != "" {
		return strings.TrimSpace(primary)
	}
	return strings.TrimSpace(fallback)
}

func trimRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
	if s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) > maxRunes {
		return string(r[:maxRunes]) + "…"
	}
	return s
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
