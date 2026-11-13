# -*- coding: utf-8 -*-
"""CLI agent session 复用管理。

解决：run_codex / run_claude_code / run_codebuddy 每次派发都新建 CLI session，
同一件事反复调整无法延续上下文。

session_key 规则：agent + 规范化项目路径 + 归一化任务主题；调度员也可通过
dispatch 工具的 session_key 参数（或任务文本中的 `[session_key:名字]` 标记）
显式指定归属。命中规则（按优先级）：
1. 显式 session_key（参数 > 任务文本标记）
2. 同一 task_id 关联的 active session（同一任务的多轮调整/重试必须复用）
3. 追加式表述（"继续/再改/调整/优化一下"…）→ 同 agent 同目录最近一个 active session
4. 摸底登记的既有本机 session（source='profile_scan'）按项目路径 + 主题命中 → resume
5. 主题完全匹配（归一化后相同）的 active session
未命中则新建（首次派发完成后解析/固定 CLI session id 落库）。

过期/关闭策略：status='closed' 永不复用；active 但 last_used_at 超过
config.CLI_SESSION_REUSE_DAYS 天（0 = 永不过期）不再复用。
"""
import hashlib
import re
import uuid
from datetime import datetime, timedelta

from . import config, db

# 追加式表述：任务以此开头视为对上一件事的继续调整
_FOLLOWUP_RE = re.compile(
    r"^\s*(?:请|帮忙|帮我)?(?:继续|再改|再调整|再优化|再完善|接着改|继续改|继续调整|"
    r"继续完善|继续优化|改一下|调整一下|优化一下|完善一下|还是那个|同上|刚刚那个|"
    r"刚才那个|之前的任务|上一个任务|重做|重新做|重来|改掉|换掉|推翻|换一种|换个)"
)

# 任务文本中的显式 session 标记：[session_key:xxx] / session_key=xxx
_KEY_MARKER_RE = re.compile(
    r"\[\s*session_key\s*[:：=]\s*([A-Za-z0-9_\-.]+)\s*\]|"
    r"(?<![\w])session_key\s*[:：=]\s*([A-Za-z0-9_\-.]+)", re.IGNORECASE)

# 从 CLI 输出解析 session id（codex 输出 "session id: uuid"，mock 输出 session_id=...，
# opcnode/ACP 输出 session_id=ses_…——OpenCode 侧生成的 id 带 ses_ 前缀）
_SESSION_ID_RE = re.compile(
    r"(?im)^\s*(?:\[?mock\]?\s*)?session[\s_]?id\s*[=:]\s*([0-9a-fA-F][0-9a-fA-F-]{7,63})\s*$"
    r"|\bsession[\s_]?id\s*[=:]\s*([0-9a-fA-F][0-9a-fA-F-]{7,63})"
    r"|\bsession[\s_]?id\s*[=:]\s*(ses_[A-Za-z0-9]{8,64})")

# resume 失败特征：CLI 不支持 resume / session 不存在 → 降级新建
# （含 opcnode/ACP：session/load 对不存在的 id、或 cwd 与创建时不一致时的报错）
_RESUME_FAIL_RE = re.compile(
    r"(?i)(unknown option|unrecognized option|unknown argument|unrecognized argument|"
    r"no session found|session not found|not a valid session|failed to resume|"
    r"invalid session|cannot resume|unexpected argument|does not belong to cwd|"
    r"session_load_failed|thread-store conflict|already has an active writer|thread/resume failed)")


def extract_session_key(task: str) -> tuple[str, str]:
    """提取任务文本中的显式 session_key 标记，返回 (key 或 "", 去除标记后的任务文本)。"""
    m = _KEY_MARKER_RE.search(task)
    if not m:
        return "", task
    key = (m.group(1) or m.group(2) or "").strip()
    cleaned = (task[:m.start()] + task[m.end():]).strip()
    return key, re.sub(r"\s{2,}", " ", cleaned)


def normalize_path(path: str) -> str:
    """规范化项目/工作目录：绝对路径解析，去尾部斜杠。"""
    from pathlib import Path
    if not path:
        return ""
    try:
        return str(Path(path).expanduser().resolve())
    except Exception:  # noqa: BLE001
        return str(path).rstrip("/")


def normalize_topic(task: str) -> str:
    """归一化任务主题：去标记、去首尾空白与结尾标点、小写、压空白、截前 120 字符。"""
    text = re.sub(r"\s+", " ", task.strip().lower())
    text = text.strip("。，,．.！!？?：:；;、~～ ")
    return text[:120]


def topic_is_followup(task: str) -> bool:
    return bool(_FOLLOWUP_RE.match(task.strip()))


def make_session_key(agent: str, project_path: str, topic: str) -> str:
    """agent + 规范化路径 + 主题摘要（sha1 前 12 位，避免 key 过长/含敏感路径）。"""
    digest = hashlib.sha1(topic.encode("utf-8")).hexdigest()[:12]
    return f"{agent}|{normalize_path(project_path)}|{digest}"


def named_session_key(agent: str, name: str) -> str:
    return f"{agent}|named|{name}"


def generate_cli_session_id() -> str:
    return str(uuid.uuid4())


