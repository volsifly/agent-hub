// runs.go agent_runs 表读写（对应 app/db.py 的执行记录部分）。
package db

import (
	"database/sql"
	"fmt"
	"strings"
)

// Run agent_runs 表行（dict(row) 字段名与 Python 版一致）。
type Run struct {
	ID            int64   `json:"id"`
	SessionID     string  `json:"session_id"`
	MessageID     int64   `json:"message_id"`
	AgentName     string  `json:"agent_name"`
	Task          string  `json:"task"`
	Prompt        string  `json:"prompt"`
	Command       string  `json:"command"`
	Cwd           string  `json:"cwd"`
	Status        string  `json:"status"`
	ExitCode      *int64  `json:"exit_code"`
	Output        string  `json:"output"`
	Error         *string `json:"error"`
	CreatedAt     string  `json:"created_at"`
	FinishedAt    *string `json:"finished_at"`
	DurationMs    *int64  `json:"duration_ms"`
	CLISessionID  *string `json:"cli_session_id"`
	SessionReused bool    `json:"session_reused"`
	// SessionRetry/InvalidSessID 失效会话自动兜底台账：该 run 是否属于
	// "旧 session_id 失效 → 全新会话重试"链路，及被丢弃的旧失效 session id。
	SessionRetry  bool    `json:"session_retry"`
	InvalidSessID *string `json:"invalid_session_id"`
	Pid           *int64  `json:"pid"`
	CLIPid        *int64  `json:"cli_pid"`
	CLIPgid       *int64  `json:"cli_pgid"`
	QueueKey      *string `json:"queue_key"`
	LogPath       *string `json:"log_path"`
	ExitPath      *string `json:"exit_path"`
}

const runCols = `id, session_id, message_id, agent_name, task, prompt, command, cwd,
	status, exit_code, output, error, created_at, finished_at, duration_ms,
	cli_session_id, session_reused, session_retry, invalid_session_id,
	pid, cli_pid, cli_pgid, queue_key, log_path, exit_path`

func scanRun(scan func(dest ...any) error) (Run, error) {
	var r Run
	var exitCode, pid, cliPid, cliPgid, duration sql.NullInt64
	var output string
	var errMsg, finished, cliSess, queueKey, logPath, exitPath, invalidSess sql.NullString
	var reused, retry int
	err := scan(&r.ID, &r.SessionID, &r.MessageID, &r.AgentName, &r.Task, &r.Prompt,
		&r.Command, &r.Cwd, &r.Status, &exitCode, &output, &errMsg, &r.CreatedAt,
		&finished, &duration, &cliSess, &reused, &retry, &invalidSess, &pid, &cliPid, &cliPgid,
		&queueKey, &logPath, &exitPath)
	if err != nil {
		return Run{}, err
	}
	r.Output = output
	r.SessionReused = reused != 0
	r.SessionRetry = retry != 0
	setInt := func(dst **int64, v sql.NullInt64) {
		if v.Valid {
			x := v.Int64
			*dst = &x
		}
	}
	setStr := func(dst **string, v sql.NullString) {
		if v.Valid {
			s := v.String
			*dst = &s
		}
	}
	setInt(&r.ExitCode, exitCode)
	setInt(&r.DurationMs, duration)
	setInt(&r.Pid, pid)
	setInt(&r.CLIPid, cliPid)
	setInt(&r.CLIPgid, cliPgid)
	setStr(&r.Error, errMsg)
	setStr(&r.FinishedAt, finished)
	setStr(&r.CLISessionID, cliSess)
	setStr(&r.InvalidSessID, invalidSess)
	setStr(&r.QueueKey, queueKey)
	setStr(&r.LogPath, logPath)
	setStr(&r.ExitPath, exitPath)
	return r, nil
}

