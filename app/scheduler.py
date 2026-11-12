# -*- coding: utf-8 -*-
"""定时任务调度器：按 cron 表达式或固定间隔触发，支持两类任务。

- command：直接执行一条 shell 命令（记录 stdout/stderr/退出码/耗时，超时强杀）；
- agent：把任务 payload 包装成一条"来源=scheduled"的用户消息事件，投入既有
  任务队列（task_queue → pipeline.handle_user_message），由调度员按正常流程
  判断并派发 CLI agent——不另起一套 LLM 调用逻辑。

底层用 APScheduler（AsyncIOScheduler，随服务事件循环跑协程任务）；
未安装时自动降级为内置简易轮询调度器（精度秒级，够用）。

- 持久化：scheduled_jobs / scheduled_job_runs 两张表（db.init_db 幂等建表），
  服务重启后 start() 自动把 enabled=1 的任务重新注册进调度器。
- 时区：统一 Asia/Shanghai。
"""
import asyncio
import re
import time
from datetime import datetime
from zoneinfo import ZoneInfo, ZoneInfoNotFoundError

from . import config, db

_log_prefix = "[scheduler]"
TZ_NAME = "Asia/Shanghai"
try:
    TZ = ZoneInfo(TZ_NAME)
except (ZoneInfoNotFoundError, ValueError):  # pragma: no cover - 系统缺 tz 数据时兜底
    TZ = None

MIN_INTERVAL_SECONDS = 10        # interval 触发的最小间隔（防打爆）
DEFAULT_TIMEOUT_SECONDS = 300    # command 单次执行默认超时
MAX_STDOUT_CHARS = 10000         # 落库输出截断
MAX_STDERR_CHARS = 5000

# scheduler 后端实例（APScheduler 或降级实现）；None=未启动
_backend = None
_fallback_task: asyncio.Task | None = None

try:  # APScheduler 3.x（推荐；pip install apscheduler）
    from apscheduler.schedulers.asyncio import AsyncIOScheduler
    from apscheduler.triggers.cron import CronTrigger
    from apscheduler.triggers.interval import IntervalTrigger
    APS_AVAILABLE = True
except ImportError:  # pragma: no cover - 环境装不上时降级
    APS_AVAILABLE = False


def _log(msg: str) -> None:
    print(f"{_log_prefix} {msg}", flush=True)


def _now() -> str:
    return datetime.now().isoformat(timespec="seconds")


def _now_tz() -> datetime:
    return datetime.now(TZ) if TZ else datetime.now().astimezone()


# ---------- 触发规则解析 ----------

# interval 值：<秒数> | <数字>s | <数字>m | <数字>h（如 300 / 300s / 5m / 1h）
_INTERVAL_RE = re.compile(r"^(\d+(?:\.\d+)?)\s*([smh]?)$", re.IGNORECASE)


def _parse_interval_value(raw: str) -> float:
    m = _INTERVAL_RE.match(raw.strip())
    if not m:
        raise ValueError(f"interval 数值不合法：{raw!r}（示例：300 / 300s / 5m / 1h）")
    value = float(m.group(1))
    unit = (m.group(2) or "s").lower()
    return value * {"s": 1, "m": 60, "h": 3600}[unit]


def parse_trigger(trigger: str) -> dict:
    """解析触发规则字符串 → {trigger_type, cron, interval_seconds, describe}。

    支持三种写法：
    - "cron:0 9 * * 1-5"（显式 cron 前缀）
    - "*/5 * * * *"（裸 5 段表达式，自动识别为 cron）
    - "interval:300" / "interval:5m"（固定间隔，秒/分/小时）

    非法表达式抛 ValueError（调用方转成给 LLM 的错误提示）。
    """
    raw = (trigger or "").strip()
    if not raw:
        raise ValueError("trigger 不能为空")
    low = raw.lower()
    if low.startswith("cron:"):
        expr = raw[5:].strip()
    elif low.startswith("interval:"):
        seconds = _parse_interval_value(raw[9:])
        if seconds < MIN_INTERVAL_SECONDS:
            raise ValueError(f"interval 间隔不能小于 {MIN_INTERVAL_SECONDS} 秒（当前 {seconds:g}s）")
        return {"trigger_type": "interval", "cron": "", "interval_seconds": int(seconds),
                "describe": f"每 {int(seconds)} 秒"}
    elif len(raw.split()) == 5:
        expr = raw  # 裸 5 段 cron
    else:
        raise ValueError(
            "trigger 不合法：用 cron 表达式（如 \"0 9 * * 1-5\"）或固定间隔（如 \"interval:300\"）")
    # 校验 cron：APScheduler from_crontab 非法即抛 ValueError
    _build_cron_trigger(expr)
    return {"trigger_type": "cron", "cron": expr, "interval_seconds": None,
            "describe": f"cron {expr}"}


