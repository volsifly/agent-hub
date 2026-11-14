# -*- coding: utf-8 -*-
"""FastAPI 服务：异步任务接口 + 历史查询 + 事件驱动调度 + 静态页面。

对话走 POST /api/tasks（202 即返回，后台执行），聊天永远不被任务阻塞。
调度员事件驱动：用户消息、任务完成钩子、邮件等都是输入事件。
"""
import asyncio
import json
from contextlib import asynccontextmanager

import httpx
from fastapi import FastAPI, File, Form, Request, UploadFile
from pathlib import Path
from fastapi.responses import FileResponse, JSONResponse, RedirectResponse, StreamingResponse
from pydantic import BaseModel

from . import agent_profiles, config, db, dingtalk, events, orchestrator, pipeline, profile_sessions, scheduler, settings, task_queue, wechat


def _safe_sync_profile_sessions() -> None:
    """启动时摸底历史 session 同步：异常只打日志，绝不影响服务启动。"""
    try:
        profile_sessions.sync_profile_sessions()
    except Exception as exc:  # noqa: BLE001
        print(f"[profile-sessions] 启动同步失败（忽略）: {exc}", flush=True)

db.init_db()
from . import workspaces
workspaces.sync_from_memory(config.MEMORY_PATH)
settings.load()  # data/settings.json 覆盖 .env/默认值（settings.json > .env > 默认）


@asynccontextmanager
async def lifespan(app: FastAPI):
    config.WORKSPACE_DIR.mkdir(parents=True, exist_ok=True)
    orchestrator.ensure_memory_file()
    await task_queue.start()
    events.set_handler(pipeline.handle_event)
    await events.start()
    # 启动对账（兜底，文件信号驱动）：把"钩子已不可能回来（runner 心跳失联/
    # 派发未完成/超时上界已过）但台账仍 running"的残留 run 置 interrupted、
    # 从 .exit.json 完成标记文件收尾 hook 未送达的 run、拉起卡住的排队 run；
    # interrupted 逐条作为系统事件上报（走既有事件入口链路，不静默）。
    from . import cli_agents
    try:
        report = cli_agents.reconcile_stale_runs()
        for run_id in report["interrupted"]:
            row = db.get_run(run_id) or {}
            await events.emit(events.Event(
                type=events.SYSTEM, session_id=config.SHARED_SESSION_ID,
                payload={
                    "event_name": "agent_interrupted", "channel": "agent_hook",
                    "source": "startup_reconcile",
                    "content": f"启动对账：run#{run_id}（{row.get('agent_name')}）"
                               f"钩子已不可能回来但台账仍 running，已标记 interrupted。"
                               f"任务：{(row.get('task') or '')[:200]}",
                    "run_id": run_id, "agent": row.get("agent_name"),
                }))
        if report["interrupted"] or report["finalized"] or report["promoted"]:
            print(f"[server] 启动对账完成: {report}", flush=True)
    except Exception as exc:  # noqa: BLE001  对账失败不影响服务启动
        print(f"[server] 启动对账失败（忽略）: {type(exc).__name__}: {exc}",
              flush=True)
    agent_profiles.start_background_survey()
    # 定时任务调度器（cron / 固定间隔；command + agent 两类，重启自动恢复）
    await scheduler.start()
    # 用量快照自动清理（默认每 6 小时，保留 7 天；失败只记日志不影响服务）
    from . import quota
    quota.start_cleanup_task()
    # 摸底历史 session 纳入管理：后台幂等同步（不阻塞启动，失败不影响服务）
    asyncio.get_running_loop().run_in_executor(
        None, lambda: _safe_sync_profile_sessions())
    email_task = asyncio.create_task(events.email_source_loop())
    # 钉钉通道（凭据未配置时内部自动禁用，不影响本地交互）
    dingtalk_task = asyncio.create_task(dingtalk.start())
    # 微信通道（默认禁用、桥接已备好但不启用；启用前需配好接入层，见 app/wechat.py）
    wechat_task = asyncio.create_task(wechat.start())
    reconcile_task = asyncio.create_task(cli_agents.reconcile_runs_periodically())
    try:
        yield
    finally:
        reconcile_task.cancel()
        await asyncio.gather(reconcile_task, return_exceptions=True)
    wechat_task.cancel()
    await wechat.stop()
    dingtalk_task.cancel()
    await dingtalk.stop()
    email_task.cancel()
    await agent_profiles.stop_background_survey()
    await scheduler.stop()
    from . import quota
    await quota.stop_cleanup_task()
    await events.stop()
    await task_queue.stop()