def parse_cli_session_id(output: str) -> str | None:
    """从 CLI 输出解析 session id；解析不到返回 None（不影响执行结果）。"""
    for m in _SESSION_ID_RE.finditer(output or ""):
        sid = m.group(1) or m.group(2) or m.group(3)
        if sid:
            return sid
    return None


def looks_like_resume_failure(output: str) -> bool:
    return bool(_RESUME_FAIL_RE.search(output or ""))


def _fresh(row: dict) -> bool:
    """active session 是否仍在复用期内（last_used_at 未超 N 天；0 = 永不过期）。"""
    days = config.CLI_SESSION_REUSE_DAYS
    if days <= 0:
        return True
    try:
        last = datetime.fromisoformat(row["last_used_at"])
    except Exception:  # noqa: BLE001
        return False
    return datetime.now() - last <= timedelta(days=days)


def _reuse_result(row: dict, reason: str) -> dict | None:
    if not row.get("cli_session_id") or not _fresh(row):
        return None  # 无 CLI session id（上次解析失败）或已过期：按新建处理
    return {
        "reused": True, "reason": reason, "session_row": row,
        "cli_session_id": row["cli_session_id"], "session_key": row["session_key"],
        "topic": row["topic"], "agent": row["agent"],
    }


def resolve_session(agent: str, task: str, *, task_id: str | None = None,
                    project_path: str = "", explicit_key: str = "",
                    force_new: bool = False) -> dict:
    """派发前解析：命中返回 reused=True；否则返回新建计划（session_key 已算好）。"""
    key_param, cleaned = extract_session_key(task)
    explicit_key = (explicit_key or key_param or "").strip()
    topic = normalize_topic(cleaned)
    path = normalize_path(project_path)
    spec = config.get_agent_specs().get(agent) or {}
    sess = spec.get("session") or {}
    can_resume = bool(config.SESSION_REUSE_ENABLED and sess.get("resume_argv"))

    if not explicit_key:
        default_key = make_session_key(agent, path, topic)
    else:
        default_key = named_session_key(agent, explicit_key)

    plan = {"reused": False, "reason": "new", "session_row": None, "cli_session_id": None,
            "session_key": default_key, "topic": topic, "agent": agent,
            "project_path": path, "can_resume": can_resume}
    if not can_resume or force_new:
        return plan

    # 1. 显式 session_key（命名会话）。未命中时不直接新建：调度 LLM 可能对同一件事
    #    起了不同的名字（如 quota-usage-tracking vs quota-usage），继续走 2-5 规则
    #    兜底（同 task / 追加表述 / 主题匹配），全部未命中才新建。
    if explicit_key:
        row = db.find_active_session_by_key(named_session_key(agent, explicit_key))
        hit = _reuse_result(row, "explicit_key") if row else None
        if hit:
            return hit

    # 2. 同一 task_id 关联（同一任务的多轮调整/重试）
    if task_id:
        row = db.find_active_session_by_task(agent, task_id)
        hit = _reuse_result(row, "same_task") if row else None
        if hit:
            return hit

    # 3. 追加式表述 → 同 agent 同目录最近 active session
    if topic_is_followup(cleaned):
        row = db.find_recent_active_session(agent, path)
        hit = _reuse_result(row, "followup") if row else None
        if hit:
            return hit

    # 4. 摸底登记的既有本机 session（source='profile_scan'）：按项目路径 + 主题
    #    命中则直接 resume 该历史 session（命中失败有自动降级新建兜底）
    row = db.find_profile_session(agent, path, topic)
    hit = _reuse_result(row, "profile_scan") if row else None
    if hit:
        return hit

    # 5. 主题完全匹配
    row = db.find_active_session_by_key(default_key)
    hit = _reuse_result(row, "topic") if row else None
    return hit or plan


def record_usage(resolved: dict, *, cli_session_id: str,
                 task_id: str | None = None,
                 message_id: int | None = None) -> int | None:
    """执行结束后落库：新建 → 插入；复用 → 更新 last_used_at/任务关联/复用计数。"""
    if not cli_session_id:
        return None
    try:
        return db.upsert_agent_session(
            agent=resolved["agent"], session_key=resolved["session_key"],
            cli_session_id=cli_session_id,
            project_path=normalize_path(resolved.get("project_path") or ""),
            topic=resolved.get("topic") or "",
            task_id=task_id, message_id=message_id,
        )
    except Exception as exc:  # noqa: BLE001
        print(f"[agent-sessions] session 落库失败（忽略）: {exc}", flush=True)
        return None


def mark_resume_failed(resolved: dict) -> None:
    """resume 失败（CLI 不支持/session 失效）→ 关闭该 session，后续派发走新建。"""
    row = resolved.get("session_row")
    if not row:
        return
    try:
        db.close_agent_session(row["id"], reason="resume_failed")
        print(f"[agent-sessions] session 复用失败已关闭 id={row['id']} "
              f"cli_session_id={row.get('cli_session_id')}", flush=True)
    except Exception as exc:  # noqa: BLE001
        print(f"[agent-sessions] 关闭失败 session 时出错（忽略）: {exc}", flush=True)
