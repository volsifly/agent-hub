# -*- coding: utf-8 -*-
"""异步任务队列：发起即返回 task_id，后台 worker 执行，结果落 DB，可选回调。

- 状态机：pending → running → done / failed / cancelled；失败可重试（retrying）
- 任务与结果完整落 SQLite（tasks 表），服务重启时未完成任务自动恢复/标记
- 钩子：完成/失败时打终端日志（task_id、耗时、状态）；配置了回调 URL 则 POST 结果
"""
import asyncio
import json
import time
import traceback
import urllib.request
import uuid

from . import config, db, pipeline

_queue: asyncio.Queue[str] | None = None
_workers: list[asyncio.Task] = []
_running: dict[str, asyncio.Task] = {}   # task_id -> 正在执行的 asyncio.Task
_retry_timers: dict[str, asyncio.Task] = {}


def _log(msg: str) -> None:
    print(f"[task-queue] {msg}", flush=True)


# ---------- 对外 API ----------

def create_task(session_id: str, content: str,
                callback_url: str | None = None,
                attachment_tokens: list[str] | None = None,
                channel: str = "") -> dict:
    """创建任务并立即入队（同步落库，入 asyncio 队列）。返回任务快照。

    attachment_tokens：输入层附件（io_layers.save_upload 产出）的 token 列表，
    绑定到本任务后由 pipeline 在执行时关联消息并把路径写进任务说明。
    channel：入站渠道标识（web / dingtalk / wechat / api…），随任务透传给
    pipeline，让 user 与 assistant 消息都带上来源（共享会话下靠它区分/路由）。
    """
    task_id = uuid.uuid4().hex
    max_attempts = max(1, config.TASK_MAX_ATTEMPTS)
    db.insert_task(task_id, session_id, content, max_attempts,
                   callback_url or None, channel=channel)
    if attachment_tokens:
        db.bind_attachments_to_task(attachment_tokens, task_id)
    _enqueue(task_id)
    _log(f"任务已创建 task_id={task_id} session={session_id} attempts<={max_attempts}"
         + (f" attachments={len(attachment_tokens)}" if attachment_tokens else ""))
    return db.get_task(task_id)


def _cancel_pending_task(row: dict) -> bool:
    if row["status"] in ("done", "failed", "cancelled"):
        return False
    task_id = row["id"]
    timer = _retry_timers.pop(task_id, None)
    if timer:
        timer.cancel()
    runner = _running.get(task_id)
    if runner:
        runner.cancel()
    db.update_task(task_id, status="cancelled", error="用户停止", finished_at=db._now())
    return True


def _stop_runs(session_id: str, task_id: str | None = None) -> dict:
    from . import cli_agents, cli_breaker

    with cli_agents.run_lifecycle():
        cli_agents.cancel_pending_dispatches(session_id, task_id)
        tasks = ([db.get_task(task_id)] if task_id else db.get_unfinished_tasks(session_id))
        stopped_tasks = []
        for row in tasks:
            if row:
                cli_breaker.stop_task(row["id"])
                if _cancel_pending_task(row):
                    stopped_tasks.append(row["id"])
        task_message_id = tasks[0].get("message_id") if task_id and tasks[0] else None
        rows = db.get_runs_by_session(session_id, ("queued", "running", "stopping"))
        stopped_runs, stopping_runs = [], []
        # 先封住队列，再停止活进程；不触发该会话的其他排队项。
        for row in sorted(rows, key=lambda row: row["status"] != "queued"):
            owner = cli_agents.run_task_id(row)
            if task_id and owner != task_id and (
                    owner or not task_message_id or row["message_id"] != task_message_id):
                continue
            cli_breaker.stop_task(owner)
            if cli_agents.stop_run(row, "用户停止"):
                stopped_runs.append(row["id"])
            else:
                stopping_runs.append(row["id"])
        _log(f"会话 {session_id} 停止结果：任务 {stopped_tasks}，已停止 run {stopped_runs}，"
             f"未确认退出 run {stopping_runs}")
        return {"stopped_tasks": stopped_tasks, "stopped_runs": stopped_runs,
                "stopping_runs": stopping_runs}