def _build_cron_trigger(expr: str):
    if not APS_AVAILABLE:
        _validate_cron_fallback(expr)
        return None
    return CronTrigger.from_crontab(_to_aps_cron(expr), timezone=TZ)


# ---------- 标准 cron → APScheduler cron 的周日字段转换 ----------
# APScheduler 的 from_crontab 周字段是 0=周一…6=周日（Python 惯例），
# 且不接受 7；标准 crontab 是 0/7=周日、1=周一。这里把纯数字的周字段
# 展开/映射成 APS 语义（名字 mon/sun… 两者一致，直接透传）。
_STD_DOW_ALL = list(range(8))          # 0..7（7≡0 均为周日）
_STD_TO_APS_DOW = {v: (6 if v in (0, 7) else v - 1) for v in _STD_DOW_ALL}


def _to_aps_cron(expr: str) -> str:
    """把标准 5 段 cron 表达式的周字段转成 APScheduler 语义（其余 4 段不变）。"""
    fields = expr.split()
    if len(fields) != 5:
        raise ValueError(f"cron 表达式必须是 5 段（分 时 日 月 周）：{expr!r}")
    dow = fields[4].strip()
    if any(c.isalpha() for c in dow):
        return expr  # mon/sun 等名字两边语义一致
    aps_days: set[int] = set()
    for part in dow.split(","):
        part = part.strip()
        if not part:
            raise ValueError(f"cron 周字段不合法：{dow!r}")
        step = 1
        base = part
        if "/" in part:
            base, step_s = part.split("/", 1)
            if not step_s.isdigit() or int(step_s) < 1:
                raise ValueError(f"cron 周字段步进不合法：{part!r}")
            step = int(step_s)
        if base in ("*", ""):
            lo, hi = 0, 7
        elif "-" in base:
            a, b = base.split("-", 1)
            if not (a.isdigit() and b.isdigit()):
                raise ValueError(f"cron 周字段不合法：{part!r}")
            lo, hi = int(a), int(b)
        else:
            if not base.isdigit():
                raise ValueError(f"cron 周字段不合法：{part!r}")
            lo = hi = int(base)
            if step > 1:
                hi = 7  # "1/2" 标准 = 1-7/2
        if lo > hi or lo < 0 or hi > 7:
            raise ValueError(f"cron 周字段越界：{part!r}（应在 0-7，0/7=周日）")
        aps_days.update(_STD_TO_APS_DOW[v] for v in range(lo, hi + 1, step))
    if len(aps_days) == 7:
        fields[4] = "*"  # 全周，等价于不限制
    else:
        fields[4] = ",".join(str(d) for d in sorted(aps_days))
    return " ".join(fields)


def _validate_cron_fallback(expr: str) -> None:
    """降级模式下的 cron 合法性校验：5 段、每段在取值范围内（*/x 与区间都支持）。"""
    fields = expr.split()
    if len(fields) != 5:
        raise ValueError(f"cron 表达式必须是 5 段（分 时 日 月 周）：{expr!r}")
    ranges = [(0, 59), (0, 23), (1, 31), (1, 12), (0, 7)]
    for field, (lo, hi) in zip(fields, ranges):
        for part in field.split(","):
            part = part.strip()
            if not part:
                raise ValueError(f"cron 字段不合法：{field!r}")
            base = part.lstrip("*/") or "*"
            if "-" in base:
                a, b = base.split("-", 1)
                endpoints = [a, b]
            else:
                endpoints = [base]
            for e in endpoints:
                if e not in ("*", "") and not e.isdigit():
                    raise ValueError(f"cron 字段不合法：{field!r}（不支持 {e!r}）")
                if e.isdigit() and not (lo <= int(e) <= hi):
                    raise ValueError(f"cron 字段越界：{field!r}（应在 {lo}-{hi}）")


