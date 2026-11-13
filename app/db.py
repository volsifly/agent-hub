# -*- coding: utf-8 -*-
"""SQLite 存储层：messages（对话记录）与 agent_runs（执行记录）。

设计要点：所有上下文以 DB 为唯一事实源——调度 agent 每次请求新建实例，
不保留任何跨请求内存状态，历史一律通过 get_recent_messages() 从这里取。
"""
import sqlite3
from datetime import datetime, timedelta

from . import config


def _now() -> str:
    return datetime.now().isoformat(timespec="seconds")


def _connect() -> sqlite3.Connection:
    conn = sqlite3.connect(config.DB_PATH, timeout=10)
    conn.row_factory = sqlite3.Row
    conn.execute("PRAGMA journal_mode=WAL")
    conn.execute("PRAGMA foreign_keys=ON")
    return conn


def init_db() -> None:
    config.DB_PATH.parent.mkdir(parents=True, exist_ok=True)
    with _connect() as conn:
        conn.executescript(
            """
            CREATE TABLE IF NOT EXISTS workspaces (
                id INTEGER PRIMARY KEY AUTOINCREMENT,
                name TEXT NOT NULL UNIQUE,
                path TEXT NOT NULL,
                summary TEXT NOT NULL DEFAULT '',
                agents TEXT NOT NULL DEFAULT '',
                last_task TEXT NOT NULL DEFAULT '',
                updated_at TEXT NOT NULL
            );
            CREATE TABLE IF NOT EXISTS workspace_memory_imports (
                name TEXT PRIMARY KEY,
                source_hash TEXT NOT NULL
            );

            CREATE TABLE IF NOT EXISTS messages (
                id          INTEGER PRIMARY KEY AUTOINCREMENT,
                session_id  TEXT NOT NULL,
                role        TEXT NOT NULL,            -- user | assistant
                agent_name  TEXT,                     -- assistant 消息的产出方（dispatcher / codex / ...）
                content     TEXT NOT NULL,
                channel     TEXT NOT NULL DEFAULT '', -- 消息来源渠道（web | dingtalk | wechat | api…，空=旧数据/未知）
                created_at  TEXT NOT NULL
            );
            CREATE INDEX IF NOT EXISTS idx_messages_session
                ON messages(session_id, id);

            CREATE TABLE IF NOT EXISTS agent_runs (
                id          INTEGER PRIMARY KEY AUTOINCREMENT,
                session_id  TEXT NOT NULL,
                message_id  INTEGER NOT NULL,         -- 触发本次执行的 messages.id
                agent_name  TEXT NOT NULL,
                task        TEXT NOT NULL,            -- 派发的任务描述
                prompt      TEXT NOT NULL,            -- 实际发给 CLI 的完整输入（含上下文）
                command     TEXT NOT NULL,            -- 实际执行的命令行
                cwd         TEXT NOT NULL,            -- CLI 工作目录
                status      TEXT NOT NULL DEFAULT 'running',  -- running|done|failed|timeout
                exit_code   INTEGER,
                output      TEXT NOT NULL DEFAULT '',
                error       TEXT,
                created_at  TEXT NOT NULL,
                finished_at TEXT,
                duration_ms INTEGER
            );
            CREATE INDEX IF NOT EXISTS idx_runs_session
                ON agent_runs(session_id, id);
            CREATE INDEX IF NOT EXISTS idx_runs_message
                ON agent_runs(message_id);

            CREATE TABLE IF NOT EXISTS attachments (
                id          INTEGER PRIMARY KEY AUTOINCREMENT,
                token       TEXT NOT NULL UNIQUE,     -- 对外可见的下载凭据（/files/<token>）
                orig_name   TEXT NOT NULL,            -- 清洗后的原始文件名
                mime        TEXT NOT NULL DEFAULT 'application/octet-stream',
                size        INTEGER NOT NULL DEFAULT 0,
                local_path  TEXT NOT NULL,            -- 本机绝对路径（已清洗，防穿越）
                channel     TEXT NOT NULL DEFAULT '', -- web | dingtalk | api
                direction   TEXT NOT NULL DEFAULT 'inbound',  -- inbound | outbound
                task_id     TEXT,                     -- 所属任务（输入侧关联）
                message_id  INTEGER,                  -- 关联消息（落库后回填）
                created_at  TEXT NOT NULL
            );
            CREATE INDEX IF NOT EXISTS idx_attachments_message
                ON attachments(message_id);
            CREATE INDEX IF NOT EXISTS idx_attachments_task
                ON attachments(task_id);

            CREATE TABLE IF NOT EXISTS tasks (
                id              TEXT PRIMARY KEY,             -- uuid4 hex
                session_id      TEXT NOT NULL,
                content         TEXT NOT NULL,                -- 用户原始输入
                status          TEXT NOT NULL DEFAULT 'pending',
                                -- pending|running|retrying|done|failed|cancelled
                attempts        INTEGER NOT NULL DEFAULT 0,
                max_attempts    INTEGER NOT NULL DEFAULT 3,
                message_id      INTEGER,                      -- 本次任务的用户消息 id
                reply_message_id INTEGER,                     -- 助手回复消息 id
                result          TEXT,                         -- 最终回复文本
                error           TEXT,
                callback_url    TEXT,
                created_at      TEXT NOT NULL,
                updated_at      TEXT NOT NULL,
                started_at      TEXT,
                finished_at     TEXT,
                duration_ms     INTEGER
            );
            CREATE INDEX IF NOT EXISTS idx_tasks_session
                ON tasks(session_id, created_at);
            CREATE INDEX IF NOT EXISTS idx_tasks_status
                ON tasks(status);

            CREATE TABLE IF NOT EXISTS agent_sessions (
                id              INTEGER PRIMARY KEY AUTOINCREMENT,
                agent           TEXT NOT NULL,              -- codex | claude | codebuddy | ...
                session_key     TEXT NOT NULL UNIQUE,       -- agent + 规范化路径 + 归一化主题（或显式命名 key）
                cli_session_id  TEXT,                       -- CLI 侧 session 标识（resume 用）
                project_path    TEXT NOT NULL DEFAULT '',   -- 规范化后的项目/工作目录
                topic           TEXT NOT NULL DEFAULT '',   -- 归一化任务主题
                status          TEXT NOT NULL DEFAULT 'active',  -- active | closed
                last_task_id    TEXT,                       -- 最近一次任务 id（tasks.id）
                last_message_id INTEGER,                    -- 最近一次触发的消息 id
                resume_count    INTEGER NOT NULL DEFAULT 0, -- 复用次数
                meta            TEXT NOT NULL DEFAULT '{}', -- JSON：降级原因等
                created_at      TEXT NOT NULL,
                last_used_at    TEXT NOT NULL
            );
            CREATE INDEX IF NOT EXISTS idx_agent_sessions_key
                ON agent_sessions(session_key, status);
            CREATE INDEX IF NOT EXISTS idx_agent_sessions_agent
                ON agent_sessions(agent, project_path, last_used_at);

            CREATE TABLE IF NOT EXISTS quota_snapshots (
                id              INTEGER PRIMARY KEY AUTOINCREMENT,
                glm_used_pct    REAL,                  -- GLM 5h 窗口已用 %
                glm_tool_pct    REAL,                  -- GLM 工具调用用量 %
                codex_primary_pct REAL,                -- Codex 5h 主窗口已用 %
                codex_weekly_pct  REAL,                -- Codex 周窗口已用 %
                raw             TEXT NOT NULL DEFAULT '{}',  -- 完整快照 JSON（含重置时间等）
                created_at      TEXT NOT NULL          -- ISO 时间（本地），清理按此判断
            );
            CREATE INDEX IF NOT EXISTS idx_quota_snapshots_created
                ON quota_snapshots(created_at);

            CREATE TABLE IF NOT EXISTS event_logs (
                id          INTEGER PRIMARY KEY AUTOINCREMENT,
                event_name  TEXT NOT NULL,              -- 调用方给的事件名字
                event_type  TEXT NOT NULL DEFAULT 'system',  -- 内部事件类型（默认 system）
                channel     TEXT NOT NULL DEFAULT 'api',     -- 推送来源渠道（web/dingtalk/email/api…）
                source      TEXT NOT NULL DEFAULT '',   -- 可选：更细的来源标识
                content     TEXT NOT NULL,
                session_id  TEXT NOT NULL DEFAULT 'default',
                metadata    TEXT NOT NULL DEFAULT '{}', -- JSON：payload/metadata 等扩展字段
                created_at  TEXT NOT NULL               -- 调用方 timestamp 或服务端接收时间
            );
            CREATE INDEX IF NOT EXISTS idx_event_logs_created
                ON event_logs(created_at);

            CREATE TABLE IF NOT EXISTS scheduled_jobs (
                id              INTEGER PRIMARY KEY AUTOINCREMENT,
                name            TEXT NOT NULL UNIQUE,       -- 任务名（唯一，便于人读）
                kind            TEXT NOT NULL DEFAULT 'command'
                                CHECK(kind IN ('command', 'agent')),   -- command=shell | agent=呼叫调度员
                trigger_type    TEXT NOT NULL DEFAULT 'cron'
                                CHECK(trigger_type IN ('cron', 'interval')),
                cron            TEXT NOT NULL DEFAULT '',   -- 标准 5 段 cron 表达式（trigger_type=cron 时）
                interval_seconds INTEGER,                   -- 固定间隔秒数（trigger_type=interval 时）
                payload         TEXT NOT NULL,              -- command: shell 命令；agent: 注入调度员的 prompt
                session_key     TEXT NOT NULL DEFAULT '',   -- agent 可选：CLI session 复用 key
                timeout_seconds INTEGER NOT NULL DEFAULT 300,  -- command 单次执行超时（秒）
                enabled         INTEGER NOT NULL DEFAULT 1,
                last_run_at     TEXT,                       -- 上次触发时间（ISO 本地）
                last_status     TEXT NOT NULL DEFAULT '',   -- 上次结果：ok|failed|timeout|dispatched
                next_run_at     TEXT,                       -- 下次触发时间（展示用，重启后重算）
                created_at      TEXT NOT NULL,
                updated_at      TEXT NOT NULL
            );
            CREATE INDEX IF NOT EXISTS idx_scheduled_jobs_enabled
                ON scheduled_jobs(enabled, id);

            CREATE TABLE IF NOT EXISTS scheduled_job_runs (
                id          INTEGER PRIMARY KEY AUTOINCREMENT,
                job_id      INTEGER NOT NULL,
                trigger     TEXT NOT NULL DEFAULT 'schedule',  -- schedule=按周期 | manual=手动立即执行
                status      TEXT NOT NULL DEFAULT 'running',  -- running|ok|failed|timeout|dispatched
                exit_code   INTEGER,                          -- command 的退出码（agent 类为空）
                stdout      TEXT NOT NULL DEFAULT '',         -- command 输出（agent 类为注入说明）
                stderr      TEXT NOT NULL DEFAULT '',
                duration_ms INTEGER,
                error       TEXT,
                started_at  TEXT NOT NULL,
                finished_at TEXT
            );
            CREATE INDEX IF NOT EXISTS idx_scheduled_job_runs_job
                ON scheduled_job_runs(job_id, id);
            """
        )
        # 幂等列迁移：旧库缺列时补齐（不影响既有数据与启动）
        _ensure_column(conn, "agent_runs", "cli_session_id", "TEXT")
        _ensure_column(conn, "agent_runs", "session_reused", "INTEGER NOT NULL DEFAULT 0")
        _ensure_column(conn, "agent_runs", "pid", "INTEGER")
        # CLI 子进程真实身份（runner spawn CLI 后由 runner 落库；pid 仍是 runner 的），
        # 停止/对账可据此直接定位 CLI 自己的进程组（pgid == cli_pid）
        _ensure_column(conn, "agent_runs", "cli_pid", "INTEGER")
        _ensure_column(conn, "agent_runs", "cli_pgid", "INTEGER")
        _ensure_column(conn, "agent_runs", "queue_key", "TEXT")
        # 派发解耦：独立会话运行的输出/退出码文件路径（hook 回调与对账扫描使用）
        _ensure_column(conn, "agent_runs", "log_path", "TEXT")
        _ensure_column(conn, "agent_runs", "exit_path", "TEXT")
        _ensure_column(conn, "tasks", "session_key", "TEXT")
        # 入站渠道标识（web | dingtalk | wechat | api…）：随任务透传到 pipeline，
        # 让 user/assistant 消息都带上来源，出站按渠道过滤（共享会话下不串台）
        _ensure_column(conn, "tasks", "channel", "TEXT NOT NULL DEFAULT ''")
        # 会话来源：''=调度派发产生；'profile_scan'=摸底扫描到的本机历史 session（只读清单）
        _ensure_column(conn, "agent_sessions", "source",
                       "TEXT NOT NULL DEFAULT ''")
        # 消息来源渠道（web | dingtalk | wechat | api…）：旧库无此列，回填空值
        _ensure_column(conn, "messages", "channel",
                       "TEXT NOT NULL DEFAULT ''")