// InsertRun 新增执行记录（对应 db.insert_run），返回 run id。
func (d *DB) InsertRun(sessionID string, messageID int64, agentName, task, prompt,
	command, cwd string, cliSessionID *string, sessionReused bool,
	status string, queueKey string) (int64, error) {
	res, err := d.conn.Exec(
		`INSERT INTO agent_runs (session_id, message_id, agent_name, task, prompt,
		 command, cwd, status, cli_session_id, session_reused, created_at, queue_key)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sessionID, messageID, agentName, task, prompt, command, cwd, status,
		cliSessionID, boolInt(sessionReused), Now(), nullIfEmpty(queueKey),
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// GetRun 按 id 取 run。
func (d *DB) GetRun(id int64) (*Run, error) {
	row := d.conn.QueryRow(`SELECT `+runCols+` FROM agent_runs WHERE id = ?`, id)
	r, err := scanRun(row.Scan)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &r, nil
}

// GetRunsByStatus 按状态取 run 列表（启动对账扫描用）。
func (d *DB) GetRunsByStatus(statuses ...string) ([]Run, error) {
	marks := strings.TrimSuffix(strings.Repeat("?,", len(statuses)), ",")
	args := make([]any, len(statuses))
	for i, s := range statuses {
		args[i] = s
	}
	rows, err := d.conn.Query(
		`SELECT `+runCols+` FROM agent_runs WHERE status IN (`+marks+`) ORDER BY id ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectRuns(rows)
}

func collectRuns(rows *sql.Rows) ([]Run, error) {
	var out []Run
	for rows.Next() {
		r, err := scanRun(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// runQueueExpr 旧行兼容：优先 queue_key 列，否则按 cli_session_id/session_id 推导。
const runQueueExpr = `COALESCE(queue_key, CASE WHEN cli_session_id IS NULL THEN 'conversation:' || session_id ELSE 'cli:' || cli_session_id END)`

// RunQueueKey 计算某 run 的队列键（对应 db.run_queue_key）。
func RunQueueKey(r *Run) string {
	if r.QueueKey != nil && *r.QueueKey != "" {
		return *r.QueueKey
	}
	if r.CLISessionID != nil && *r.CLISessionID != "" {
		return "cli:" + *r.CLISessionID
	}
	return "conversation:" + r.SessionID
}

// GetQueueRuns 某队列键下处于指定状态的 run（FIFO，id 升序）。
func (d *DB) GetQueueRuns(queueKey string, statuses ...string) ([]Run, error) {
	marks := strings.TrimSuffix(strings.Repeat("?,", len(statuses)), ",")
	args := []any{queueKey}
	for _, s := range statuses {
		args = append(args, s)
	}
	rows, err := d.conn.Query(
		`SELECT `+runCols+` FROM agent_runs WHERE `+runQueueExpr+`=? AND status IN (`+marks+`) ORDER BY id`,
		args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectRuns(rows)
}

// QueuedRunsByCLISession 某实际 CLI session 的排队 run。
func (d *DB) QueuedRunsByCLISession(cliSessionID string) ([]Run, error) {
	return d.GetQueueRuns("cli:"+cliSessionID, "queued")
}

// RunningRunsByCLISession 某实际 CLI session 的运行/停止中 run。
func (d *DB) RunningRunsByCLISession(cliSessionID string) ([]Run, error) {
	return d.GetQueueRuns("cli:"+cliSessionID, "running", "stopping")
}

// ClaimQueuedRun 同一条 UPDATE 检查 FIFO 队首、执行占用和待认领状态（原子）。
func (d *DB) ClaimQueuedRun(runID int64, queueKey string) (bool, error) {
	res, err := d.conn.Exec(
		`UPDATE agent_runs SET status='running'
		 WHERE id=? AND status='queued' AND `+runQueueExpr+`=?
		 AND id=(SELECT MIN(id) FROM agent_runs WHERE `+runQueueExpr+`=? AND status='queued')
		 AND NOT EXISTS (
		     SELECT 1 FROM agent_runs WHERE `+runQueueExpr+`=? AND status IN ('running','stopping')
		 )`, runID, queueKey, queueKey, queueKey)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// MarkRunStopping 停止处理中（对应 db.mark_run_stopping）。
func (d *DB) MarkRunStopping(runID int64, reason string) error {
	_, err := d.conn.Exec(
		`UPDATE agent_runs SET status='stopping', error=?
		 WHERE id=? AND status IN ('running','queued','stopping')`, reason, runID)
	return err
}

// GetRunsBySession 某调度会话下处于指定状态的 run（用户"停止"清场用）。
func (d *DB) GetRunsBySession(sessionID string, statuses ...string) ([]Run, error) {
	marks := strings.TrimSuffix(strings.Repeat("?,", len(statuses)), ",")
	args := append([]any{sessionID}, strSliceToAny(statuses)...)
	rows, err := d.conn.Query(
		`SELECT `+runCols+` FROM agent_runs WHERE session_id = ? AND status IN (`+marks+`) ORDER BY id ASC`,
		args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectRuns(rows)
}

func strSliceToAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// SetRunSession 登记实际使用的 CLI session id 与是否复用。
func (d *DB) SetRunSession(runID int64, cliSessionID string, reused bool) error {
	_, err := d.conn.Exec(
		`UPDATE agent_runs SET cli_session_id = ?, session_reused = ? WHERE id = ?`,
		nullIfEmpty(cliSessionID), boolInt(reused), runID)
	return err
}

// SetRunSessionRetry 失效会话兜底台账：标记该 run 属于"旧 session_id 失效 →
// 全新会话重试"链路，并记录被丢弃的旧失效 session id（回溯用）。
func (d *DB) SetRunSessionRetry(runID int64, invalidSessionID string) error {
	_, err := d.conn.Exec(
		`UPDATE agent_runs SET session_retry = 1, invalid_session_id = ? WHERE id = ?`,
		nullIfEmpty(invalidSessionID), runID)
	return err
}

// UpdateRunOutput 覆写输出。
func (d *DB) UpdateRunOutput(runID int64, output string) error {
	_, err := d.conn.Exec(`UPDATE agent_runs SET output = ? WHERE id = ?`, output, runID)
	return err
}

// FinishRun 收尾 run（terminated 允许 stopping；幂等：仅 running/queued 可收尾）。
func (d *DB) FinishRun(runID int64, status string, exitCode *int64,
	errMsg *string, durationMs int64, output string) (bool, error) {
	allowed := []string{"running", "queued"}
	if status == "terminated" {
		allowed = append(allowed, "stopping")
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(allowed)), ",")
	args := append([]any{status, exitCode, errMsg, durationMs, output, Now(), runID}, strSliceToAny(allowed)...)
	res, err := d.conn.Exec(
		`UPDATE agent_runs SET status = ?, exit_code = ?, error = ?, duration_ms = ?,
		 output = ?, finished_at = ? WHERE id = ? AND status IN (`+marks+`)`, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// SetRunPaths 记录运行产物路径。
func (d *DB) SetRunPaths(runID int64, logPath, exitPath string) error {
	_, err := d.conn.Exec(
		`UPDATE agent_runs SET log_path = ?, exit_path = ? WHERE id = ?`, logPath, exitPath, runID)
	return err
}

// SetRunPID 记录 hook runner PID。
func (d *DB) SetRunPID(runID int64, pid int64) error {
	_, err := d.conn.Exec(`UPDATE agent_runs SET pid = ? WHERE id = ?`, pid, runID)
	return err
}

// SetRunCLIPid 记录 CLI 子进程真实 pid/pgid。
func (d *DB) SetRunCLIPid(runID int64, cliPid int64, cliPgid *int64) error {
	_, err := d.conn.Exec(
		`UPDATE agent_runs SET cli_pid = ?, cli_pgid = ? WHERE id = ?`, cliPid, cliPgid, runID)
	return err
}

// ResetQueuedCLISession session 关闭时重置排队 run（新建 session 语义）。
func (d *DB) ResetQueuedCLISession(runID int64, queueKey, command string) error {
	_, err := d.conn.Exec(
		`UPDATE agent_runs SET cli_session_id=NULL, session_reused=0,
		 queue_key=?, command=? WHERE id=? AND status='queued'`,
		queueKey, command, runID)
	return err
}

// GetRunsForMessage 某消息关联的全部执行记录。
func (d *DB) GetRunsForMessage(messageID int64) ([]Run, error) {
	rows, err := d.conn.Query(
		`SELECT `+runCols+` FROM agent_runs WHERE message_id = ? ORDER BY id ASC`, messageID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectRuns(rows)
}

// ListRuns 执行记录台账（管理页用：可按状态过滤）。
func (d *DB) ListRuns(status string, limit int) ([]Run, error) {
	q := `SELECT ` + runCols + ` FROM agent_runs`
	var args []any
	if status != "" {
		q += ` WHERE status = ?`
		args = append(args, status)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := d.conn.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectRuns(rows)
}

// CountRunsByStatus 各状态 run 计数（管理页用）。
func (d *DB) CountRunsByStatus() (map[string]int64, error) {
	rows, err := d.conn.Query(`SELECT status, COUNT(*) FROM agent_runs GROUP BY status`)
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

// RunToMap run → map（JSON 出参辅助：与 dict(row) 对齐）。
func RunToMap(r *Run) map[string]any {
	return map[string]any{
		"id": r.ID, "session_id": r.SessionID, "message_id": r.MessageID,
		"agent_name": r.AgentName, "task": r.Task, "prompt": r.Prompt,
		"command": r.Command, "cwd": r.Cwd, "status": r.Status,
		"exit_code": r.ExitCode, "output": r.Output, "error": r.Error,
		"created_at": r.CreatedAt, "finished_at": r.FinishedAt,
		"duration_ms": r.DurationMs, "cli_session_id": r.CLISessionID,
		"session_reused": boolInt(r.SessionReused),
		"session_retry":  boolInt(r.SessionRetry), "invalid_session_id": r.InvalidSessID,
		"pid": r.Pid,
		"cli_pid": r.CLIPid, "cli_pgid": r.CLIPgid, "queue_key": r.QueueKey,
		"log_path": r.LogPath, "exit_path": r.ExitPath,
	}
}

// HasInFlightRunForCLISession 判断指定 (agent, cli_session_id, cwd) 是否仍有在途执行
// （running/queued）。用于 CodeBuddy 预生成 --session-id 尚未落盘 .jsonl 时放行同会话排队。
func (d *DB) HasInFlightRunForCLISession(agentName, cliSessionID, cwd string) (bool, error) {
	var one int
	err := d.conn.QueryRow(
		`SELECT 1 FROM agent_runs
		 WHERE agent_name = ? AND cli_session_id = ? AND cwd = ?
		 AND status IN ('running', 'queued') LIMIT 1`,
		agentName, cliSessionID, cwd,
	).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

var _ = fmt.Sprintf