def _next_fire_text(trigger_type: str, cron: str, interval_seconds: int | None,
                    now: datetime | None = None) -> str:
    """计算下次触发时间（本地 ISO 字符串，展示与落库用）。"""
    now = now or _now_tz()
    if APS_AVAILABLE:
        trig = (CronTrigger.from_crontab(_to_aps_cron(cron), timezone=TZ)
                if trigger_type == "cron"
                else IntervalTrigger(seconds=int(interval_seconds or 60), timezone=TZ))
        nf = trig.get_next_fire_time(None, now)
        return nf.astimezone(TZ).isoformat(timespec="seconds") if nf else ""
    # 降级实现：interval 直接加；cron 逐分钟扫描未来 366 天
    if trigger_type == "interval":
        return (now + timedelta_seconds(int(interval_seconds or 60))
                ).isoformat(timespec="seconds")
    nf = _next_cron_datetime_fallback(cron, now)
    return nf.isoformat(timespec="seconds") if nf else ""


def timedelta_seconds(seconds: float) -> "datetime.timedelta":
    from datetime import timedelta
    return timedelta(seconds=seconds)


def _cron_field_matches(part: str, value: int, lo: int, hi: int,
                        wrap7: bool = False) -> bool:
    """判断 cron 单段（含 * , - / 步进）是否命中 value；周字段 7 视同 0（周日）。"""
    if wrap7 and value == 0:
        for p in part.split(","):
            if _cron_part_hit(p, 7, 0, 7):
                return True
    return any(_cron_part_hit(p, value, lo, hi) for p in part.split(","))


def _cron_part_hit(p: str, value: int, lo: int, hi: int) -> bool:
    step = 1
    if "/" in p:
        p, step_s = p.split("/", 1)
        if not step_s.isdigit() or int(step_s) < 1:
            return False
        step = int(step_s)
    if p in ("*", ""):
        start, end = lo, hi
    elif "-" in p:
        a, b = p.split("-", 1)
        if not a.isdigit() or not b.isdigit():
            return False
        start, end = int(a), int(b)
    else:
        if not p.isdigit():
            return False
        start = end = int(p)
        if step > 1:
            end = hi
    if start < lo or end > hi or start > end:
        return False
    return start <= value <= end and (value - start) % step == 0


def _next_cron_datetime_fallback(expr: str, now: datetime) -> datetime | None:
    """降级 cron：逐分钟向前扫描（最多 366*24*60 步），返回下一个命中时刻。"""
    from datetime import timedelta
    fields = expr.split()
    minute_f, hour_f, dom_f, mon_f, dow_f = fields
    cand = now.replace(second=0, microsecond=0) + timedelta(minutes=1)
    limit = cand + timedelta(days=366)
    while cand < limit:
        if (TZ and cand.tzinfo is None):
            cand = cand.replace(tzinfo=TZ)
        if _cron_field_matches(mon_f, cand.month, 1, 12) and \
           _cron_field_matches(dom_f, cand.day, 1, 31) and \
           _cron_field_matches(dow_f, cand.weekday() + 1 if cand.weekday() + 1 < 7 else 0,
                               0, 6, wrap7=True) and \
           _cron_field_matches(hour_f, cand.hour, 0, 23) and \
           _cron_field_matches(minute_f, cand.minute, 0, 59):
            return cand
        cand += timedelta(minutes=1)
    return None


# ---------- CRUD（复用 db 的连接方式，全部短事务） ----------