app = FastAPI(title="小满（Xiaoman）", lifespan=lifespan)

# 小满管理页面（/admin）：轻量单页界面，挂在同一端口下，详见 app/admin.py
from . import admin as _admin
app.include_router(_admin.router)


class TaskRequest(BaseModel):
    session_id: str = "default"
    content: str
    callback_url: str | None = None  # 可选：per-task 回调地址


@app.get("/")
async def index():
    return FileResponse(config.BASE_DIR / "static" / "index.html",
                        headers={"Cache-Control": "no-store"})


@app.get("/settings")
async def settings_page(request: Request):
    # 页面 JS 是内联的，浏览器缓存整份 HTML 会加载旧脚本；禁止缓存保证刷新即生效。
    return RedirectResponse(url="/admin" + (("?" + request.url.query) if request.url.query else "") + "#settings", status_code=307)


@app.get("/index.html")
async def index_page():
    return FileResponse(config.BASE_DIR / "static" / "index.html",
                        headers={"Cache-Control": "no-store"})


# 小满形象 icon（源图 assets/xiaoman.jpg）：PNG 兜底 + 触摸图标
async def _serve_icon(name: str, media_type: str):
    return FileResponse(config.BASE_DIR / "static" / name,
                        media_type=media_type,
                        headers={"Cache-Control": "public, max-age=86400"})


@app.get("/favicon.ico")
async def favicon_ico():
    return await _serve_icon("favicon.ico", "image/x-icon")


@app.get("/favicon-32.png")
async def favicon_32():
    return await _serve_icon("favicon-32.png", "image/png")


@app.get("/favicon-64.png")
async def favicon_64():
    return await _serve_icon("favicon-64.png", "image/png")


@app.get("/apple-touch-icon.png")
async def apple_touch_icon():
    return await _serve_icon("apple-touch-icon.png", "image/png")


@app.get("/api/agents")
async def list_agents():
    specs = config.get_agent_specs()
    return {
        "agents": [
            {"name": name, "label": spec["label"], "description": spec["description"],
             "enabled": config.agent_enabled(name)}
            for name, spec in specs.items()
        ],
        "llm_configured": config.llm_configured(),
        "llm_model": config.LLM_MODEL or None,
        "timeout_seconds": config.CLI_TIMEOUT_SECONDS,
        # 上传限制（前端上传按钮据此提示/预校验，实际校验以后端为准）
        "upload_max_mb": config.MAX_UPLOAD_MB,
        "upload_allowed_exts": sorted(config.UPLOAD_ALLOWED_EXTS),
    }


@app.get("/api/quota")
async def get_quota():
    """两套餐当前用量（结构化）；面板不可达时对应字段为 null。"""
    from . import quota
    snapshot = await quota.get_quota_snapshot()
    return {"glm": (snapshot or {}).get("glm"),
            "codex": (snapshot or {}).get("codex"),
            "collected_at": (snapshot or {}).get("collected_at"),
            "available": snapshot is not None and bool(
                (snapshot or {}).get("glm") or (snapshot or {}).get("codex"))}