def _ensure_column(conn: sqlite3.Connection, table: str, column: str, decl: str) -> None:
    cols = {row[1] for row in conn.execute(f"PRAGMA table_info({table})")}
    if column not in cols:
        conn.execute(f"ALTER TABLE {table} ADD COLUMN {column} {decl}")


def insert_message(session_id: str, role: str, agent_name: str | None, content: str,
                   channel: str = "") -> int:
    with _connect() as conn:
        cur = conn.execute(
            "INSERT INTO messages (session_id, role, agent_name, content, channel, created_at) "
            "VALUES (?, ?, ?, ?, ?, ?)",
            (session_id, role, agent_name, content, channel, _now()),
        )
        return cur.lastrowid


def channel_of_session(session_id: str) -> str:
    """从 session_id 前缀派生渠道（dingtalk:* / wechat:* / 其他视为 web）。

    ⚠️ 仅作**兜底**：共享会话（SHARED_SESSION_ID）下所有渠道的 session_id 相同，
    无法再靠前缀区分来源。入站渠道必须由适配层显式传入（create_task(channel=…)
    → tasks.channel → pipeline → messages.channel），本函数只在旧调用无显式值时用。
    """
    prefix = session_id.split(":", 1)[0]
    if prefix in ("dingtalk", "wechat", "email"):
        return prefix
    return "web"