def create_job(name: str, kind: str, trigger: str, payload: str,
               session_key: str = "", timeout_seconds: int | None = None) -> dict:
    """创建定时任务并注册进运行中的调度器。返回任务行 dict。"""
    name = (name or "").strip()
    if not name:
        raise ValueError("name 不能为空")
    if kind not in ("command", "agent"):
        raise ValueError(f"kind 必须是 command 或 agent（当前：{kind!r}）")
    if not (payload or "").strip():
        raise ValueError("payload 不能为空（command=shell 命令；agent=给调度员的 prompt）")
    trig = parse_trigger(trigger)
    timeout = int(timeout_seconds) if timeout_seconds else DEFAULT_TIMEOUT_SECONDS
    if timeout < 1:
        raise ValueError("timeout_seconds 必须为正整数")
    now = _now()
    with db._connect() as conn:
        try:
            cur = conn.execute(
                "INSERT INTO scheduled_jobs (name, kind, trigger_type, cron, "
                "interval_seconds, payload, session_key, timeout_seconds, enabled, "
                "next_run_at, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)",
                (name, kind, trig["trigger_type"], trig["cron"],
                 trig["interval_seconds"], payload.strip(), (session_key or "").strip(),
                 timeout, _next_fire_text(trig["trigger_type"], trig["cron"],
                                          trig["interval_seconds"]), now, now),
            )
            job_id = int(cur.lastrowid)
        except Exception as exc:
            if "UNIQUE" in str(exc):
                raise ValueError(f"任务名「{name}」已存在，请换一个名字或用 schedule_update 修改")
            raise
    row = get_job(job_id)
    _register(row)
    _log(f"任务已创建 id={job_id} name={name} kind={kind} {trig['describe']}")
    return row


def get_job(job_id: int) -> dict | None:
    with db._connect() as conn:
        row = conn.execute("SELECT * FROM scheduled_jobs WHERE id = ?",
                           (int(job_id),)).fetchone()
        return dict(row) if row else None


def find_job_by_name(name: str) -> dict | None:
    with db._connect() as conn:
        row = conn.execute("SELECT * FROM scheduled_jobs WHERE name = ?",
                           ((name or "").strip(),)).fetchone()
        return dict(row) if row else None


def list_jobs(only_enabled: bool = False) -> list[dict]:
    sql = "SELECT * FROM scheduled_jobs"
    if only_enabled:
        sql += " WHERE enabled = 1"
    sql += " ORDER BY id ASC"
    with db._connect() as conn:
        rows = conn.execute(sql).fetchall()
        return [dict(r) for r in rows]


def update_job(job_id: int, **fields) -> dict:
    """按字段更新任务行；触发规则变了会重算 next_run_at 并重注册调度器。

    空串/None 的字段视为"不修改"；enabled 接受 bool 或 "true"/"false"/"1"/"0"。
    """
    allowed = {"name", "kind", "trigger", "payload", "session_key",
               "timeout_seconds", "enabled"}
    unknown = set(fields) - allowed
    if unknown:
        raise ValueError(f"不支持更新的字段: {sorted(unknown)}（可选：{sorted(allowed)}）")
    row = get_job(job_id)
    if not row:
        raise ValueError(f"定时任务 {job_id} 不存在")
    updates: dict[str, object] = {}
    for key, val in fields.items():
        if key == "enabled":
            updates["enabled"] = 1 if _truthy(val) else 0
            continue
        sval = "" if val is None else str(val).strip()
        if not sval:
            continue  # 空串/None 视为"不改这个字段"
        if key == "trigger":
            trig = parse_trigger(sval)
            updates.update({"trigger_type": trig["trigger_type"],
                            "cron": trig["cron"],
                            "interval_seconds": trig["interval_seconds"]})
        elif key == "kind":
            if sval not in ("command", "agent"):
                raise ValueError("kind 必须是 command 或 agent")
            updates["kind"] = sval
        elif key == "name":
            updates["name"] = sval
        elif key == "session_key":
            updates["session_key"] = sval
        elif key == "payload":
            updates["payload"] = sval
        elif key == "timeout_seconds":
            if not sval.isdigit() or int(sval) < 1:
                raise ValueError("timeout_seconds 必须为正整数")
            updates["timeout_seconds"] = int(sval)
    if not updates:
        return row  # 没有有效字段，原样返回
    fresh = {**row, **updates}
    if fresh["enabled"]:
        updates["next_run_at"] = _next_fire_text(
            fresh["trigger_type"], fresh["cron"], fresh["interval_seconds"])
    else:
        updates["next_run_at"] = None
    sets = ", ".join(f"{k} = ?" for k in updates)
    params = list(updates.values()) + [_now(), int(job_id)]
    with db._connect() as conn:
        try:
            conn.execute(f"UPDATE scheduled_jobs SET {sets}, updated_at = ? "
                         "WHERE id = ?", params)
        except Exception as exc:
            if "UNIQUE" in str(exc):
                raise ValueError(f"任务名「{updates.get('name')}」已存在")
            raise
    row = get_job(job_id)
    # 重新注册（或禁用时移除）
    if row["enabled"]:
        _register(row)
    else:
        _unregister(job_id)
    _log(f"任务已更新 id={job_id} fields={sorted(k for k in updates if k != 'next_run_at')}")
    return row


