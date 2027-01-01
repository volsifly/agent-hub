// Package db SQLite 访问层：schema 与 Python 版（app/db.py）完全一致，可共用同一 DB 文件。
// 灰度期约束：单连接（MaxOpenConns=1）+ busy_timeout + WAL，避免与 Python 版写冲突。
package db

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
	"xiaoman/internal/learning"
)

// Now 与 Python `datetime.now().isoformat(timespec="seconds")` 相同的本地时间格式。
func Now() string { return time.Now().Format("2006-01-02T15:04:05") }

// DB 持有唯一 sql.DB。
type DB struct {
	conn *sql.DB
}

// Open 打开（必要时创建父目录）SQLite 库。
func Open(path string) (*DB, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("创建数据目录失败: %w", err)
		}
	}
	conn, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)")
	if err != nil {
		return nil, err
	}
	// 灰度期单写连接：与 Python 版共存时避免 SQLITE_BUSY
	conn.SetMaxOpenConns(1)
	return &DB{conn: conn}, nil
}

// SQL 返回底层 *sql.DB（供扩展索引模块如 memsearch 复用同一库连接）。
func (d *DB) SQL() *sql.DB { return d.conn }

// Close 关闭连接。
func (d *DB) Close() error { return d.conn.Close() }

// Conn 暴露底层连接（个别跨表事务场景使用）。
func (d *DB) Conn() *sql.DB { return d.conn }