@app.post("/api/quota/cleanup")
async def quota_cleanup(vacuum: bool = False):
    """手动触发用量快照清理：删除超过保留期的明细行，返回删除数量。

    幂等且并发安全（与后台定时任务共用同一把锁，串行执行）；
    失败返回 ok=false 但不影响服务。
    """
    from . import quota
    return await quota.cleanup_expired(force_vacuum=vacuum)


# ---------- 外部事件推送（POST /api/events，说明页 /docs/event-api） ----------

class EventPushRequest(BaseModel):
    event_name: str                      # 事件名字（必填）
    content: str                         # 事件内容（必填）
    channel: str = "api"                 # 推送来源渠道（web/dingtalk/email/api…）
    type: str = "system"                 # 内部事件类型，默认 system
    source: str | None = None            # 可选：更细的来源标识
    timestamp: float | str | None = None  # 可选：epoch 秒或 ISO 字符串，缺省用服务端时间
    session_id: str = "default"          # 归属会话（事件处理与回执落库用）
    payload: dict | None = None          # 可扩展原始负载
    metadata: dict | None = None         # 可扩展元数据


def _normalize_timestamp(value) -> str:
    """timestamp 接受 epoch 秒（int/float）或 ISO 字符串，统一转本地 ISO；非法用当前时间。"""
    from datetime import datetime
    if isinstance(value, (int, float)) and value > 0:
        try:
            return datetime.fromtimestamp(float(value)).isoformat(timespec="seconds")
        except (ValueError, OverflowError, OSError):
            pass
    if isinstance(value, str) and value.strip():
        try:
            return datetime.fromisoformat(value.strip()).isoformat(timespec="seconds")
        except ValueError:
            pass
    return db._now()


def _agent_session_id_of(payload: dict) -> str:
    """从事件 payload 提取 agent 侧会话 id（codex thread/rollout uuid、ACP session id、
    codebuddy 会话 id 等）。别名统一归一到 cli_session_id 字段：
    优先级 cli_session_id > thread_id > thread-id > agent_session_id。"""
    for key in ("cli_session_id", "thread_id", "thread-id", "agent_session_id"):
        value = (payload or {}).get(key)
        if isinstance(value, str) and value.strip():
            return value.strip()
    return ""


# agent 完成通知的事件名约定：命中即映射为内部 task_completed 事件
AGENT_COMPLETION_EVENT_NAMES = {"task_completed", "agent_completed", "agent_done",
                                "agent_finish", "agent_finished", "agent_hook",
                                "hook_completed"}


def _resolve_event_type(event_name: str, event_type: str) -> str:
    """事件名约定路由：未显式指定 type（或默认 system）时，agent 完成通知类
    事件名自动映射为 task_completed，走任务完成汇报链路。"""
    if event_type and event_type != "system":
        return event_type
    if event_name.strip().lower() in AGENT_COMPLETION_EVENT_NAMES:
        return events.TASK_COMPLETED
    return event_type or "system"