def _truthy(val) -> bool:
    if isinstance(val, bool):
        return val
    return str(val).strip().lower() in {"1", "true", "yes", "on", "启用"}


def delete_job(job_id: int) -> bool:
    row = get_job(job_id)
    if not row:
        return False
    with db._connect() as conn:
        conn.execute("DELETE FROM scheduled_jobs WHERE id = ?", (int(job_id),))
        conn.execute("DELETE FROM scheduled_job_runs WHERE job_id = ?", (int(job_id),))
    _unregister(job_id)
    _log(f"任务已删除 id={job_id} name={row['name']}（含执行历史）")
    return True


# ---------- 执行记录 ----------

def _insert_run(job_id: int, trigger: str, status: str = "running") -> int:
    with db._connect() as conn:
        cur = conn.execute(
            "INSERT INTO scheduled_job_runs (job_id, trigger, status, started_at) "
            "VALUES (?, ?, ?, ?)", (int(job_id), trigger, status, _now()))
        return int(cur.lastrowid)


def _finish_run(run_id: int, status: str, exit_code: int | None = None,
                stdout: str = "", stderr: str = "", duration_ms: int = 0,
                error: str | None = None) -> None:
    with db._connect() as conn:
        conn.execute(
            "UPDATE scheduled_job_runs SET status = ?, exit_code = ?, stdout = ?, "
            "stderr = ?, duration_ms = ?, error = ?, finished_at = ? WHERE id = ?",
            (status, exit_code, stdout[:MAX_STDOUT_CHARS], stderr[:MAX_STDERR_CHARS],
             duration_ms, error, _now(), run_id))


def list_runs(job_id: int, limit: int = 10) -> list[dict]:
    limit = max(1, min(int(limit), 50))
    with db._connect() as conn:
        rows = conn.execute(
            "SELECT * FROM scheduled_job_runs WHERE job_id = ? "
            "ORDER BY id DESC LIMIT ?", (int(job_id), limit)).fetchall()
        return [dict(r) for r in rows]


def _touch_job_after_run(job_id: int, status: str) -> None:
    """执行收尾：刷新 last_run_at / last_status / next_run_at。"""
    row = get_job(job_id)
    if not row:
        return
    next_at = _next_fire_text(row["trigger_type"], row["cron"],
                              row["interval_seconds"]) if row["enabled"] else None
    with db._connect() as conn:
        conn.execute(
            "UPDATE scheduled_jobs SET last_run_at = ?, last_status = ?, "
            "next_run_at = ?, updated_at = ? WHERE id = ?",
            (_now(), status, next_at, _now(), int(job_id)))


# ---------- 任务执行 ----------