def insert_attachment(*, token: str, orig_name: str, mime: str, size: int,
                      local_path: str, channel: str = "", direction: str = "inbound",
                      task_id: str | None = None, message_id: int | None = None) -> int:
    with _connect() as conn:
        cur = conn.execute(
            "INSERT INTO attachments (token, orig_name, mime, size, local_path, "
            "channel, direction, task_id, message_id, created_at) "
            "VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
            (token, orig_name, mime, size, local_path, channel, direction,
             task_id, message_id, _now()),
        )
        return cur.lastrowid


def bind_attachments_to_task(tokens: list[str], task_id: str) -> None:
    """输入侧：上传后先建附件行，任务创建时绑定 task_id（重启后仍可关联）。"""
    if not tokens:
        return
    with _connect() as conn:
        conn.executemany(
            "UPDATE attachments SET task_id = ? WHERE token = ? AND task_id IS NULL",
            [(task_id, t) for t in tokens],
        )


def bind_attachments_to_message(task_id: str | None, message_id: int,
                                tokens: list[str] | None = None) -> None:
    """消息落库后把附件回填 message_id（按 task_id 或显式 tokens）。"""
    with _connect() as conn:
        if tokens:
            conn.executemany(
                "UPDATE attachments SET message_id = ? WHERE token = ? "
                "AND message_id IS NULL",
                [(message_id, t) for t in tokens],
            )
        elif task_id:
            conn.execute(
                "UPDATE attachments SET message_id = ? WHERE task_id = ? "
                "AND message_id IS NULL", (message_id, task_id),
            )


def attachments_for_message(message_id: int) -> list[dict]:
    with _connect() as conn:
        rows = conn.execute(
            "SELECT token, orig_name, mime, size, local_path, channel, direction, "
            "task_id, message_id FROM attachments WHERE message_id = ? ORDER BY id",
            (message_id,),
        ).fetchall()
        return [dict(r) for r in rows]