@app.post("/api/events")
async def push_event(req: EventPushRequest):
    """通用事件消息推送：校验 → event_logs 落库 → 投入既有事件总线（与 system 事件同链路）。

    返回 {ok, event_id, status, session_id}；字段校验失败统一 400 + {"ok": false, "error": ...}。
    """
    event_name = (req.event_name or "").strip()
    content = (req.content or "").strip()
    channel = (req.channel or "").strip() or "api"
    event_type = (req.type or "system").strip() or "system"
    source = (req.source or "").strip()
    # 所有事件都汇入共享会话；渠道来源仍用 req.channel 显式标识
    session_id = config.SHARED_SESSION_ID
    # agent 侧会话 id：直接从 payload 解析（源头回报），服务端不再回查会话文件
    agent_session_id = _agent_session_id_of(req.payload or {})
    # 基本校验（长度限制，统一错误响应）
    if not event_name:
        return JSONResponse({"ok": False, "error": "event_name 不能为空"}, status_code=400)
    if len(event_name) > 100:
        return JSONResponse({"ok": False, "error": "event_name 超长（≤100 字符）"}, status_code=400)
    if not content:
        return JSONResponse({"ok": False, "error": "content 不能为空"}, status_code=400)
    if len(content) > 20000:
        return JSONResponse({"ok": False, "error": "content 超长（≤20000 字符）"}, status_code=400)
    if len(channel) > 40 or len(event_type) > 40 or len(source) > 120 or len(session_id) > 120:
        return JSONResponse({"ok": False, "error": "channel/type/source/session_id 超长"}, status_code=400)
    if req.type and event_type not in {events.USER_MESSAGE, events.TASK_COMPLETED,
                                       events.EMAIL, events.SYSTEM}:
        return JSONResponse({"ok": False,
                             "error": f"不支持的 type：{event_type}（可选 user_message/task_completed/email/system）"},
                            status_code=400)

    created_at = _normalize_timestamp(req.timestamp)
    event_type = _resolve_event_type(event_name, event_type)
    metadata = {}
    if req.payload:
        metadata["payload"] = req.payload
    if req.metadata:
        metadata["metadata"] = req.metadata

    # 1. 接收即落库（event_logs，含 event_name/content/channel，可查可审计）
    event_id = db.insert_event_log(
        event_name=event_name, event_type=event_type, channel=channel,
        content=content, source=source, session_id=session_id,
        metadata=json.dumps(metadata, ensure_ascii=False), created_at=created_at,
    )
    # 2. 转成内部 Event 走既有事件总线（pipeline.handle_event 消费，与 system 事件同链路）。
    #    payload 扁平且键恒定：event_id/event_name/content/channel/source/timestamp +
    #    payload/metadata（原始 dict 原样存放，空则空 dict，不二次嵌套、不丢字段），
    #    消费端（pipeline 播报/汇报）出队时可稳定读取。
    payload_out = {"event_id": event_id, "event_name": event_name,
                   "channel": channel, "source": source, "content": content,
                   "timestamp": created_at,
                   "payload": dict(req.payload or {}),
                   "metadata": dict(req.metadata or {})}
    if event_type == events.TASK_COMPLETED:
        # agent hook 完成通知：payload 字段提升到事件顶层，供完成汇报链路
        # （events.Event.describe / pipeline 汇报模板）直接读取；
        # output/output_tail 双写兼容内部 summary 与 hook 两种风格
        hook = dict(req.payload or {})
        # 别名归一：codex notify/app-server 的 thread_id 统一映射为 cli_session_id，
        # 台账（agent_runs）与复用表（agent_sessions）据此直接落库，免回查会话文件
        if agent_session_id:
            hook.setdefault("cli_session_id", agent_session_id)
        out = hook.get("output") or hook.get("output_tail") or ""
        hook.setdefault("output_tail", out[-3000:])
        hook.setdefault("output", out)
        hook.setdefault("agent", source or "")
        hook.setdefault("task_id", "")
        hook.setdefault("duration_ms", 0)  # describe() 会做 /1000，缺省兜 0 防 None 崩溃
        payload_out.update(hook)
    await events.emit(events.Event(
        type=event_type, session_id=session_id, payload=payload_out,
    ))
    print(f"[events] 外部事件已接收 id={event_id} name={event_name} "
          f"channel={channel} session={session_id} cli_session={agent_session_id}",
          flush=True)
    return {"ok": True, "event_id": event_id, "status": "accepted",
            "type": event_type, "channel": channel, "session_id": session_id,
            "cli_session_id": agent_session_id, "received_at": created_at}


@app.get("/api/events")
async def list_events(limit: int = 50, event_name: str | None = None):
    """最近的推送事件记录（新→旧），供排查与展示。"""
    limit = max(1, min(limit, 200))
    rows = db.list_event_logs(limit=limit, event_name=event_name)
    return {"total_shown": len(rows), "limit": limit,
            "event_name": event_name, "events": rows}