async def _exec_command(row: dict) -> dict:
    """执行 shell 命令：记录 stdout/stderr/退出码/耗时；超时强杀整个进程组。"""
    timeout = int(row["timeout_seconds"] or DEFAULT_TIMEOUT_SECONDS)
    started = time.monotonic()
    proc = await asyncio.create_subprocess_shell(
        row["payload"], cwd=str(config.BASE_DIR),
        stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE,
        stdin=asyncio.subprocess.DEVNULL, start_new_session=True,
    )
    try:
        out_b, err_b = await asyncio.wait_for(proc.communicate(), timeout=timeout)
        status = "ok" if proc.returncode == 0 else "failed"
        error = None
        exit_code = proc.returncode
    except asyncio.TimeoutError:
        try:
            import os
            import signal
            os.killpg(os.getpgid(proc.pid), signal.SIGKILL)
        except (ProcessLookupError, PermissionError, OSError):
            proc.kill()
        await proc.wait()
        out_b, err_b = b"", b""
        status, exit_code = "timeout", None
        error = f"执行超时（>{timeout}s），进程已被终止"
    duration_ms = int((time.monotonic() - started) * 1000)
    return {"status": status, "exit_code": exit_code,
            "stdout": out_b.decode("utf-8", errors="replace"),
            "stderr": err_b.decode("utf-8", errors="replace"),
            "duration_ms": duration_ms, "error": error}


async def _exec_agent(row: dict) -> dict:
    """agent 类任务：把 payload 作为一条"来源=scheduled"的用户消息事件投入
    既有任务队列（task_queue → pipeline → 调度员/CLI agent），不另起 LLM 链路。"""
    from . import task_queue  # 延迟导入避免循环依赖
    started = time.monotonic()
    content = (f"[定时任务「{row['name']}」触发 | 来源: scheduled | job_id={row['id']}]\n"
               f"{row['payload']}")
    if (row.get("session_key") or "").strip():
        content += f"\n[session_key:{row['session_key'].strip()}]"
    task_row = task_queue.create_task(config.SHARED_SESSION_ID, content,
                                      channel="scheduled")
    duration_ms = int((time.monotonic() - started) * 1000)
    return {"status": "dispatched", "exit_code": None,
            "stdout": (f"已注入调度员事件队列（task_id={task_row['id']}），"
                       f"由调度员按正常流程判断并派发 CLI agent，"
                       f"结果见任务完成钩子与 agent_runs 台账。"),
            "stderr": "", "duration_ms": duration_ms, "error": None,
            "task_id": task_row["id"]}


async def run_job_once(job_id: int, manual: bool = False) -> dict:
    """执行一次定时任务（调度触发与 schedule_run_now 手动触发共用）。"""
    row = get_job(job_id)
    if not row:
        return {"ok": False, "error": f"定时任务 {job_id} 不存在"}
    if not manual and not row["enabled"]:
        return {"ok": False, "error": f"任务「{row['name']}」已禁用，跳过本次触发"}
    trigger_kind = "manual" if manual else "schedule"
    run_id = _insert_run(job_id, trigger_kind)
    _log(f"触发任务 id={job_id} name={row['name']} kind={row['kind']} "
         f"trigger={trigger_kind} run={run_id}")
    try:
        if row["kind"] == "command":
            result = await _exec_command(row)
        else:
            result = await _exec_agent(row)
    except Exception as exc:  # noqa: BLE001  执行异常也要落账
        result = {"status": "failed", "exit_code": None, "stdout": "",
                  "stderr": "", "duration_ms": 0,
                  "error": f"{type(exc).__name__}: {exc}"}
    _finish_run(run_id, result["status"], result["exit_code"], result["stdout"],
                result["stderr"], result["duration_ms"], result.get("error"))
    _touch_job_after_run(job_id, result["status"])
    _log(f"任务执行结束 id={job_id} run={run_id} status={result['status']} "
         f"耗时 {result['duration_ms']}ms")
    return {"ok": result["status"] in ("ok", "dispatched"), "run_id": run_id,
            "status": result["status"], "exit_code": result["exit_code"],
            "duration_ms": result["duration_ms"], "error": result.get("error"),
            "task_id": result.get("task_id")}


# ---------- 调度器生命周期 ----------

def _aps_job_id(job_id: int) -> str:
    return f"scheduled_job_{job_id}"