def get_attachment_by_token(token: str) -> dict | None:
    with _connect() as conn:
        row = conn.execute(
            "SELECT token, orig_name, mime, size, local_path, channel, direction, "
            "task_id, message_id FROM attachments WHERE token = ?", (token,),
        ).fetchone()
        return dict(row) if row else None


def attachments_for_task(task_id: str) -> list[dict]:
    with _connect() as conn:
        rows = conn.execute(
            "SELECT token, orig_name, mime, size, local_path, channel, direction, "
            "task_id, message_id FROM attachments WHERE task_id = ? ORDER BY id",
            (task_id,),
        ).fetchall()
        return [dict(r) for r in rows]


def get_recent_messages(session_id: str, limit: int, before_id: int | None = None) -> list[dict]:
    """取某会话最近 limit 条消息，按时间升序返回（旧→新）。"""
    where, params = "session_id = ?", [session_id]
    if before_id is not None:
        where += " AND id < ?"
        params.append(before_id)
    with _connect() as conn:
        rows = conn.execute(
            f"SELECT * FROM messages WHERE {where} ORDER BY id DESC LIMIT ?",
            (*params, limit),
        ).fetchall()
        return [dict(r) for r in reversed(rows)]


def insert_run(session_id: str, message_id: int | None, agent_name: str, task: str,
               prompt: str, command: str, cwd: str,
               cli_session_id: str | None = None,
               session_reused: bool = False,
               status: str = "running", queue_key: str | None = None) -> int:
    # 系统事件可以没有关联的用户消息，0 保留为无关联，不生成聊天记录。
    with _connect() as conn:
        cur = conn.execute(
            "INSERT INTO agent_runs (session_id, message_id, agent_name, task, prompt, "
            "command, cwd, status, cli_session_id, session_reused, created_at, queue_key) "
            "VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
            (session_id, message_id or 0, agent_name, task, prompt, command, cwd, status,
             cli_session_id, 1 if session_reused else 0, _now(), queue_key),
        )
        return cur.lastrowid


def update_run_status(run_id: int, status: str) -> None:
    """状态迁移（queued → running；停止置 canceled 等排队机使用）。"""
    with _connect() as conn:
        conn.execute("UPDATE agent_runs SET status = ? WHERE id = ?", (status, run_id))


def set_run_pid(run_id: int, pid: int) -> None:
    """记录 hook runner 的 PID（detached spawner fork 出的执行器进程）。"""
    with _connect() as conn:
        conn.execute("UPDATE agent_runs SET pid = ? WHERE id = ?", (pid, run_id))


def set_run_cli_pid(run_id: int, cli_pid: int, cli_pgid: int | None = None) -> None:
    """记录 CLI 子进程真实 pid/pgid（runner spawn CLI 后落库，幂等可重复写）。

    CLI 以 process_group=0 运行：pgid == cli_pid，与其所属会话（runner 的 sid）
    内其他组隔离；中断时按 cli_pgid 发信号才能覆盖 CLI 及其派生子进程。
    """
    with _connect() as conn:
        conn.execute("UPDATE agent_runs SET cli_pid = ?, cli_pgid = ? WHERE id = ?",
                     (cli_pid, cli_pgid, run_id))


def set_run_paths(run_id: int, log_path: str, exit_path: str) -> None:
    """记录独立会话运行的输出日志 / 退出码文件路径（hook 回调与对账扫描使用）。"""
    with _connect() as conn:
        conn.execute("UPDATE agent_runs SET log_path = ?, exit_path = ? WHERE id = ?",
                     (log_path, exit_path, run_id))


def get_run(run_id: int) -> dict | None:
    with _connect() as conn:
        row = conn.execute("SELECT * FROM agent_runs WHERE id = ?", (run_id,)).fetchone()
        return dict(row) if row else None


def get_runs_by_status(*statuses: str) -> list[dict]:
    """按状态取 run 列表（启动对账扫描 running/queued 残留时使用）。"""
    placeholders = ",".join("?" for _ in statuses)
    with _connect() as conn:
        rows = conn.execute(
            f"SELECT * FROM agent_runs WHERE status IN ({placeholders}) ORDER BY id ASC",
            statuses,
        ).fetchall()
        return [dict(r) for r in rows]


# 旧行在读取时兼容，新的 run 会保留派发时选定的队列键。
_RUN_QUEUE = "COALESCE(queue_key, CASE WHEN cli_session_id IS NULL THEN 'conversation:' || session_id ELSE 'cli:' || cli_session_id END)"


def run_queue_key(row: dict) -> str:
    if row.get("queue_key"):
        return row["queue_key"]
    if row.get("cli_session_id"):
        return f"cli:{row['cli_session_id']}"
    return f"conversation:{row['session_id']}"


def get_queue_runs(queue_key: str, *statuses: str) -> list[dict]:
    marks = ",".join("?" for _ in statuses)
    with _connect() as conn:
        return [dict(row) for row in conn.execute(
            f"SELECT * FROM agent_runs WHERE {_RUN_QUEUE}=? AND status IN ({marks}) ORDER BY id",
            (queue_key, *statuses),
        )]


def get_queued_runs_by_cli_session(cli_session_id: str) -> list[dict]:
    return get_queue_runs(f"cli:{cli_session_id}", "queued")


def get_running_runs_by_cli_session(cli_session_id: str) -> list[dict]:
    return get_queue_runs(f"cli:{cli_session_id}", "running", "stopping")