@app.get("/docs/event-api")
async def event_api_docs_page():
    """事件接口说明页（中文文档，风格与 /settings 一致）。"""
    return FileResponse(config.BASE_DIR / "static" / "event-api.html",
                        headers={"Cache-Control": "no-store"})


@app.get("/api/history")
async def history(session_id: str = "default", limit: int | None = None,
                  before_id: int | None = None):
    if limit is None and before_id is None:
        return {"session_id": session_id,
                "messages": _with_attachments(db.get_history(session_id))}
    page_size = 30 if limit is None else max(1, min(limit, 500))
    rows, has_more = db.get_history_page(session_id, page_size, before_id)
    return {"session_id": session_id, "messages": _with_attachments(rows),
            "has_more": has_more, "next_before_id": rows[0]["id"] if has_more else None}


@app.get("/api/messages")
async def messages_after(session_id: str = "default", after_id: int = 0, limit: int = 50):
    """增量拉取新消息（含关联执行记录与附件）——前端轮询事件产出用。"""
    msgs = _with_attachments(db.get_messages_after(after_id, session_id, limit))
    return {"session_id": session_id, "after_id": after_id, "messages": msgs}


@app.get("/api/stream")
async def message_stream(request: Request, session_id: str = "default", after_id: int = 0):
    """SSE 实时推送新消息（web 前端用 EventSource 订阅，替代定时轮询）。

    实现取的是"服务端代劳的增量检查"：每秒查一次 db 增量（在线程池，不阻塞事件
    循环），有新消息立即以 SSE 事件下发——客户端体感即"推送"，且没有跨线程
    消息总线的复杂性（db.insert_message 的调用点分散在异步/同步多种上下文）。
    EventSource 断线自动重连（同 URL 旧 after_id 重投，前端按消息 id 去重兜底）；
    每约 15s 发一行注释心跳防中间层断开空闲连接。
    """
    async def gen():
        last = after_id
        ticks = 0
        while True:
            try:
                msgs = await asyncio.to_thread(
                    lambda: _with_attachments(
                        db.get_messages_after(last, session_id, 50)))
                for m in msgs:
                    last = max(last, m["id"])
                    yield f"id: {m['id']}\ndata: {json.dumps(m, ensure_ascii=False)}\n\n"
            except Exception as exc:  # 单连接读取失败不断流
                print(f"[stream] 增量读取失败（忽略）: {type(exc).__name__}: {exc}",
                      flush=True)
            if ticks % 15 == 14:
                yield ": ping\n\n"
            ticks += 1
            try:
                if await request.is_disconnected():
                    return
            except Exception:
                return
            await asyncio.sleep(1)

    return StreamingResponse(gen(), media_type="text/event-stream",
                             headers={"Cache-Control": "no-store",
                                      "X-Accel-Buffering": "no"})


# ---------- 异步任务队列 API ----------

def _with_attachments(messages: list[dict]) -> list[dict]:
    """每条消息附上 attachments 列表（输出层：Web 渠道据此渲染下载链接）。"""
    from . import io_layers
    for m in messages:
        m["attachments"] = [io_layers.Attachment(**{
            k: r[k] for k in ("token", "orig_name", "mime", "size", "local_path",
                              "channel", "direction", "message_id")}).to_api()
            for r in db.attachments_for_message(m["id"])]
    return messages


def _task_view(row: dict, include_runs: bool = True,
               attachments: list[str] | None = None) -> dict:
    """tasks 行 → API 出参（附上本次尝试的 agent_runs 与附件 tokens）。"""
    out = dict(row)
    out["runs"] = db.get_runs_for_message(row["message_id"]) \
        if include_runs and row.get("message_id") else []
    if attachments is not None:
        out["attachment_tokens"] = attachments
    return out


