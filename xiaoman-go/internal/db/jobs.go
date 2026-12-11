// jobs.go scheduled_jobs / scheduled_job_runs 表读写（对应 scheduler.py 的 CRUD 部分）。
package db

import (
	"database/sql"
	"fmt"
	"strings"
)

// ScheduledJob scheduled_jobs 表行。
type ScheduledJob struct {
	ID              int64   `json:"id"`
	Name            string  `json:"name"`
	Kind            string  `json:"kind"`
	TriggerType     string  `json:"trigger_type"`
	Cron            string  `json:"cron"`
	IntervalSeconds *int64  `json:"interval_seconds"`
	Payload         string  `json:"payload"`
	SessionKey      string  `json:"session_key"`
	TimeoutSeconds  int     `json:"timeout_seconds"`
	Enabled         bool    `json:"enabled"`
	LastRunAt       *string `json:"last_run_at"`
	LastStatus      string  `json:"last_status"`
	NextRunAt       *string `json:"next_run_at"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
}

const jobCols = `id, name, kind, trigger_type, cron, interval_seconds, payload,
	session_key, timeout_seconds, enabled, last_run_at, last_status, next_run_at,
	created_at, updated_at`

func scanJob(scan func(dest ...any) error) (ScheduledJob, error) {
	var j ScheduledJob
	var interval sql.NullInt64
	var lastRun, nextRun sql.NullString
	var enabled int
	err := scan(&j.ID, &j.Name, &j.Kind, &j.TriggerType, &j.Cron, &interval, &j.Payload,
		&j.SessionKey, &j.TimeoutSeconds, &enabled, &lastRun, &j.LastStatus, &nextRun,
		&j.CreatedAt, &j.UpdatedAt)
	if err != nil {
		return ScheduledJob{}, err
	}
	j.Enabled = enabled == 1
	if interval.Valid {
		v := interval.Int64
		j.IntervalSeconds = &v
	}
	if lastRun.Valid {
		v := lastRun.String
		j.LastRunAt = &v
	}
	if nextRun.Valid {
		v := nextRun.String
		j.NextRunAt = &v
	}
	return j, nil
}

// InsertScheduledJob 创建定时任务，返回行 id（name 冲突返回错误）。
func (d *DB) InsertScheduledJob(name, kind, triggerType, cron string, intervalSeconds *int64,
	payload, sessionKey string, timeoutSeconds int, nextRunAt string) (int64, error) {
	now := Now()
	res, err := d.conn.Exec(
		`INSERT INTO scheduled_jobs (name, kind, trigger_type, cron, interval_seconds,
		 payload, session_key, timeout_seconds, enabled, next_run_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)`,
		name, kind, triggerType, cron, intervalSeconds, payload, sessionKey,
		timeoutSeconds, nullIfEmpty(nextRunAt), now, now,
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// GetJob 按 id 取任务。
func (d *DB) GetJob(id int64) (*ScheduledJob, error) {
	row := d.conn.QueryRow(`SELECT `+jobCols+` FROM scheduled_jobs WHERE id = ?`, id)
	j, err := scanJob(row.Scan)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &j, nil
}

// FindJobByName 按名称取任务。
func (d *DB) FindJobByName(name string) (*ScheduledJob, error) {
	row := d.conn.QueryRow(`SELECT `+jobCols+` FROM scheduled_jobs WHERE name = ?`, name)
	j, err := scanJob(row.Scan)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &j, nil
}

// ListJobs 全部任务（id 升序；onlyEnabled=true 只看启用的）。
func (d *DB) ListJobs(onlyEnabled bool) ([]ScheduledJob, error) {
	q := `SELECT ` + jobCols + ` FROM scheduled_jobs`
	if onlyEnabled {
		q += ` WHERE enabled = 1`
	}
	q += ` ORDER BY id ASC`
	rows, err := d.conn.Query(q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScheduledJob
	for rows.Next() {
		j, err := scanJob(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// UpdateJobFields 按字段更新任务行（调用方负责校验与 next_run_at 重算）。
func (d *DB) UpdateJobFields(id int64, sets []string, args []any) error {
	return d.updateJobFields(id, sets, args, false)
}

// UpdateAgentJobFields 在写入时再次校验任务类型。
func (d *DB) UpdateAgentJobFields(id int64, sets []string, args []any) error {
	return d.updateJobFields(id, sets, args, true)
}

func (d *DB) updateJobFields(id int64, sets []string, args []any, agentOnly bool) error {
	sets = append(sets, "updated_at = ?")
	args = append(args, Now(), id)
	query := `UPDATE scheduled_jobs SET ` + strings.Join(sets, ", ") + ` WHERE id = ?`
	if agentOnly {
		query += ` AND kind = 'agent'`
	}
	result, err := d.conn.Exec(query, args...)
	if err != nil || !agentOnly {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return fmt.Errorf("定时任务 %d 不存在或不是 agent 类型", id)
	}
	return err
}

// DeleteJob 删除任务与执行历史。
func (d *DB) DeleteJob(id int64) error {
	if _, err := d.conn.Exec(`DELETE FROM scheduled_jobs WHERE id = ?`, id); err != nil {
		return err
	}
	_, err := d.conn.Exec(`DELETE FROM scheduled_job_runs WHERE job_id = ?`, id)
	return err
}

// ScheduledJobRun scheduled_job_runs 表行。
type ScheduledJobRun struct {
	ID         int64   `json:"id"`
	JobID      int64   `json:"job_id"`
	Trigger    string  `json:"trigger"`
	Status     string  `json:"status"`
	ExitCode   *int64  `json:"exit_code"`
	Stdout     string  `json:"stdout"`
	Stderr     string  `json:"stderr"`
	DurationMs *int64  `json:"duration_ms"`
	Error      *string `json:"error"`
	StartedAt  string  `json:"started_at"`
	FinishedAt *string `json:"finished_at"`
}

// InsertJobRun 新增一条执行记录（status=running），返回 run id。
func (d *DB) InsertJobRun(jobID int64, trigger string) (int64, error) {
	res, err := d.conn.Exec(
		`INSERT INTO scheduled_job_runs (job_id, trigger, status, started_at)
		 VALUES (?, ?, 'running', ?)`, jobID, trigger, Now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// FinishJobRun 收尾执行记录（stdout/stderr 截断由调用方完成）。
func (d *DB) FinishJobRun(runID int64, status string, exitCode *int64,
	stdout, stderr string, durationMs int64, errMsg *string) error {
	_, err := d.conn.Exec(
		`UPDATE scheduled_job_runs SET status = ?, exit_code = ?, stdout = ?,
		 stderr = ?, duration_ms = ?, error = ?, finished_at = ? WHERE id = ?`,
		status, exitCode, stdout, stderr, durationMs, errMsg, Now(), runID)
	return err
}

// ListJobRuns 某任务的执行历史（新→旧）。
func (d *DB) ListJobRuns(jobID int64, limit int) ([]ScheduledJobRun, error) {
	rows, err := d.conn.Query(
		`SELECT id, job_id, trigger, status, exit_code, stdout, stderr,
		 duration_ms, error, started_at, finished_at
		 FROM scheduled_job_runs WHERE job_id = ? ORDER BY id DESC LIMIT ?`,
		jobID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ScheduledJobRun
	for rows.Next() {
		var r ScheduledJobRun
		var exitCode, duration sql.NullInt64
		var errMsg, finished sql.NullString
		if err := rows.Scan(&r.ID, &r.JobID, &r.Trigger, &r.Status, &exitCode, &r.Stdout,
			&r.Stderr, &duration, &errMsg, &r.StartedAt, &finished); err != nil {
			return nil, err
		}
		if exitCode.Valid {
			v := exitCode.Int64
			r.ExitCode = &v
		}
		if duration.Valid {
			v := duration.Int64
			r.DurationMs = &v
		}
		if errMsg.Valid {
			v := errMsg.String
			r.Error = &v
		}
		if finished.Valid {
			v := finished.String
			r.FinishedAt = &v
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