def _register(row: dict) -> None:
    """把一条 scheduled_jobs 行注册进运行中的调度器（未启动时只落库，start 时统一加载）。"""
    if _backend is None:
        return
    try:
        if APS_AVAILABLE:
            trig = (CronTrigger.from_crontab(_to_aps_cron(row["cron"]), timezone=TZ)
                    if row["trigger_type"] == "cron"
                    else IntervalTrigger(seconds=int(row["interval_seconds"] or 60),
                                         timezone=TZ))
            _backend.add_job(run_job_once, trigger=trig, id=_aps_job_id(row["id"]),
                             name=row["name"], replace_existing=True,
                             kwargs={"job_id": row["id"], "manual": False})
        else:
            _backend[row["id"]] = (row["trigger_type"], row["cron"],
                                   int(row["interval_seconds"] or 60))
    except Exception as exc:  # noqa: BLE001
        _log(f"注册任务失败 id={row['id']} name={row['name']}: {exc}")


def _unregister(job_id: int) -> None:
    if _backend is None:
        return
    try:
        if APS_AVAILABLE:
            _backend.remove_job(_aps_job_id(job_id))
        else:
            _backend.pop(job_id, None)
    except Exception:  # noqa: BLE001  JobLookupError 等忽略
        pass


def scheduler_running() -> bool:
    if APS_AVAILABLE:
        return _backend is not None and _backend.running
    return _backend is not None


def backend_name() -> str:
    return "apscheduler" if APS_AVAILABLE else "builtin-fallback"


async def start() -> None:
    """服务启动：初始化调度器并加载全部 enabled=1 的任务（重启自动恢复）。"""
    global _backend, _fallback_task
    if _backend is not None:
        return
    jobs = list_jobs(only_enabled=True)
    if APS_AVAILABLE:
        _backend = AsyncIOScheduler(
            timezone=TZ,
            job_defaults={"coalesce": True, "max_instances": 1,
                          "misfire_grace_time": 60},
        )
        _backend.start()
        for row in jobs:
            _register(row)
        _log(f"定时任务调度器已启动（apscheduler/{TZ_NAME}）：加载 {len(jobs)} 个启用任务")
    else:
        _backend = {}  # job_id -> (trigger_type, cron, interval_seconds)
        for row in jobs:
            _register(row)
        _fallback_task = asyncio.create_task(_fallback_loop(), name="scheduler-fallback")
        _log(f"定时任务调度器已启动（内置降级实现，未安装 apscheduler）："
             f"加载 {len(jobs)} 个启用任务")


async def stop() -> None:
    """服务关闭：停调度器（执行中的命令协程随事件循环结束）。"""
    global _backend, _fallback_task
    if APS_AVAILABLE:
        if _backend is not None:
            try:
                _backend.shutdown(wait=False)
            except Exception:  # noqa: BLE001  SchedulerNotRunningError 等
                pass
            _backend = None
    else:
        if _fallback_task is not None:
            _fallback_task.cancel()
            try:
                await _fallback_task
            except asyncio.CancelledError:
                pass
            _fallback_task = None
        _backend = None
    _log("定时任务调度器已停止")


# ---------- 降级实现：无 apscheduler 时的简易轮询调度器 ----------

async def _fallback_loop() -> None:
    """每秒检查一遍所有注册任务该不该触发（精度 1s，cron 支持标准 5 段子集）。"""
    from datetime import timedelta
    next_at: dict[int, datetime] = {}
    while True:
        try:
            now = _now_tz()
            for job_id, (trig_type, cron, interval) in list(_backend.items()):
                due = next_at.get(job_id)
                if due is None:
                    row = get_job(job_id)
                    if not row or not row["enabled"]:
                        continue
                    if trig_type == "interval":
                        due = now + timedelta(seconds=interval)
                    else:
                        due = _next_cron_datetime_fallback(cron, now) or (
                            now + timedelta(days=366))
                    next_at[job_id] = due
                    continue
                if now >= due:
                    asyncio.create_task(run_job_once(job_id, manual=False))
                    row = get_job(job_id)
                    if row and row["enabled"]:
                        if trig_type == "interval":
                            next_at[job_id] = now + timedelta(seconds=interval)
                        else:
                            next_at[job_id] = _next_cron_datetime_fallback(
                                cron, now) or (now + timedelta(days=366))
                    else:
                        next_at.pop(job_id, None)
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001  轮询循环不许挂
            _log(f"降级调度循环异常（忽略）: {type(exc).__name__}: {exc}")
        await asyncio.sleep(1)