@app.post("/api/tasks", status_code=202)
async def create_task(req: TaskRequest):
    content = (req.content or "").strip()
    if not content:
        return JSONResponse({"error": "消息不能为空"}, status_code=400)
    # 小满的设计：所有渠道共享同一会话；渠道来源用 channel 显式标识
    row = task_queue.create_task(config.SHARED_SESSION_ID, content, req.callback_url,
                                 channel="web")
    return _task_view(row)


@app.post("/api/tasks/upload", status_code=202)
async def create_task_with_files(session_id: str = Form("default"),
                                 content: str = Form(""),
                                 callback_url: str | None = Form(None),
                                 files: list[UploadFile] | None = File(None)):
    """Web 输入侧（multipart/form-data）：文本 + 附件上传，附件经输入层落盘。

    附件元数据走 io_layers.save_upload（清洗/白名单/大小上限），任务创建时绑定，
    pipeline 会把绝对路径写进派发给 CLI agent 的任务说明。
    """
    from . import io_layers
    content = (content or "").strip()
    if not content and not files:
        return JSONResponse({"error": "消息与附件至少提供一项"}, status_code=400)
    tokens: list[str] = []
    for f in files or []:
        try:
            data = await f.read()
            att = io_layers.save_upload(data, f.filename, channel="web",
                                        mime=f.content_type)
            tokens.append(att.token)
        except ValueError as exc:
            return JSONResponse({"error": f"{f.filename}: {exc}"}, status_code=400)
    row = task_queue.create_task(config.SHARED_SESSION_ID, content, callback_url,
                                 attachment_tokens=tokens or None, channel="web")
    return _task_view(row, attachments=tokens)


@app.get("/files/{token}")
async def download_attachment(token: str):
    """Web 输出侧附件下载：token 查库定位本机文件，天然防目录穿越。"""
    from . import io_layers
    att = io_layers.get_attachment_by_token(token)
    if not att:
        return JSONResponse({"error": "附件不存在"}, status_code=404)
    path = Path(att.local_path)
    if not path.is_file():
        return JSONResponse({"error": "附件文件已不存在"}, status_code=410)
    return FileResponse(path, filename=att.orig_name, media_type=att.mime)


@app.get("/api/tasks/unfinished")
async def unfinished_tasks(session_id: str | None = None):
    """未到终态的任务列表：前端刷新后据此恢复任务卡片并继续轮询。"""
    rows = db.get_unfinished_tasks(session_id)
    return {"session_id": session_id, "tasks": [_task_view(r) for r in rows]}


@app.get("/api/tasks/{task_id}")
async def get_task(task_id: str):
    row = db.get_task(task_id)
    if not row:
        return JSONResponse({"error": "任务不存在"}, status_code=404)
    return _task_view(row)


@app.get("/api/tasks")
async def list_tasks(session_id: str | None = None, limit: int = 50, offset: int = 0):
    limit = max(1, min(limit, 200))
    offset = max(0, offset)
    rows = db.list_tasks(session_id, limit, offset)
    return {"total_shown": len(rows), "limit": limit, "offset": offset,
            "session_id": session_id, "tasks": [_task_view(r) for r in rows]}


@app.delete("/api/tasks/{task_id}")
async def cancel_task(task_id: str):
    row = task_queue.cancel_task(task_id)
    if not row:
        return JSONResponse({"error": "任务不存在"}, status_code=404)
    return {**_task_view(row), "stopping_runs": row.get("stopping_runs", [])}


# ---------- Agent session 管理（复用台账） ----------

@app.get("/api/agent_sessions")
async def list_agent_sessions(status: str | None = None, agent: str | None = None,
                              limit: int = 50):
    """CLI agent session 复用台账（默认只看 active；status=空 返回全部）。"""
    limit = max(1, min(limit, 200))
    rows = db.list_agent_sessions(status=status, agent=agent, limit=limit)
    return {"total_shown": len(rows), "limit": limit,
            "status": status, "agent": agent, "sessions": rows}