def claim_queued_run(run_id: int, queue_key: str) -> bool:
    """同一条 UPDATE 检查 FIFO 队首、执行占用和待认领状态。"""
    with _connect() as conn:
        result = conn.execute(
            f"""UPDATE agent_runs SET status='running'
                WHERE id=? AND status='queued' AND {_RUN_QUEUE}=?
                AND id=(SELECT MIN(id) FROM agent_runs WHERE {_RUN_QUEUE}=? AND status='queued')
                AND NOT EXISTS (
                    SELECT 1 FROM agent_runs WHERE {_RUN_QUEUE}=? AND status IN ('running','stopping')
                )""", (run_id, queue_key, queue_key, queue_key),
        )
        return result.rowcount == 1


def mark_run_stopping(run_id: int, reason: str) -> None:
    with _connect() as conn:
        conn.execute("UPDATE agent_runs SET status='stopping', error=? "
                     "WHERE id=? AND status IN ('running','queued','stopping')", (reason, run_id))


def get_runs_by_session(session_id: str,
                        statuses: tuple[str, ...] = ("running", "queued")) -> list[dict]:
    """某调度会话（session_id）下处于指定状态的 run——用户"停止"时全量清场用。"""
    with _connect() as conn:
        placeholders = ",".join("?" for _ in statuses)
        rows = conn.execute(
            f"SELECT * FROM agent_runs WHERE session_id = ? "
            f"AND status IN ({placeholders}) ORDER BY id ASC",
            (session_id, *statuses),
        ).fetchall()
        return [dict(r) for r in rows]


def set_run_session(run_id: int, cli_session_id: str | None, reused: bool) -> None:
    """回填实际使用的 CLI session id 与是否复用（session id 可能是运行后解析出的）。"""
    with _connect() as conn:
        conn.execute(
            "UPDATE agent_runs SET cli_session_id = ?, session_reused = ? WHERE id = ?",
            (cli_session_id, 1 if reused else 0, run_id),
        )


def update_run_output(run_id: int, output: str) -> None:
    """流式回调：把累计输出刷进 DB（调用方自行节流）。"""
    with _connect() as conn:
        conn.execute("UPDATE agent_runs SET output = ? WHERE id = ?", (output, run_id))


def finish_run(run_id: int, status: str, exit_code: int | None,
               error: str | None, duration_ms: int, output: str) -> bool:
    allowed = ("running", "queued", "stopping") if status == "terminated" else ("running", "queued")
    marks = ",".join("?" for _ in allowed)
    with _connect() as conn:
        result = conn.execute(
            "UPDATE agent_runs SET status = ?, exit_code = ?, error = ?, "
            f"duration_ms = ?, output = ?, finished_at = ? WHERE id = ? AND status IN ({marks})",
            (status, exit_code, error, duration_ms, output, _now(), run_id, *allowed),
        )
        return result.rowcount == 1


def get_runs_for_message(message_id: int) -> list[dict]:
    with _connect() as conn:
        rows = conn.execute(
            "SELECT * FROM agent_runs WHERE message_id = ? ORDER BY id ASC",
            (message_id,),
        ).fetchall()
        return [dict(r) for r in rows]


def get_messages_after(after_id: int, session_id: str, limit: int = 50,
                       channel: str | None = None) -> list[dict]:
    """增量拉取：某 session 中 id > after_id 的消息（前端轮询新消息用）。

    channel 非空时只返回该渠道的消息 —— 共享会话下供各渠道出站轮询使用，
    避免把 web 的回复推到钉钉、把钉钉的回复推到微信。前端查询不传 channel，
    因此能看到所有渠道的共享对话。
    """
    with _connect() as conn:
        if channel:
            rows = conn.execute(
                "SELECT * FROM messages WHERE session_id = ? AND id > ? "
                "AND channel = ? ORDER BY id ASC LIMIT ?",
                (session_id, after_id, channel, limit),
            ).fetchall()
        else:
            rows = conn.execute(
                "SELECT * FROM messages WHERE session_id = ? AND id > ? "
                "ORDER BY id ASC LIMIT ?",
                (session_id, after_id, limit),
            ).fetchall()
        messages = [dict(r) for r in rows]
        for m in messages:
            m["runs"] = get_runs_for_message(m["id"])
        return messages


def get_prev_user_message(session_id: str, before_id: int,
                          channel: str | None = None) -> dict | None:
    """某条 assistant 回复之前最近的**同渠道**用户消息（钉钉引用回复用）。

    共享会话下必须按 channel 过滤，否则会引用到别的渠道的用户消息。
    返回该用户消息 dict；若其前面不是用户消息（如完成钩子/系统事件产出）
    返回 None——调用方据此"宁可少加不要错加"。
    """
    with _connect() as conn:
        if channel:
            # 先取「同渠道、该回复之前」最近的一条消息；只有它恰好是 user 才引用
            row = conn.execute(
                "SELECT * FROM messages WHERE session_id = ? AND id < ? "
                "AND channel = ? ORDER BY id DESC LIMIT 1",
                (session_id, before_id, channel),
            ).fetchone()
        else:
            row = conn.execute(
                "SELECT * FROM messages WHERE session_id = ? AND id < ? "
                "ORDER BY id DESC LIMIT 1",
                (session_id, before_id),
            ).fetchone()
        if not row or row["role"] != "user":
            return None
        return dict(row)


def get_max_message_id(session_id: str | None = None) -> int:
    """当前最大消息 id（全局或某 session 内），作增量轮询起始水位。"""
    with _connect() as conn:
        if session_id is None:
            row = conn.execute("SELECT COALESCE(MAX(id), 0) AS m FROM messages").fetchone()
        else:
            row = conn.execute(
                "SELECT COALESCE(MAX(id), 0) AS m FROM messages WHERE session_id = ?",
                (session_id,),
            ).fetchone()
        return int(row["m"])