def cancel_task(task_id: str) -> dict | None:
    """取消队列任务及其已提交的 CLI 执行。"""
    row = db.get_task(task_id)
    if not row:
        return None
    result = _stop_runs(row["session_id"], task_id)
    return {**db.get_task(task_id), "stopping_runs": result["stopping_runs"]}


def stop_session_tasks(session_id: str) -> dict:
    """停止调度会话的任务、排队执行及正在运行的 CLI。"""
    return _stop_runs(session_id)


def retry_task(task_id: str) -> dict | None:
    """手动重试（管理页用）：终态任务重置为 pending 并重新入队。

    终态（done/failed/cancelled）均可重试；attempts 保留累加计数，仅清空
    error/finished_at。pending/retrying/running 任务无需重试，原样返回。
    队列未启动（如测试环境）时只重置状态不入队。
    """
    row = db.get_task(task_id)
    if not row:
        return None
    if row["status"] not in ("done", "failed", "cancelled"):
        return row
    db.update_task(task_id, status="pending", error=None, finished_at=None)
    if _queue is not None:
        _enqueue(task_id)
    _log(f"任务手动重试 task_id={task_id}（已重新入队）")
    return db.get_task(task_id)


async def start() -> None:
    """服务启动：恢复中断任务 + 启动 worker。"""
    global _queue
    if _queue is not None:
        return
    _queue = asyncio.Queue()
    for row in db.get_unfinished_tasks():
        task_id = row["id"]
        if row["status"] == "running":
            # 上个进程中断的执行：结果未知，重新排队（attempts 已计入）
            _log(f"恢复中断任务 task_id={task_id}（原 running → pending）")
            db.update_task(task_id, status="pending", error=None)
        else:
            _log(f"恢复排队任务 task_id={task_id}（原 {row['status']}）")
        _enqueue(task_id)
    for i in range(max(1, config.TASK_WORKERS)):
        _workers.append(asyncio.create_task(_worker(i), name=f"task-worker-{i}"))
    _log(f"任务队列已启动：{len(_workers)} 个 worker")


async def stop() -> None:
    """服务关闭：停 worker，运行中的任务标记失败（进程即将退出）。"""
    for t in _workers:
        t.cancel()
    for t in list(_retry_timers.values()):
        t.cancel()
    for task_id, t in _running.items():
        t.cancel()
        db.update_task(task_id, status="failed", error="服务关闭，任务中断",
                       finished_at=db._now())
    if _workers:
        await asyncio.gather(*_workers, return_exceptions=True)
    _workers.clear()
    _retry_timers.clear()
    _running.clear()
    _queue = None


# ---------- 内部实现 ----------

def _enqueue(task_id: str) -> None:
    _queue.put_nowait(task_id)


def queue_backlog() -> int:
    """当前排队积压数（队列未启动返回 -1，供管理页展示）。"""
    return _queue.qsize() if _queue is not None else -1


def _schedule_retry(task_id: str, delay: float) -> None:
    async def _timer():
        await asyncio.sleep(delay)
        _retry_timers.pop(task_id, None)
        row = db.get_task(task_id)
        if row and row["status"] == "retrying":
            db.update_task(task_id, status="pending")
            _enqueue(task_id)
            _log(f"任务重新入队 task_id={task_id}（退避 {delay:.1f}s 结束）")

    _retry_timers[task_id] = asyncio.create_task(_timer())


async def _worker(worker_id: int) -> None:
    while True:
        task_id = await _queue.get()
        try:
            row = db.get_task(task_id)
            if not row or row["status"] not in ("pending",):
                continue  # 已取消/已由其他路径处理
            runner = asyncio.create_task(_execute(task_id, row))
            _running[task_id] = runner
            try:
                await runner
            finally:
                _running.pop(task_id, None)
        except asyncio.CancelledError:
            raise
        except Exception as exc:  # noqa: BLE001  worker 本身不许挂
            _log(f"worker-{worker_id} 执行异常 task_id={task_id}: {exc}")
            fresh = db.get_task(task_id)
            if fresh and fresh["status"] == "running":  # cancelled 不覆盖
                db.update_task(task_id, status="failed",
                               error=f"{type(exc).__name__}: {exc}",
                               finished_at=db._now())
                _fire_callback(task_id)
        finally:
            _queue.task_done()