// InitSchema 与 app/db.py init_db 相同的 DDL + 幂等列迁移。
func (d *DB) InitSchema() error {
	script := `
CREATE TABLE IF NOT EXISTS workspaces (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL UNIQUE,
    path TEXT NOT NULL,
    summary TEXT NOT NULL DEFAULT '',
    agents TEXT NOT NULL DEFAULT '',
    last_task TEXT NOT NULL DEFAULT '',
    task_desc TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS workspace_memory_imports (
    name TEXT PRIMARY KEY,
    source_hash TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS messages (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id  TEXT NOT NULL,
    role        TEXT NOT NULL,
    agent_name  TEXT,
    content     TEXT NOT NULL,
    channel     TEXT NOT NULL DEFAULT '',
    created_at  TEXT NOT NULL,
    reply_to_message_id INTEGER
);
CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_id, id);
CREATE TABLE IF NOT EXISTS agent_runs (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id  TEXT NOT NULL,
    message_id  INTEGER NOT NULL,
    agent_name  TEXT NOT NULL,
    task        TEXT NOT NULL,
    prompt      TEXT NOT NULL,
    command     TEXT NOT NULL,
    cwd         TEXT NOT NULL,
    status      TEXT NOT NULL DEFAULT 'running',
    exit_code   INTEGER,
    output      TEXT NOT NULL DEFAULT '',
    error       TEXT,
    created_at  TEXT NOT NULL,
    finished_at TEXT,
    duration_ms INTEGER
);
CREATE INDEX IF NOT EXISTS idx_runs_session ON agent_runs(session_id, id);
CREATE INDEX IF NOT EXISTS idx_runs_message ON agent_runs(message_id);
CREATE TABLE IF NOT EXISTS attachments (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    token       TEXT NOT NULL UNIQUE,
    orig_name   TEXT NOT NULL,
    mime        TEXT NOT NULL DEFAULT 'application/octet-stream',
    size        INTEGER NOT NULL DEFAULT 0,
    local_path  TEXT NOT NULL,
    channel     TEXT NOT NULL DEFAULT '',
    direction   TEXT NOT NULL DEFAULT 'inbound',
    task_id     TEXT,
    message_id  INTEGER,
    created_at  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_attachments_message ON attachments(message_id);
CREATE INDEX IF NOT EXISTS idx_attachments_task ON attachments(task_id);
CREATE TABLE IF NOT EXISTS tasks (
    id               TEXT PRIMARY KEY,
    session_id       TEXT NOT NULL,
    content          TEXT NOT NULL,
    status           TEXT NOT NULL DEFAULT 'pending',
    attempts         INTEGER NOT NULL DEFAULT 0,
    max_attempts     INTEGER NOT NULL DEFAULT 3,
    message_id       INTEGER,
    reply_message_id INTEGER,
    result           TEXT,
    error            TEXT,
    callback_url     TEXT,
    created_at       TEXT NOT NULL,
    updated_at       TEXT NOT NULL,
    started_at       TEXT,
    finished_at      TEXT,
    duration_ms      INTEGER
);
CREATE INDEX IF NOT EXISTS idx_tasks_session ON tasks(session_id, created_at);
CREATE INDEX IF NOT EXISTS idx_tasks_status ON tasks(status);
CREATE TABLE IF NOT EXISTS agent_sessions (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    agent           TEXT NOT NULL,
    session_key     TEXT NOT NULL UNIQUE,
    cli_session_id  TEXT,
    project_path    TEXT NOT NULL DEFAULT '',
    topic           TEXT NOT NULL DEFAULT '',
    status          TEXT NOT NULL DEFAULT 'active',
    last_task_id    TEXT,
    last_message_id INTEGER,
    resume_count    INTEGER NOT NULL DEFAULT 0,
    meta            TEXT NOT NULL DEFAULT '{}',
    created_at      TEXT NOT NULL,
    last_used_at    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_agent_sessions_key ON agent_sessions(session_key, status);
CREATE INDEX IF NOT EXISTS idx_agent_sessions_agent ON agent_sessions(agent, project_path, last_used_at);
CREATE TABLE IF NOT EXISTS quota_snapshots (
    id                 INTEGER PRIMARY KEY AUTOINCREMENT,
    glm_used_pct       REAL,
    glm_tool_pct       REAL,
    codex_primary_pct  REAL,
    codex_weekly_pct   REAL,
    raw                TEXT NOT NULL DEFAULT '{}',
    created_at         TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_quota_snapshots_created ON quota_snapshots(created_at);
CREATE TABLE IF NOT EXISTS event_logs (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    event_name  TEXT NOT NULL,
    event_type  TEXT NOT NULL DEFAULT 'system',
    channel     TEXT NOT NULL DEFAULT 'api',
    source      TEXT NOT NULL DEFAULT '',
    content     TEXT NOT NULL,
    session_id  TEXT NOT NULL DEFAULT 'default',
    metadata    TEXT NOT NULL DEFAULT '{}',
    created_at  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_event_logs_created ON event_logs(created_at);
CREATE TABLE IF NOT EXISTS scheduled_jobs (
    id               INTEGER PRIMARY KEY AUTOINCREMENT,
    name             TEXT NOT NULL UNIQUE,
    kind             TEXT NOT NULL DEFAULT 'command'
                     CHECK(kind IN ('command', 'agent')),
    trigger_type     TEXT NOT NULL DEFAULT 'cron'
                     CHECK(trigger_type IN ('cron', 'interval')),
    cron             TEXT NOT NULL DEFAULT '',
    interval_seconds INTEGER,
    payload          TEXT NOT NULL,
    session_key      TEXT NOT NULL DEFAULT '',
    timeout_seconds  INTEGER NOT NULL DEFAULT 300,
    enabled          INTEGER NOT NULL DEFAULT 1,
    last_run_at      TEXT,
    last_status      TEXT NOT NULL DEFAULT '',
    next_run_at      TEXT,
    created_at       TEXT NOT NULL,
    updated_at       TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_scheduled_jobs_enabled ON scheduled_jobs(enabled, id);
CREATE TABLE IF NOT EXISTS scheduled_job_runs (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    job_id      INTEGER NOT NULL,
    trigger     TEXT NOT NULL DEFAULT 'schedule',
    status      TEXT NOT NULL DEFAULT 'running',
    exit_code   INTEGER,
    stdout      TEXT NOT NULL DEFAULT '',
    stderr      TEXT NOT NULL DEFAULT '',
    duration_ms INTEGER,
    error       TEXT,
    started_at  TEXT NOT NULL,
    finished_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_scheduled_job_runs_job ON scheduled_job_runs(job_id, id);
CREATE TABLE IF NOT EXISTS notebook_topics (
    id        INTEGER PRIMARY KEY AUTOINCREMENT,
    topic_key TEXT NOT NULL UNIQUE,
    title     TEXT NOT NULL DEFAULT '',
    status    TEXT NOT NULL DEFAULT '进行中'
              CHECK(status IN ('进行中', '已完成', '已中断', '已搁置')),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_notebook_topics_updated ON notebook_topics(status, updated_at);
CREATE TABLE IF NOT EXISTS notebook_entries (
    id       INTEGER PRIMARY KEY AUTOINCREMENT,
    topic_id INTEGER NOT NULL,
    ts       TEXT NOT NULL,
    kind     TEXT NOT NULL DEFAULT '备注'
             CHECK(kind IN ('需求', '派发', '进展', '结果', '中断', '恢复', '备注')),
    content  TEXT NOT NULL,
    task_id  TEXT NOT NULL DEFAULT '',
    agent    TEXT NOT NULL DEFAULT '',
    actor    TEXT NOT NULL DEFAULT 'user'
);
CREATE INDEX IF NOT EXISTS idx_notebook_entries_topic ON notebook_entries(topic_id, id);
`
	for _, stmt := range strings.Split(script+learning.Schema, ";") {
		if s := strings.TrimSpace(stmt); s != "" {
			if _, err := d.conn.Exec(s); err != nil {
				return fmt.Errorf("初始化 schema 失败: %w\n语句: %s", err, s)
			}
		}
	}
	return d.migrate()
}

