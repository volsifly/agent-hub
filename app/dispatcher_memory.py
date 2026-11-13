# -*- coding: utf-8 -*-
"""调度员跨轮记忆（AgentScope 原生消息历史，自动带入上下文）。

目标：每轮事件处理时，把最近对话作为**真实消息历史**（AgentScope Msg）放进
调度员的 AgentState.context，随模型输入自动带上——不再依赖系统提示文本注入，
也不需要调度员调用 read_chat_history 工具自己找历史。

机制（持久化 + 复用 + 写回）：
- 进程内持久记忆：模块级 `_MEMORIES[session_id]` 复用同一个记忆列表，跨请求存活；
  每轮事件结束后 `record_round` 把本轮 UserMsg 文本与调度员回复写回记忆（write-back），
  下一轮事件自动带上下文。
- DB 预加载（冷启动 / 进程重启后记忆为空时）：从 messages 表预加载最近 N 条
  （N = HISTORY_AUTO_CONTEXT_MAX_MESSAGES，默认 30）用户/助手纯文本消息，
  格式与 read_chat_history 输出一致（`[时间 | 渠道:xx] 角色: 内容`），
  渠道标识保留，便于跨渠道区分。
- 每次构建 agent 时经 `build_context_messages` 把记忆**浅拷贝**进全新的
  AgentState.context：记忆里只存干净文本（用户消息/最终回复），ReAct 的思考与
  工具调用记录（agent_runs 表）永远不会污染记忆；持久事实源仍是 DB，
  进程重启后从 DB 重新预加载。
- 任何 DB 异常只记日志返回空记忆，绝不阻塞事件流。
"""
import sqlite3

from agentscope.message import AssistantMsg, Msg, UserMsg

from . import config, db

# 进程内持久记忆：session_id -> 最近 N 条纯文本 UserMsg/AssistantMsg（旧→新）
_MEMORIES: dict[str, list[Msg]] = {}

_CONTENT_TRUNCATE = 500  # 与 read_chat_history / 旧系统提示注入一致的截断长度


def _max_messages() -> int:
    """记忆保留条数（HISTORY_AUTO_CONTEXT_MAX_MESSAGES），异常时回退 30。"""
    try:
        n = int(config.HISTORY_AUTO_CONTEXT_MAX_MESSAGES)
    except (TypeError, ValueError):
        return 30
    return max(0, n)


def _enabled() -> bool:
    """跨轮记忆总开关：HISTORY_AUTO_CONTEXT_ENABLED 且条数 > 0。"""
    return memory_enabled()


def memory_enabled() -> bool:
    """跨轮记忆是否启用（供外部检查；总开关打开且条数 > 0）。"""
    return bool(getattr(config, "HISTORY_AUTO_CONTEXT_ENABLED", True)) and _max_messages() > 0


def _format_history_row(m: dict) -> str:
    """messages 表行 → 带「时间 | 渠道」前缀的历史文本（与 read_chat_history 一致）。

    只保留纯文本（用户消息与调度员回复的最终文本）；思考过程与工具调用在
    agent_runs 表，天然不进记忆。
    """
    who = "用户" if m.get("role") == "user" else "调度助手"
    # 所有渠道共享同一会话，记忆里必须标出来源渠道，调度员才能区分
    ch = (m.get("channel") or "").strip() or "unknown"
    content = " ".join((m.get("content") or "").split())
    if len(content) > _CONTENT_TRUNCATE:
        content = content[:_CONTENT_TRUNCATE] + "…"
    return f"[{m.get('created_at', '')} | 渠道:{ch}] {who}: {content}"


def _seed_from_db(session_id: str, exclude_message_id: int | None,
                  limit: int) -> list[Msg]:
    """从 messages 表预加载最近 limit 条用户/助手消息为 Msg 历史列表（旧→新）。

    exclude_message_id：当前触发消息自身的 id（已落库），排除避免与本轮
    reply() 输入重复。
    """
    rows = db.get_recent_messages(session_id, limit + 1)
    rows = [r for r in rows
            if r.get("role") in ("user", "assistant")
            and (exclude_message_id is None or r["id"] != exclude_message_id)]
    rows = rows[-limit:]
    msgs: list[Msg] = []
    for r in rows:
        text = _format_history_row(r)
        if r.get("role") == "user":
            msgs.append(UserMsg("user", text))
        else:
            msgs.append(AssistantMsg("dispatcher", text))
    return msgs


def get_memory(session_id: str,
               exclude_message_id: int | None = None) -> list[Msg]:
    """取会话的持久记忆列表（跨请求复用）；为空时从 DB 预加载最近 N 条。

    返回的是**持久列表本体**（调用方据此追加）；构建模型输入请用
    `build_context_messages`（返回拷贝）。总开关关闭时返回空列表且不落缓存
    （重新开启后下次访问会重新从 DB 预加载）。DB 异常只记日志返回空列表。
    """
    if not _enabled():
        return []
    mem = _MEMORIES.get(session_id)
    if mem is None:
        limit = _max_messages()
        if limit <= 0:
            mem = []
        else:
            try:
                mem = _seed_from_db(session_id, exclude_message_id, limit)
            except sqlite3.Error as exc:
                print(f"[dispatcher_memory] 记忆预加载失败（本轮无历史，忽略）: "
                      f"{type(exc).__name__}: {exc}", flush=True)
                mem = []
        _MEMORIES[session_id] = mem
    return mem


def build_context_messages(session_id: str,
                           exclude_message_id: int | None = None) -> list[Msg]:
    """为一次事件处理构建 AgentState.context 的种子消息（浅拷贝）。

    浅拷贝的原因：Agent 会在自己的 state.context 上追加本轮 ReAct 消息
    （思考/工具调用/最终回复），拷贝保证这些运行时记录不会写回持久记忆。
    """
    return list(get_memory(session_id, exclude_message_id=exclude_message_id))


def record_round(session_id: str, user_text: str, reply_text: str) -> None:
    """本轮事件结束后的写回：把本轮 UserMsg 文本与调度员回复追加进持久记忆。

    - user_text：本轮交给调度员的输入事件文本（用户消息事件的文本自带
      「渠道: xx」标识；钩子/外部事件文本自带事件名与来源）；
    - reply_text：调度员本轮最终回复（[静默] 回复也如实记录，
      便于下一轮想起自己当时的判断）。
    两侧文本按 _CONTENT_TRUNCATE 截断（与 read_chat_history / 预加载条目一致，
    记忆体量有界）。超出 HISTORY_AUTO_CONTEXT_MAX_MESSAGES 时从最旧开始裁剪。
    开关关闭时为 no-op；调用方已做异常隔离。
    """
    if not _enabled():
        return

    def _cap(text: str) -> str:
        text = (text or "").strip()
        if len(text) > _CONTENT_TRUNCATE:
            text = text[:_CONTENT_TRUNCATE] + "…"
        return text

    mem = get_memory(session_id)
    user_capped, reply_capped = _cap(user_text), _cap(reply_text)
    if user_capped:
        mem.append(UserMsg("user", user_capped))
    if reply_capped:
        mem.append(AssistantMsg("dispatcher", reply_capped))
    limit = _max_messages()
    if limit > 0 and len(mem) > limit:
        del mem[:len(mem) - limit]


def reset(session_id: str | None = None) -> None:
    """清空进程内记忆（下次访问重新从 DB 预加载）；测试 / 运维用。"""
    if session_id is None:
        _MEMORIES.clear()
    else:
        _MEMORIES.pop(session_id, None)