def get_history(session_id: str, limit: int = 100) -> list[dict]:
    """页面历史：消息 + 每条消息关联的执行记录。"""
    messages = get_recent_messages(session_id, limit)
    return _with_runs(messages)


def get_history_page(session_id: str, limit: int, before_id: int | None) -> tuple[list[dict], bool]:
    messages = get_recent_messages(session_id, limit + 1, before_id)
    has_more = len(messages) > limit
    return _with_runs(messages[-limit:]), has_more


def _with_runs(messages: list[dict]) -> list[dict]:
    for m in messages:
        m["runs"] = get_runs_for_message(m["id"])
    return messages


# ---------- 异步任务队列（tasks 表） ----------

def insert_task(task_id: str, session_id: str, content: str,
                max_attempts: int, callback_url: str | None,
                session_key: str | None = None, channel: str = "") -> None:
    now = _now()
    with _connect() as conn:
        conn.execute(
            "INSERT INTO tasks (id, session_id, content, status, attempts, max_attempts, "
            "callback_url, session_key, channel, created_at, updated_at) "
            "VALUES (?, ?, ?, 'pending', 0, ?, ?, ?, ?, ?, ?)",
            (task_id, session_id, content, max_attempts, callback_url,
             session_key, channel, now, now),
        )


def get_task(task_id: str) -> dict | None:
    with _connect() as conn:
        row = conn.execute("SELECT * FROM tasks WHERE id = ?", (task_id,)).fetchone()
        return dict(row) if row else None


def list_tasks(session_id: str | None = None, limit: int = 50,
               offset: int = 0, status: str | None = None) -> list[dict]:
    """任务台账（管理页用：支持按状态过滤；参数均可选，向后兼容）。"""
    conds, params = [], []
    if session_id:
        conds.append("session_id = ?")
        params.append(session_id)
    if status:
        conds.append("status = ?")
        params.append(status)
    where = f"WHERE {' AND '.join(conds)}" if conds else ""
    params += [limit, offset]
    with _connect() as conn:
        rows = conn.execute(
            f"SELECT * FROM tasks {where} "
            "ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?",
            params,
        ).fetchall()
        return [dict(r) for r in rows]


def count_tasks_by_status() -> dict:
    with _connect() as conn:
        return {r["status"]: r["n"] for r in conn.execute(
            "SELECT status, COUNT(*) AS n FROM tasks GROUP BY status")}


def list_runs(status: str | None = None, limit: int = 50, offset: int = 0,
              task_id: str | None = None) -> list[dict]:
    """CLI 执行记录（管理页用）：按时间倒序；可按状态过滤。

    task_id 关联：agent_runs 没有直接 task_id 列，通过 tasks.message_id 关联，
    这里可选传 task_id → 先查该任务的 message_id 再过滤。
    """
    conds, params = [], []
    if status:
        conds.append("r.status = ?")
        params.append(status)
    if task_id:
        conds.append("r.message_id = (SELECT message_id FROM tasks WHERE id = ?)")
        params.append(task_id)
    where = f"WHERE {' AND '.join(conds)}" if conds else ""
    params.append(limit)
    with _connect() as conn:
        rows = conn.execute(
            f"SELECT r.* FROM agent_runs r {where} "
            "ORDER BY r.id DESC LIMIT ?",
            params,
        ).fetchall()
        return [dict(r) for r in rows]


def count_runs_by_status() -> dict:
    with _connect() as conn:
        return {r["status"]: r["n"] for r in conn.execute(
            "SELECT status, COUNT(*) AS n FROM agent_runs GROUP BY status")}


def update_task(task_id: str, **fields) -> None:
    """按字段名更新任务行（白名单校验），updated_at 自动刷新。"""
    allowed = {"status", "attempts", "message_id", "reply_message_id", "result",
               "error", "started_at", "finished_at", "duration_ms", "session_key"}
    unknown = set(fields) - allowed
    if unknown:
        raise ValueError(f"不允许更新的字段: {unknown}")
    sets = ", ".join(f"{k} = ?" for k in fields)
    with _connect() as conn:
        conn.execute(
            f"UPDATE tasks SET {sets}, updated_at = ? WHERE id = ?",
            (*fields.values(), _now(), task_id),
        )


def get_unfinished_tasks(session_id: str | None = None) -> list[dict]:
    """服务重启恢复 / 前端刷新恢复用：所有未到终态的任务。"""
    sql = ("SELECT * FROM tasks WHERE status IN ('pending', 'running', 'retrying') ")
    params: list = []
    if session_id:
        sql += "AND session_id = ? "
        params.append(session_id)
    sql += "ORDER BY created_at ASC"
    with _connect() as conn:
        rows = conn.execute(sql, params).fetchall()
        return [dict(r) for r in rows]


def get_message(message_id: int) -> dict | None:
    with _connect() as conn:
        row = conn.execute("SELECT * FROM messages WHERE id = ?", (message_id,)).fetchone()
        return dict(row) if row else None


# ---------- 用量快照（quota_snapshots 表） ----------

def insert_quota_snapshot(snapshot: dict) -> int | None:
    """把一次用量快照落库；空快照（两套餐都没采到）直接跳过返回 None。"""
    import json
    glm = snapshot.get("glm") or {}
    codex = snapshot.get("codex") or {}
    if not glm and not codex:
        return None
    with _connect() as conn:
        cur = conn.execute(
            "INSERT INTO quota_snapshots (glm_used_pct, glm_tool_pct, "
            "codex_primary_pct, codex_weekly_pct, raw, created_at) "
            "VALUES (?, ?, ?, ?, ?, ?)",
            (glm.get("window_5h_used_pct"), glm.get("tool_usage_pct"),
             codex.get("primary_used_pct"), codex.get("weekly_used_pct"),
             json.dumps(snapshot, ensure_ascii=False), _now()),
        )
        return int(cur.lastrowid)


