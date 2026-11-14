# -*- coding: utf-8 -*-
"""事件总线：调度员是事件驱动的。

输入事件（用户消息、任务完成钩子、邮件、系统事件……）统一投递到本总线，
由事件消费者调用调度员处理；程序层不做任何信息过滤，所有事件全量送达调度员。
调度员自行判断"要不要回复用户"：
- 需要回复 → 产出输出事件（assistant 消息落库，前端经增量轮询可见）
- 仅当调度员自己判断无告知价值 → 回复以 [静默] 标记开头，处理结果不落库、不打扰用户

扩展新事件源（如邮件）：实现一个 source 协程，把外部内容转成 Event 投递即可，
处理逻辑无需改动。
"""
import asyncio
from dataclasses import dataclass, field
from typing import Any, Callable, Awaitable

from . import db

# 事件类型
USER_MESSAGE = "user_message"        # 用户在对话框输入
TASK_COMPLETED = "task_completed"    # CLI agent 执行完成钩子
EMAIL = "email"                      # 邮件（预留源，见 config EVENT_EMAIL_*）
SYSTEM = "system"                    # 系统事件（摸底完成等），是否播报由调度员判断

# 事件处理回调：由 server 启动时注入（避免循环依赖）
# 签名: async def handler(event: Event) -> None
_handler: Callable[[Any], Awaitable[None]] | None = None

_queue: asyncio.Queue["Event"] | None = None
_worker: asyncio.Task | None = None


@dataclass
class Event:
    type: str
    session_id: str
    payload: dict = field(default_factory=dict)

    def describe(self) -> str:
        """把事件转成给调度员看的自然语言描述。"""
        p = self.payload
        if self.type == USER_MESSAGE:
            # 共享会话下 session_id 不再含渠道前缀，兜底也不该猜成 web
            channel = (p.get("channel") or "").strip() or "unknown"
            return f"[输入事件: 用户消息 | 渠道: {channel}]\n用户说：{p.get('content', '')}"
        if self.type == TASK_COMPLETED:
            # 事件文本直接带会话归属：同一 CLI session 的多次事件可据此归组
            sid = str(p.get("cli_session_id") or "").strip()
            session_part = f"，会话 [session: {sid}]" if sid else ""
            return (
                f"[输入事件: 任务完成钩子]\n"
                f"任务 {p.get('task_id', '')} 已执行结束（agent={p.get('agent')}，"
                f"状态={p.get('status')}，退出码={p.get('exit_code')}，"
                f"耗时 {p.get('duration_ms', 0) / 1000:.1f}s{session_part}）。\n"
                f"原始任务：{p.get('task', '')}\n"
                f"执行输出节选：\n{p.get('output_tail', '')}"
                + (f"\n本次用量增量：{p['quota_delta']}" if p.get("quota_delta") else "")
            )
        if self.type == EMAIL:
            return (f"[输入事件: 邮件]\n发件人：{p.get('from', '')}\n"
                    f"主题：{p.get('subject', '')}\n正文：{p.get('body', '')[:2000]}")
        if self.type == SYSTEM:
            head = f"事件「{p.get('event_name', '')}」（渠道 {p.get('channel', '')}"
            if p.get("source"):
                head += f"，来源 {p['source']}"
            return (f"[输入事件: 系统事件]\n{head}）\n内容：{p.get('content', '')[:4000]}")
        return f"[输入事件: {self.type}]\n{p}"


def set_handler(handler: Callable[[Event], Awaitable[None]]) -> None:
    """注册事件处理器（server 启动时调用一次）。"""
    global _handler
    _handler = handler


async def emit(event: Event) -> None:
    """投递一个输入事件。"""
    if _queue is None:
        # 总线未启动时直接同步处理（如单测场景），保证不丢事件
        if _handler:
            await _handler(event)
        return
    await _queue.put(event)
    print(f"[events] 事件入队: {event.type} session={event.session_id}", flush=True)


async def _worker() -> None:
    while True:
        event = await _queue.get()
        print(f"[events] 开始处理事件: {event.type} session={event.session_id}", flush=True)
        try:
            if _handler:
                await _handler(event)
            print(f"[events] 事件处理完成: {event.type}", flush=True)
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001  消费者不许挂
            print(f"[events] 事件处理异常 {event.type}: {exc}", flush=True)
        finally:
            _queue.task_done()


async def start() -> None:
    global _queue, _worker
    if _queue is not None:
        return
    _queue = asyncio.Queue()
    _worker = asyncio.create_task(_worker(), name="event-worker")
    print("[events] 事件总线已启动", flush=True)


async def stop() -> None:
    global _queue, _worker
    if _worker is not None:
        _worker.cancel()
        try:
            await _worker
        except asyncio.CancelledError:
            pass
    _worker = None
    _queue = None


# ---------- 内置事件源 ----------

async def email_source_loop() -> None:
    """邮件事件源（预留）。

    配置 EVENT_EMAIL_IMAP_HOST / EVENT_EMAIL_USER / EVENT_EMAIL_PASS 后可接入
    IMAP 收件轮询；未配置时本协程直接结束，不占用资源。
    """
    if not getattr(__import__("app.config", fromlist=["x"]).EVENT_EMAIL_IMAP_HOST, "strip", lambda: "")():
        print("[events] 邮件源未配置（EVENT_EMAIL_IMAP_HOST 为空），已禁用", flush=True)
        return
    # 接入点：在此实现 IMAP 轮询，把新邮件转为 Event(EMAIL) 投递。
    # stdlib imaplib 即可实现，留待实际邮箱配置就绪后启用。
    print("[events] 邮件源已配置但轮询实现为预留接口，暂未启用", flush=True)


# ---------- 给 task_queue 等模块的便捷封装 ----------

async def emit_task_completed(summary: dict, task_id: str | None = None,
                              session_id: str = "default",
                              quota_before: dict | None = None) -> None:
    """CLI agent 执行完成钩子 → 投递任务完成事件。

    钩子处理前再采一次用量快照，与派发前的快照算增量摘要（quota_delta），
    放进事件上下文供调度员汇报；采集失败仅缺失该字段，不影响事件投递。
    """
    from . import quota as quota_mod

    quota_delta = None
    try:
        quota_after = await quota_mod.take_quota_snapshot()
        quota_delta = quota_mod.format_quota_delta(quota_before, quota_after)
    except Exception as exc:  # noqa: BLE001
        print(f"[events] 用量快照失败（忽略）: {exc}", flush=True)
    await emit(Event(
        type=TASK_COMPLETED,
        session_id=session_id,
        payload={
            "task_id": task_id or "",
            "agent": summary.get("agent"),
            "label": summary.get("label"),
            "status": summary.get("status"),
            "exit_code": summary.get("exit_code"),
            "duration_ms": summary.get("duration_ms"),
            "task": summary.get("task", ""),
            "output_tail": (summary.get("output") or "")[-3000:],
            "cwd": summary.get("cwd"),
            "run_id": summary.get("run_id"),
            "quota_delta": quota_delta,
        },
    ))


def get_recent_messages_after(after_id: int, session_id: str, limit: int = 50):
    """增量拉取（供 API 用）：某 session 中 id > after_id 的消息。"""
    return db.get_messages_after(after_id, session_id, limit)