@app.get("/api/agent_sessions/{session_row_id}")
async def get_agent_session(session_row_id: int):
    row = db.get_agent_session(session_row_id)
    if not row:
        return JSONResponse({"error": "session 不存在"}, status_code=404)
    return row


@app.post("/api/agent_sessions/{session_row_id}/close")
async def close_agent_session(session_row_id: int):
    """显式关闭 session：此后派发不再复用（CLI 侧上下文被弃用）。"""
    row = db.close_agent_session(session_row_id, reason="closed_by_api")
    if not row:
        return JSONResponse({"error": "session 不存在"}, status_code=404)
    return row


class StopSessionRequest(BaseModel):
    cli_session_id: str
    reason: str | None = None


@app.post("/api/agent_sessions/stop")
async def stop_agent_session(req: StopSessionRequest):
    """停止某 CLI session 正在运行的执行，确认退出后置 terminated。

    排队中的后续 run 会随即自动开始执行。
    """
    from . import cli_agents
    reason = req.reason or "用户变更内容，已停止"
    stopped = cli_agents.stop_cli_session(req.cli_session_id, reason=reason)
    return {"cli_session_id": req.cli_session_id, "stopped_run_ids": stopped,
            "stopped": bool(stopped), "reason": reason,
            "stopping_run_ids": [row["id"] for row in
                                 db.get_running_runs_by_cli_session(req.cli_session_id)
                                 if row["status"] == "stopping"]}


# ---------- 设置（读取/保存/测试连接） ----------

async def _restart_dingtalk_channel() -> None:
    """钉钉配置变更后重连通道：stop → 重置 enabled → start（未配置时 start 内部自动禁用）。

    重连失败（网络/代理等）不影响保存结果，配置下次启动或再次保存时生效。
    """
    await dingtalk.stop()
    channel = dingtalk.get_channel()
    channel.enabled = config.dingtalk_channel_enabled()
    try:
        await channel.start()
    except Exception as exc:
        channel.last_error = str(exc)
        print(f"[dingtalk] 通道重连失败（配置已保存）：{exc}", flush=True)


@app.get("/api/settings")
async def get_settings():
    """当前生效配置（敏感字段掩码为 None + *_set 布尔，不回传明文）。"""
    return {"settings": settings.public_view(),
            "llm_configured": config.llm_configured(),
            "dingtalk_channel_enabled": config.dingtalk_channel_enabled()}


@app.post("/api/settings")
async def update_settings(req: Request):
    try:
        payload = await req.json()
    except Exception:
        return JSONResponse({"error": "请求体必须是 JSON"}, status_code=400)
    errors = settings.save(payload)
    if errors:
        return JSONResponse({"error": "校验失败", "errors": errors}, status_code=400)
    # 钉钉相关字段变化时重连通道（无需重启服务）；其他配置即时生效
    touched = settings._flatten(payload)
    if any(k.startswith("dingtalk.") for k in touched):
        await _restart_dingtalk_channel()
    return {"ok": True, "settings": settings.public_view(),
            "dingtalk_channel_enabled": config.dingtalk_channel_enabled()}


@app.post("/api/settings/test/dingtalk")
async def test_dingtalk(req: Request):
    """钉钉连通性测试：用提交的（或已保存的）appKey/appSecret 走一次 gettoken。"""
    body = {}
    try:
        body = await req.json()
    except Exception:
        pass
    app_key = (body.get("app_key") or config.DINGTALK_APP_KEY or "").strip()
    app_secret = (body.get("app_secret") or config.DINGTALK_APP_SECRET or "").strip()
    if not app_key or not app_secret:
        return {"ok": False, "message": "app_key / app_secret 未填写（留空时用已保存值，当前也没有）"}
    try:
        async with httpx.AsyncClient(timeout=10) as http:
            resp = await http.get(f"{config.DINGTALK_OAPI_BASE}/gettoken",
                                  params={"appkey": app_key, "appsecret": app_secret})
            data = resp.json()
        if resp.status_code == 200 and data.get("access_token"):
            return {"ok": True, "message": "钉钉凭据有效（gettoken 成功）"}
        return {"ok": False,
                "message": f"gettoken 失败：{data.get('errmsg') or data.get('message') or resp.text[:200]}"}
    except Exception as exc:
        return {"ok": False, "message": f"连接失败：{exc}"}