# ---------- 外部事件推送（event_logs 表） ----------

def insert_event_log(event_name: str, event_type: str, channel: str, content: str,
                     source: str = "", session_id: str = "default",
                     metadata: str = "{}", created_at: str | None = None) -> int:
    """外部推送事件落库（接收即落库，处理结果另行走事件链路）。返回事件 id。"""
    with _connect() as conn:
        cur = conn.execute(
            "INSERT INTO event_logs (event_name, event_type, channel, source, "
            "content, session_id, metadata, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
            (event_name, event_type, channel, source, content, session_id,
             metadata, created_at or _now()),
        )
        return int(cur.lastrowid)


def list_event_logs(limit: int = 50, event_name: str | None = None) -> list[dict]:
    """最近的推送事件（新→旧），可按事件名字过滤。"""
    limit = max(1, min(int(limit), 200))
    sql = "SELECT * FROM event_logs"
    params: list = []
    if event_name:
        sql += " WHERE event_name = ?"
        params.append(event_name)
    sql += " ORDER BY id DESC LIMIT ?"
    params.append(limit)
    with _connect() as conn:
        rows = conn.execute(sql, params).fetchall()
        return [dict(r) for r in rows]


def cleanup_quota_snapshots(retention_days: float) -> int:
    """删除超过保留期的快照明细行，返回删除行数（幂等：无过期行时删 0 行）。"""
    cutoff = (datetime.now() - timedelta(days=retention_days)
              ).isoformat(timespec="seconds")
    with _connect() as conn:
        cur = conn.execute(
            "DELETE FROM quota_snapshots WHERE created_at < ?", (cutoff,),
        )
        return int(cur.rowcount)


def vacuum_db() -> None:
    """回收删除后的磁盘空间；调用方自行决定是否需要（默认不阻塞主链路）。"""
    conn = _connect()
    try:
        conn.execute("VACUUM")
    finally:
        conn.close()


# ---------- Agent session 管理（agent_sessions 表） ----------

def find_active_session_by_key(session_key: str) -> dict | None:
    with _connect() as conn:
        row = conn.execute(
            "SELECT * FROM agent_sessions WHERE session_key = ? AND status = 'active'",
            (session_key,),
        ).fetchone()
        return dict(row) if row else None


def list_active_named_sessions(agent: str, limit: int = 5) -> list[dict]:
    """某 agent 最近使用的命名会话（source='' 且 key 为 <agent>|named|*），供派发工具提示复用。"""
    like = f"{agent}|named|%"
    with _connect() as conn:
        rows = conn.execute(
            "SELECT session_key, cli_session_id, topic, last_used_at FROM agent_sessions "
            "WHERE agent = ? AND session_key LIKE ? AND status = 'active' "
            "AND source = '' ORDER BY last_used_at DESC LIMIT ?",
            (agent, like, limit),
        ).fetchall()
        return [dict(r) for r in rows]


def find_active_session_by_task(agent: str, task_id: str) -> dict | None:
    """同一 task_id 的多轮调整/重试：找到该任务最近用过的 active session。"""
    with _connect() as conn:
        row = conn.execute(
            "SELECT * FROM agent_sessions WHERE agent = ? AND last_task_id = ? "
            "AND status = 'active' ORDER BY last_used_at DESC LIMIT 1",
            (agent, task_id),
        ).fetchone()
        return dict(row) if row else None


def find_recent_active_session(agent: str, project_path: str) -> dict | None:
    """追加式任务（"继续/再改"）：找同 agent 同目录最近使用的 active session。"""
    with _connect() as conn:
        row = conn.execute(
            "SELECT * FROM agent_sessions WHERE agent = ? AND project_path = ? "
            "AND status = 'active' AND cli_session_id IS NOT NULL "
            "ORDER BY last_used_at DESC LIMIT 1",
            (agent, project_path),
        ).fetchone()
        return dict(row) if row else None


def upsert_agent_session(agent: str, session_key: str, cli_session_id: str,
                         project_path: str, topic: str,
                         task_id: str | None = None,
                         message_id: int | None = None) -> int:
    """新建或命中复用后回写：幂等（同 key 冲突时更新并累加复用计数）。返回行 id。"""
    now = _now()
    with _connect() as conn:
        cur = conn.execute(
            "INSERT INTO agent_sessions (agent, session_key, cli_session_id, project_path, "
            "topic, status, last_task_id, last_message_id, resume_count, meta, "
            "created_at, last_used_at) "
            "VALUES (?, ?, ?, ?, ?, 'active', ?, ?, 0, '{}', ?, ?) "
            "ON CONFLICT(session_key) DO UPDATE SET "
            "cli_session_id = excluded.cli_session_id, "
            "last_task_id = COALESCE(excluded.last_task_id, last_task_id), "
            "last_message_id = COALESCE(excluded.last_message_id, last_message_id), "
            "status = 'active', resume_count = resume_count + 1, last_used_at = ?",
            (agent, session_key, cli_session_id, project_path, topic,
             task_id, message_id, now, now, now),
        )
        row = conn.execute(
            "SELECT id FROM agent_sessions WHERE session_key = ?", (session_key,)
        ).fetchone()
        return int(row["id"])