// migrate 幂等列迁移（对应 db._ensure_column）：旧库缺列时补齐。
func (d *DB) migrate() error {
	migrations := [][3]string{
		{"agent_runs", "cli_session_id", "TEXT"},
		{"agent_runs", "session_reused", "INTEGER NOT NULL DEFAULT 0"},
		// session_retry/invalid_session_id：失效会话自动兜底台账——该 run 是否
		// 属于"旧 session_id 失效 → 全新会话重试"链路，以及被丢弃的旧失效 id。
		{"agent_runs", "session_retry", "INTEGER NOT NULL DEFAULT 0"},
		{"agent_runs", "invalid_session_id", "TEXT"},
		{"agent_runs", "pid", "INTEGER"},
		{"agent_runs", "cli_pid", "INTEGER"},
		{"agent_runs", "cli_pgid", "INTEGER"},
		{"agent_runs", "queue_key", "TEXT"},
		{"agent_runs", "log_path", "TEXT"},
		{"agent_runs", "exit_path", "TEXT"},
		{"tasks", "session_key", "TEXT"},
		{"tasks", "channel", "TEXT NOT NULL DEFAULT ''"},
		{"agent_sessions", "source", "TEXT NOT NULL DEFAULT ''"},
		{"messages", "channel", "TEXT NOT NULL DEFAULT ''"},
		{"messages", "reply_to_message_id", "INTEGER"},
		// workspaces.task_desc：任务说明全文入库（旧「目录内 TASK.md 文件 +
		// task_file 列」方案已移除，见 workspaces.UpsertWorkspace 统一写入口）。
		{"workspaces", "task_desc", "TEXT NOT NULL DEFAULT ''"},
		// event_logs.cli_session_id：事件源头自带的 agent 会话 id（codex hook
		// session_id / hook-runner cli_session_id 等），接收时落库可审计、可追踪。
		{"event_logs", "cli_session_id", "TEXT NOT NULL DEFAULT ''"},
	}
	for _, m := range migrations {
		table, column, decl := m[0], m[1], m[2]
		rows, err := d.conn.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
		if err != nil {
			return err
		}
		exists := false
		for rows.Next() {
			var cid int
			var name, ctype string
			var notNull int
			var dflt sql.NullString
			var pk int
			if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
				rows.Close()
				return err
			}
			if name == column {
				exists = true
			}
		}
		rows.Close()
		if !exists {
			if _, err := d.conn.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, decl)); err != nil {
				return fmt.Errorf("迁移 %s.%s 失败: %w", table, column, err)
			}
		}
	}
	return d.dropLegacyTaskFileColumn()
}

// dropLegacyTaskFileColumn 清理上一版遗留的 workspaces.task_file 列
// （任务说明已统一入库 task_desc）。列不存在时跳过；极旧 SQLite 不支持
// DROP COLUMN 时忽略错误——残留列不再被任何代码读写，无害。
func (d *DB) dropLegacyTaskFileColumn() error {
	rows, err := d.conn.Query("PRAGMA table_info(workspaces)")
	if err != nil {
		return err
	}
	defer rows.Close()
	hasTaskFile := false
	for rows.Next() {
		var cid, notNull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return err
		}
		if name == "task_file" {
			hasTaskFile = true
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !hasTaskFile {
		return nil
	}
	_, _ = d.conn.Exec("ALTER TABLE workspaces DROP COLUMN task_file")
	return nil
}