async def _execute(task_id: str, row: dict) -> None:
    session_id = row["session_id"]
    content = row["content"]
    started_mono = time.monotonic()
    db.update_task(task_id, status="running", attempts=row["attempts"] + 1,
                   started_at=db._now(), error=None)

    async def emit(event: str, payload: dict) -> None:
        # 队列模式下无 SSE 流；进度已由 cli_agents 落 agent_runs 表，
        # 终端打印关键事件便于 observability
        if event == "message_saved":
            # 尽早把用户消息 id 挂到任务上，轮询方才能看到关联的执行记录
            db.update_task(task_id, message_id=payload["message_id"])
        elif event in ("run_started", "run_finished"):
            _log(f"task_id={task_id} {event}: {payload.get('agent')} "
                 f"status={payload.get('status', 'running')}")

    try:
        _, reply_id = await pipeline.handle_user_message(
            session_id, content, emit, task_id=task_id,
            channel=row.get("channel") or "")
        reply = db.get_message(reply_id)
        result_text = reply["content"] if reply else ""
        duration_ms = int((time.monotonic() - started_mono) * 1000)
        db.update_task(task_id, status="done", reply_message_id=reply_id,
                       result=result_text, duration_ms=duration_ms,
                       finished_at=db._now())
        _log(f"任务完成 task_id={task_id} 耗时 {duration_ms / 1000:.1f}s 状态=done")
        _fire_callback(task_id)
    except asyncio.CancelledError:
        duration_ms = int((time.monotonic() - started_mono) * 1000)
        db.update_task(task_id, status="cancelled", duration_ms=duration_ms,
                       error="被用户取消", finished_at=db._now())
        _log(f"任务取消 task_id={task_id} 耗时 {duration_ms / 1000:.1f}s 状态=cancelled")
        raise
    except Exception as exc:  # noqa: BLE001
        err = f"{type(exc).__name__}: {exc}"
        traceback.print_exc()
        duration_ms = int((time.monotonic() - started_mono) * 1000)
        fresh = db.get_task(task_id)
        attempts = fresh["attempts"] if fresh else row["attempts"] + 1
        if attempts < fresh["max_attempts"]:
            delay = config.TASK_RETRY_BACKOFF_SECONDS * (2 ** (attempts - 1))
            db.update_task(task_id, status="retrying", error=err,
                           duration_ms=duration_ms)
            _log(f"任务失败待重试 task_id={task_id} 第 {attempts}/"
                 f"{fresh['max_attempts']} 次，{delay:.1f}s 后重试：{err}")
            _schedule_retry(task_id, delay)
        else:
            db.update_task(task_id, status="failed", error=err,
                           duration_ms=duration_ms, finished_at=db._now())
            _log(f"任务最终失败 task_id={task_id} 耗时 {duration_ms / 1000:.1f}s "
                 f"状态=failed：{err}")
            _fire_callback(task_id)


def _fire_callback(task_id: str) -> None:
    """任务终态钩子：终端日志已在别处打；这里负责可选 HTTP 回调。

    回调地址优先取任务自身的 callback_url，其次全局 AGENT_HUB_CALLBACK_URL；
    都未配置则静默跳过，任何回调失败只记日志、不影响任务状态。
    """
    row = db.get_task(task_id)
    if not row:
        return
    url = row.get("callback_url") or config.AGENT_HUB_CALLBACK_URL
    if not url:
        return

    payload = {
        "task_id": task_id,
        "session_id": row["session_id"],
        "status": row["status"],
        "attempts": row["attempts"],
        "result": row.get("result"),
        "error": row.get("error"),
        "duration_ms": row.get("duration_ms"),
        "finished_at": row.get("finished_at"),
    }

    def _post() -> None:
        try:
            req = urllib.request.Request(
                url, data=json.dumps(payload, ensure_ascii=False).encode("utf-8"),
                headers={"Content-Type": "application/json"}, method="POST",
            )
            with urllib.request.urlopen(req, timeout=10) as resp:
                _log(f"回调已发送 task_id={task_id} url={url} http={resp.status}")
        except Exception as exc:  # noqa: BLE001
            _log(f"回调失败（不影响任务状态） task_id={task_id} url={url}: {exc}")

    asyncio.get_running_loop().run_in_executor(None, _post)