def close_cli_session(agent: str, cli_session_id: str) -> None:
    """关闭同一个实际 CLI 会话的所有复用记录。"""
    with _connect() as conn:
        conn.execute("UPDATE agent_sessions SET status='closed' WHERE agent=? AND cli_session_id=?",
                     (agent, cli_session_id))


def cli_session_is_closed(agent: str, cli_session_id: str) -> bool:
    with _connect() as conn:
        row = conn.execute("SELECT COUNT(*), SUM(status='active') FROM agent_sessions "
                           "WHERE agent=? AND cli_session_id=?", (agent, cli_session_id)).fetchone()
        return bool(row[0] and not row[1])


def reset_queued_cli_session(run_id: int, queue_key: str, command: str) -> None:
    with _connect() as conn:
        conn.execute("UPDATE agent_runs SET cli_session_id=NULL, session_reused=0, "
                     "queue_key=?, command=? WHERE id=? AND status='queued'",
                     (queue_key, command, run_id))


def get_agent_session(session_id: int) -> dict | None:
    with _connect() as conn:
        row = conn.execute(
            "SELECT * FROM agent_sessions WHERE id = ?", (session_id,)
        ).fetchone()
        return dict(row) if row else None


def close_agent_session(session_id: int, reason: str = "") -> dict | None:
    """显式关闭 session（此后不再复用）；原因记入 meta JSON。"""
    import json
    with _connect() as conn:
        row = conn.execute(
            "SELECT * FROM agent_sessions WHERE id = ?", (session_id,)
        ).fetchone()
        if not row:
            return None
        meta = {}
        try:
            meta = json.loads(row["meta"] or "{}")
        except Exception:  # noqa: BLE001
            meta = {}
        if reason:
            meta["closed_reason"] = reason
        conn.execute(
            "UPDATE agent_sessions SET status = 'closed', meta = ? WHERE id = ?",
            (json.dumps(meta, ensure_ascii=False), session_id),
        )
        return get_agent_session(session_id)


def upsert_profile_session(agent: str, cli_session_id: str, project_path: str,
                           topic: str = "", last_used_at: str | None = None,
                           meta_extra: dict | None = None) -> tuple[int, str]:
    """摸底同步：把本机既有 CLI session 以 source='profile_scan' 幂等入表。

    - 按 agent + cli_session_id 唯一去重（session_key = agent|profile|<id>）
    - 只插入新行/刷新已有 profile_scan 行的元数据（topic、路径、last_used_at 取
      max），绝不覆盖调度自己记录的行（source=''）的 status/closed/last_used_at
    返回 (行 id, 动作 inserted | refreshed | skipped)。
    """
    import json
    session_key = f"{agent}|profile|{cli_session_id}"
    now = _now()
    with _connect() as conn:
        row = conn.execute(
            "SELECT * FROM agent_sessions WHERE session_key = ?", (session_key,)
        ).fetchone()
        if row is None:
            meta = {"source": "profile_scan"}
            if meta_extra:
                meta.update(meta_extra)
            cur = conn.execute(
                "INSERT INTO agent_sessions (agent, session_key, cli_session_id, "
                "project_path, topic, status, source, meta, created_at, last_used_at) "
                "VALUES (?, ?, ?, ?, ?, 'active', 'profile_scan', ?, ?, ?)",
                (agent, session_key, cli_session_id, project_path, topic,
                 json.dumps(meta, ensure_ascii=False), now, last_used_at or now),
            )
            return int(cur.lastrowid), "inserted"
        if row["source"] != "profile_scan":
            # 调度自己产生并记录的同名 key：不覆盖任何调度状态
            return int(row["id"]), "skipped"
        # 已有 profile_scan 行：刷新元数据（topic 以最新解析为准，last_used_at 取较新者；
        # 不动 status/closed 等调度状态）
        conn.execute(
            "UPDATE agent_sessions SET project_path = ?, topic = ?, "
            "last_used_at = MAX(COALESCE(last_used_at, ''), ?) WHERE id = ?",
            (project_path, topic, last_used_at or row["last_used_at"], row["id"]),
        )
        return int(row["id"]), "refreshed"


def find_profile_session(agent: str, project_path: str, topic: str) -> dict | None:
    """派发匹配：按项目路径 + 主题找摸底扫描到的既有本机 session（可 resume）。"""
    with _connect() as conn:
        row = conn.execute(
            "SELECT * FROM agent_sessions WHERE agent = ? AND source = 'profile_scan' "
            "AND status = 'active' AND project_path = ? AND cli_session_id IS NOT NULL "
            "AND (topic = ? OR topic = '') "
            "ORDER BY (topic = ?) DESC, last_used_at DESC LIMIT 1",
            (agent, project_path, topic, topic),
        ).fetchone()
        return dict(row) if row else None


def list_agent_sessions(status: str | None = None, agent: str | None = None,
                        source: str | None = None, limit: int = 50) -> list[dict]:
    sql = "SELECT * FROM agent_sessions"
    conds: list[str] = []
    params: list = []
    if status:
        conds.append("status = ?")
        params.append(status)
    if agent:
        conds.append("agent = ?")
        params.append(agent)
    if source:
        conds.append("source = ?")
        params.append(source)
    if conds:
        sql += " WHERE " + " AND ".join(conds)
    sql += " ORDER BY last_used_at DESC, id DESC LIMIT ?"
    params.append(max(1, min(int(limit), 200)))
    with _connect() as conn:
        rows = conn.execute(sql, params).fetchall()
        return [dict(r) for r in rows]