@app.post("/api/settings/test/llm")
async def test_llm(req: Request):
    """LLM 连通性测试：探测 base_url 可达性（不发真实推理请求，不消耗额度）。"""
    body = {}
    try:
        body = await req.json()
    except Exception:
        pass
    base_url = (body.get("base_url") or config.LLM_BASE_URL or "").strip()
    api_key = (body.get("api_key") or config.LLM_API_KEY or "").strip()
    model = (body.get("model") or config.LLM_MODEL or "").strip()
    if not api_key or not model:
        return {"ok": False, "message": "api_key / model 未配置"}
    if base_url:
        try:
            async with httpx.AsyncClient(timeout=10) as http:
                resp = await http.get(base_url)  # 只探测可达性，404/401 也算通
            return {"ok": True,
                    "message": f"端点可达（HTTP {resp.status_code}）；api_key/model 已填，保存后调度即用"}
        except Exception as exc:
            return {"ok": False, "message": f"端点不可达：{exc}"}
    # deepseek/dashscope 官方 provider 无需 base_url
    return {"ok": True, "message": "api_key/model 已填（官方 provider，无需 base_url）"}


# ---------- 钉钉通道 ----------

@app.get("/api/dingtalk/status")
async def dingtalk_status():
    """钉钉通道状态（enabled=false 表示凭据未配置、通道已禁用）。"""
    return dingtalk.status()


@app.post("/api/dingtalk/callback")
async def dingtalk_callback(req: Request):
    """钉钉 HTTP 回调模式（可选，需配置 DINGTALK_CALLBACK_TOKEN / AES_KEY）。"""
    try:
        body = await req.json()
    except Exception:
        return JSONResponse({"error": "请求体必须是 JSON"}, status_code=400)
    result = await dingtalk.handle_http_callback(body)
    if "error" in result:
        return JSONResponse(result, status_code=400)
    return result


# ---------- 微信通道（默认禁用） ----------

@app.get("/api/wechat/status")
async def wechat_status():
    """微信通道状态（enabled=false 表示未启用；接入层可用性与原因一并返回）。"""
    return wechat.status()


@app.post("/api/wechat/callback")
async def wechat_callback(req: Request):
    """微信归一化消息入口（桥接服务 POST 到此）。

    约定字段见 app/wechat.py::parse_wechat_payload：
    msg_id / from / to / msg_type / content|text / image_url / media[]。
    未启用时返回 400 + error，不处理消息。
    """
    try:
        body = await req.json()
    except Exception:
        return JSONResponse({"error": "请求体必须是 JSON"}, status_code=400)
    result = await wechat.handle_http_callback(body)
    if "error" in result:
        return JSONResponse(result, status_code=400)
    return result


@app.get("/api/wechat/qrcode")
async def wechat_qrcode():
    """微信 ilink 登录二维码（后端生成，仅 WECHAT_TRANSPORT=ilink 时有效）。

    返回 qrcode_url（微信 liteapp 链接，用手机微信扫码或点开完成授权）与
    login_status。扫码是唯一需要用户本人完成的步骤，后端无法代扫。
    """
    return wechat.qrcode_status()


@app.post("/api/wechat/qrcode/refresh")
async def wechat_qrcode_refresh():
    """二维码过期后重新生成（不重启服务）。"""
    result = await wechat.refresh_qrcode()
    if not result.get("ok"):
        return JSONResponse(result, status_code=400)
    return result
