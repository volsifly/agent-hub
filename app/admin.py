# -*- coding: utf-8 -*-
"""小满管理页面（Web Admin）：挂在既有 FastAPI 服务同端口下的轻量管理界面。

板块：系统概览 / 任务台账（过滤/详情/重试/取消）/ 运行日志（logs 目录尾部查看）
/ Skill 管理（data/skills 查看+编辑）/ 记忆管理（memory.md、AGENTS.md 编辑）。

安全约束：
- 只读/写白名单目录：日志仅 `logs/`（AGENT_HUB_ADMIN_LOGS_DIR 可配）、skill 仅
  `data/skills`（CUSTOM_SKILLS_DIR）、记忆仅 memory.md 与 AGENTS.md 两个固定文件，
  全部做 resolve 后前缀校验，杜绝目录穿越；
- 覆盖写之前一律落同目录 `.bak.<时间戳>` 备份；
- 可选访问令牌：设 AGENT_HUB_ADMIN_TOKEN 后所有 /admin 接口需带
  `X-Admin-Token` 头或 `?token=` 参数（不设则依赖网络边界，建议仅内网使用）。
页面为单文件原生 HTML/JS/CSS（app/static/admin.html），无前端构建链。
"""
import os
import shutil
import time
from pathlib import Path

from fastapi import APIRouter, HTTPException, Request
from fastapi.responses import FileResponse, HTMLResponse

from . import config, db, scheduler, task_queue

router = APIRouter(prefix="/admin")

_STATIC = Path(__file__).resolve().parent / "static"
# 日志目录：默认项目根 logs/（pm2 日志），可用环境变量指到别处
LOGS_DIR = Path(os.getenv("AGENT_HUB_ADMIN_LOGS_DIR", config.BASE_DIR / "logs"))
# 单次返回的日志尾部最大行数 / 文件大小上限（超大文件只读尾部）
LOG_TAIL_MAX_LINES = 800
LOG_MAX_READ_BYTES = 512 * 1024
# 编辑类文件大小上限
EDIT_MAX_BYTES = 512 * 1024

_START_MONOTONIC = time.monotonic()


# ---------- 通用守卫 ----------

def _check_token(request: Request) -> None:
    token = os.getenv("AGENT_HUB_ADMIN_TOKEN", "").strip()
    if not token:
        return
    provided = request.headers.get("X-Admin-Token") or \
        request.query_params.get("token") or ""
    if provided != token:
        raise HTTPException(status_code=401, detail="admin token 无效")


def _safe_child(base: Path, name: str, must_exist: bool = True) -> Path:
    """目录穿越守卫：name 解析后必须仍在 base 之下。"""
    if not name or "/" in name or "\\" in name or name in (".", ".."):
        raise HTTPException(status_code=400, detail="非法文件名")
    p = (base / name).resolve()
    if not str(p).startswith(str(base.resolve()) + os.sep):
        raise HTTPException(status_code=400, detail="路径越界")
    if must_exist and not p.is_file():
        raise HTTPException(status_code=404, detail="文件不存在")
    return p


def _backup(path: Path) -> Path | None:
    """覆盖前备份：同目录 <name>.bak.<YYYYmmdd-HHMMSS>，保留最近一份之外不清理（轻量）。"""
    if not path.exists():
        return None
    ts = time.strftime("%Y%m%d-%H%M%S")
    bak = path.with_name(f"{path.name}.bak.{ts}")
    bak.write_bytes(path.read_bytes())
    return bak


# ---------- 页面 ----------

@router.get("", response_class=HTMLResponse)
@router.get("/", response_class=HTMLResponse)
async def admin_page(request: Request):
    _check_token(request)
    return FileResponse(_STATIC / "admin.html")


@router.get("/api/agents")
async def agent_list(request: Request):
    _check_token(request)
    agents = []
    for name, spec in config.get_agent_specs().items():
        executable = (config.OPENCODE_BIN or "opencode") if name == "opcnode" else spec["argv"][0]
        found = shutil.which(executable) is not None
        agents.append({"name": name, "label": spec["label"],
                       "type": "ACP" if name == "opcnode" else "CLI",
                       "enabled": config.agent_enabled(name), "available": found,
                       "health": "命令可执行，登录状态未检测" if found else "未找到可执行命令"})
    return {"agents": agents}


@router.put("/api/agents/{name}")
async def agent_update(name: str, request: Request):
    _check_token(request)
    try:
        payload = await request.json()
    except Exception:
        raise HTTPException(status_code=400, detail="请求体必须是 JSON")
    if not isinstance(payload, dict) or not isinstance(payload.get("enabled"), bool):
        raise HTTPException(status_code=400, detail="enabled 必须是布尔值")
    from . import settings
    errors = settings.save({"agents": {name: payload["enabled"]}})
    if errors:
        raise HTTPException(status_code=400, detail="未知 agent 或无效配置")
    return {"name": name, "enabled": config.agent_enabled(name)}


# ---------- 渠道状态（钉钉对照 + 微信卡片） ----------

def _wechat_install_state() -> dict:
    """真实检测微信接入链路的磁盘/环境状态（不前端写死）。

    纠正（2026-11-11）：早前结论「缺宿主 openclaw 则二维码无法生成」是误判——
    那只看了 installer CLI。插件本体自带 MIT 协议源码，本项目已按协议用 Python
    直连（app/wechat_ilink.py）：**ilink 接入层不需要 openclaw 宿主 / Node /
    网关重启**，登录二维码由后端生成，唯一需本人操作的是手机微信扫一次码。
    """
    npm_root = config.BASE_DIR / ".local" / "npm" / "node_modules" / "@tencent-weixin"
    cli_dir = npm_root / "openclaw-weixin-cli"
    plugin_dir = npm_root / "openclaw-weixin"

    def _version(d: Path) -> str:
        try:
            import json as _json
            return _json.loads((d / "package.json").read_text(encoding="utf-8")).get("version", "")
        except (OSError, ValueError):
            return "?"

    cli_installed = cli_dir.is_dir()
    plugin_installed = plugin_dir.is_dir()
    import shutil as _shutil
    host = bool(_shutil.which("openclaw"))
    ilink = config.WECHAT_TRANSPORT == "ilink"
    bindings_dir = config.WECHAT_MEDIA_DIR
    # ilink 由后端生成二维码；是否真的已生成取决于通道是否已启动（见 ws.qr_url）
    qr_ready = bool(ilink and config.WECHAT_ENABLED)
    if not config.WECHAT_ENABLED:
        qr_note = ("微信通道被显式关闭（WECHAT_ENABLED=0 或 WECHAT_TRANSPORT=none）。"
                   "去掉该设置并重启即恢复默认启用，后端自动生成登录二维码。")
    elif ilink:
        qr_note = ("后端可直接生成登录二维码（GET /api/wechat/qrcode）："
                   "用手机微信扫码或点开链接完成授权；二维码过期可点刷新。")
    else:
        qr_note = (f"当前接入层 {config.WECHAT_TRANSPORT!r} 不需要后端二维码；"
                   "改用 WECHAT_TRANSPORT=ilink 可由后端生成并展示扫码二维码。")
    return {
        "cli_installed": cli_installed,
        "cli_version": _version(cli_dir) if cli_installed else "",
        "cli_path": str(cli_dir) if cli_installed else None,
        "plugin_installed": plugin_installed,
        "plugin_version": _version(plugin_dir) if plugin_installed else "",
        "openclaw_host": host,
        # openclaw 宿主只在 openclaw 接入层需要；ilink 不依赖它
        "openclaw_host_required": config.WECHAT_TRANSPORT == "openclaw",
        "ilink_protocol": ilink,
        "qr_ready": qr_ready, "qr_note": qr_note,
        "media_dir_used": bindings_dir.exists(),
    }


@router.get("/api/channels")
async def admin_channels(request: Request):
    """渠道接入状态（概览页渠道卡片数据源，全部来自后端真实检测）。"""
    _check_token(request)
    from . import wechat
    ws = wechat.status()
    inst = _wechat_install_state()
    dingtalk_bindings = config.DATA_DIR / "dingtalk_bindings.json"
    return {
        "dingtalk": {
            "enabled": config.dingtalk_channel_enabled(),
            "credentials_ok": config.dingtalk_configured(),
            "stream_mode": True,  # 钉钉当前为 Stream 长连接模式（dingtalk.start）
            "bindings_file": str(dingtalk_bindings),
            "bindings_present": dingtalk_bindings.exists(),
        },
        "wechat": {
            **ws,                       # enabled/transport/transport_available/
                                        # connected/sessions/last_error + ilink 附加态
            **inst,                     # cli_installed/plugin_installed/qr_* 等
            "callback_endpoint": "/api/wechat/callback",
            "qr_endpoint": "/api/wechat/qrcode",
            "qr": {
                "supported": config.WECHAT_TRANSPORT == "ilink",
                "url": ws.get("qr_url"),
                "login_status": ws.get("login_status", "idle"),
                "ilink_connected": ws.get("ilink_connected", False),
                "message": ("已扫码登录，长轮询收发中" if ws.get("ilink_connected")
                            else "请用手机微信扫描二维码完成授权（后端无法代扫）"),
            },
            "env": {
                "WECHAT_ENABLED": config.WECHAT_ENABLED,
                "WECHAT_TRANSPORT": config.WECHAT_TRANSPORT,
                "webhook_configured": bool(config.WECHAT_WEBHOOK_URL),
                "callback_token_set": bool(config.WECHAT_CALLBACK_TOKEN),
                "ilink_state_dir": str(config.WECHAT_ILINK_STATE_DIR),
            },
            "setup_steps": [
                "① 无需任何环境变量：默认 WECHAT_ENABLED=1 / WECHAT_TRANSPORT=ilink，"
                "服务启动即自动拉起；本轮代码改动需 pm2 restart agent-hub 一次生效",
                "② 打开 GET /api/wechat/qrcode（或管理页本卡片的二维码位），"
                "用手机微信扫码 / 点开链接完成授权——后端无法代扫",
                "③ 二维码过期：点「刷新二维码」或 POST /api/wechat/qrcode/refresh",
                "④ 观察 GET /api/wechat/status：ilink_connected=true 即已在线；"
                "入站消息自动进调度员任务队列，回复自动发回微信",
                "⑤ 可选：bot_token / 游标持久化在 AGENT_HUB_WECHAT_ILINK_STATE_DIR "
                "（默认 data/wechat，权限 0600），token 失效需重新扫码",
                "⑥ 若要关闭微信：显式设 WECHAT_ENABLED=0 或 WECHAT_TRANSPORT=none 并重启",
            ],
        },
        "checked_at": time.strftime("%Y-%m-%d %H:%M:%S"),
    }


# ---------- 5) 系统概览 ----------

@router.get("/api/overview")
async def overview(request: Request):
    _check_token(request)
    import platform
    return {
        "service": {
            "pid": os.getpid(),
            "uptime_seconds": int(time.monotonic() - _START_MONOTONIC),
            "python": platform.python_version(),
            "host": config.HOST, "port": config.PORT,
            "db_path": str(config.DB_PATH),
        },
        "llm": {
            "provider": config.LLM_PROVIDER,
            "model": config.LLM_MODEL or "（未配置）",
            "configured": config.llm_configured(),
            "base_url": config.LLM_BASE_URL or "",
        },
        "queue": {
            "workers": max(1, config.TASK_WORKERS),
            "max_attempts": config.TASK_MAX_ATTEMPTS,
            "backlog": task_queue.queue_backlog(),
        },
        "tasks_by_status": db.count_tasks_by_status(),
        "runs_by_status": db.count_runs_by_status(),
        "channels": {
            "dingtalk_enabled": config.dingtalk_channel_enabled(),
            "completion_hook_url": config.AGENT_HUB_HOOK_URL,
        },
        "agents": sorted(config.get_agent_specs().keys()),
        "skills_dir": str(config.CUSTOM_SKILLS_DIR),
        "logs_dir": str(LOGS_DIR),
        "recent_events": db.list_event_logs(limit=10),
    }


# ---------- 1) 任务台账 ----------

def _task_with_runs(row: dict) -> dict:
    runs = db.get_runs_for_message(row["message_id"]) if row.get("message_id") else []
    for r in runs:
        out = r.get("output") or ""
        r["output_summary"] = out[:300]
        r.pop("prompt", None)
        r.pop("output", None)  # 详情接口才返回全文
    return {**row, "result": (row.get("result") or "")[:300],
            "error": (row.get("error") or "")[:300], "runs": runs}


@router.get("/api/tasks")
async def admin_list_tasks(request: Request, status: str | None = None,
                           limit: int = 50, offset: int = 0):
    _check_token(request)
    limit = max(1, min(limit, 200))
    rows = db.list_tasks(status=status or None, limit=limit, offset=offset)
    return {"tasks": [_task_with_runs(r) for r in rows], "count": len(rows),
            "by_status": db.count_tasks_by_status()}


@router.get("/api/tasks/{task_id}")
async def admin_get_task(request: Request, task_id: str):
    _check_token(request)
    row = db.get_task(task_id)
    if not row:
        raise HTTPException(status_code=404, detail="任务不存在")
    return _task_with_runs(row)


@router.post("/api/tasks/{task_id}/retry")
async def admin_retry_task(request: Request, task_id: str):
    _check_token(request)
    row = task_queue.retry_task(task_id)
    if not row:
        raise HTTPException(status_code=404, detail="任务不存在")
    return {"ok": True, "task": row}


@router.post("/api/tasks/{task_id}/cancel")
async def admin_cancel_task(request: Request, task_id: str):
    _check_token(request)
    row = task_queue.cancel_task(task_id)
    if not row:
        raise HTTPException(status_code=404, detail="任务不存在")
    return {"ok": True, "task": row}


@router.get("/api/runs")
async def admin_list_runs(request: Request, status: str | None = None,
                          limit: int = 50):
    _check_token(request)
    limit = max(1, min(limit, 200))
    runs = db.list_runs(status=status or None, limit=limit)
    for r in runs:
        out = r.get("output") or ""
        r["output_summary"] = out[:300]
        r.pop("prompt", None)
        r.pop("output", None)
    return {"runs": runs, "count": len(runs),
            "by_status": db.count_runs_by_status()}


@router.get("/api/runs/{run_id}")
async def admin_get_run(request: Request, run_id: int):
    _check_token(request)
    row = db.get_run(run_id)
    if not row:
        raise HTTPException(status_code=404, detail="执行记录不存在")
    row.pop("prompt", None)
    return row


# ---------- 1.5) 定时任务管理（scheduled_jobs / scheduled_job_runs） ----------

def _job_view(row: dict) -> dict:
    """scheduled_jobs 行 → API 出参（payload 截断，触发规则转人话）。"""
    trig = (f"cron {row['cron']}" if row["trigger_type"] == "cron"
            else f"每 {row['interval_seconds']} 秒")
    return {**row,
            "payload": (row.get("payload") or "")[:300],
            "trigger_desc": trig}


@router.get("/api/schedules")
async def admin_list_schedules(request: Request):
    _check_token(request)
    jobs = [_job_view(r) for r in scheduler.list_jobs()]
    return {"jobs": jobs, "count": len(jobs),
            "scheduler_running": scheduler.scheduler_running(),
            "backend": scheduler.backend_name(), "timezone": scheduler.TZ_NAME}


@router.post("/api/schedules")
async def admin_create_schedule(request: Request):
    _check_token(request)
    body = await request.json()
    try:
        row = scheduler.create_job(
            (body.get("name") or "").strip(), (body.get("kind") or "").strip(),
            (body.get("trigger") or "").strip(), (body.get("payload") or "").strip(),
            session_key=(body.get("session_key") or "").strip(),
            timeout_seconds=body.get("timeout_seconds") or None)
    except ValueError as exc:
        raise HTTPException(status_code=400, detail=str(exc))
    return {"ok": True, "job": _job_view(row)}


@router.post("/api/schedules/{job_id}/update")
async def admin_update_schedule(request: Request, job_id: int):
    _check_token(request)
    body = await request.json()
    allowed = {"name", "kind", "trigger", "payload", "session_key",
               "timeout_seconds", "enabled"}
    fields = {k: body[k] for k in allowed if k in body}
    if not fields:
        raise HTTPException(status_code=400, detail="没有要更新的字段")
    try:
        row = scheduler.update_job(job_id, **fields)
    except ValueError as exc:
        raise HTTPException(status_code=400, detail=str(exc))
    return {"ok": True, "job": _job_view(row)}


@router.post("/api/schedules/{job_id}/run")
async def admin_run_schedule(request: Request, job_id: int):
    """立即手动触发一次：后台执行（command 可能耗时），结果落 scheduled_job_runs。"""
    _check_token(request)
    row = scheduler.get_job(job_id)
    if not row:
        raise HTTPException(status_code=404, detail="定时任务不存在")
    import asyncio
    asyncio.create_task(scheduler.run_job_once(job_id, manual=True))
    return {"ok": True, "job_id": job_id, "name": row["name"],
            "note": "已在后台触发，稍后点「日志」查看执行结果"}


@router.delete("/api/schedules/{job_id}")
async def admin_delete_schedule(request: Request, job_id: int):
    _check_token(request)
    if not scheduler.delete_job(job_id):
        raise HTTPException(status_code=404, detail="定时任务不存在")
    return {"ok": True, "job_id": job_id, "note": "已删除（含执行历史）"}


@router.get("/api/schedules/{job_id}/runs")
async def admin_schedule_runs(request: Request, job_id: int, limit: int = 10):
    _check_token(request)
    limit = max(1, min(limit, 50))
    row = scheduler.get_job(job_id)
    return {"job": _job_view(row) if row else None,
            "runs": scheduler.list_runs(job_id, limit)}


# ---------- 2) 运行日志 ----------

@router.get("/api/logs")
async def admin_list_logs(request: Request):
    _check_token(request)
    if not LOGS_DIR.is_dir():
        return {"logs": [], "logs_dir": str(LOGS_DIR),
                "note": "日志目录不存在（可设 AGENT_HUB_ADMIN_LOGS_DIR）"}
    items = []
    for f in sorted(LOGS_DIR.iterdir()):
        if f.is_file():
            st = f.stat()
            items.append({"name": f.name, "size": st.st_size,
                          "mtime": time.strftime("%Y-%m-%d %H:%M:%S",
                                                 time.localtime(st.st_mtime))})
    items.sort(key=lambda x: x["mtime"], reverse=True)
    return {"logs": items, "logs_dir": str(LOGS_DIR)}


@router.get("/api/logs/view")
async def admin_view_log(request: Request, name: str, lines: int = 200):
    _check_token(request)
    p = _safe_child(LOGS_DIR, name)
    lines = max(1, min(lines, LOG_TAIL_MAX_LINES))
    size = p.stat().st_size
    with open(p, "rb") as f:
        if size > LOG_MAX_READ_BYTES:
            f.seek(-LOG_MAX_READ_BYTES, os.SEEK_END)  # 大文件只读尾部
        data = f.read()
    text = data.decode("utf-8", errors="replace")
    tail = "\n".join(text.splitlines()[-lines:])
    return {"name": name, "size": size, "truncated": size > LOG_MAX_READ_BYTES,
            "lines": lines, "content": tail}


# ---------- 3) Skill 管理 ----------

def _skill_dir() -> Path:
    config.CUSTOM_SKILLS_DIR.mkdir(parents=True, exist_ok=True)
    return config.CUSTOM_SKILLS_DIR.resolve()


def _skill_files() -> list[Path]:
    """全部 skill 文件：平铺 *.md（write_skill 产物）+ 目录式 */SKILL.md。"""
    d = _skill_dir()
    return sorted(list(d.glob("*.md")) + list(d.glob("*/SKILL.md")))


def _resolve_skill_path(name: str = "", rel_path: str = "") -> Path:
    """按 name（平铺 <name>.md）或相对路径（如 scheduled-tasks/SKILL.md）定位文件。

    全部做 resolve 后前缀校验，只允许 *.md，杜绝目录穿越。
    """
    d = _skill_dir()
    if rel_path:
        p = (d / rel_path).resolve()
        if not str(p).startswith(str(d) + os.sep):
            raise HTTPException(status_code=400, detail="路径越界")
    else:
        p = _safe_child(d, f"{name}.md", must_exist=False)
    if p.suffix != ".md":
        raise HTTPException(status_code=400, detail="只允许编辑 .md 文件")
    return p


def _describe_skill(path: Path) -> dict:
    text = path.read_text(encoding="utf-8", errors="replace")
    desc = ""
    m = None
    import re as _re
    fm = _re.match(r"\A---\s*\n(.*?)\n---", text, _re.DOTALL)
    if fm:  # frontmatter 里的 description 优先
        for line in fm.group(1).splitlines():
            if line.strip().startswith("description:"):
                desc = line.split("description:", 1)[1].strip()
                break
    if not desc:
        for line in text.splitlines():
            s = line.strip()
            if s.startswith(("# ", "## ")) and len(s) > 2:
                desc = s.lstrip("# ").strip()
                break
    d = _skill_dir()
    rel = path.relative_to(d).as_posix()
    is_dir_style = path.name == "SKILL.md"
    st = path.stat()
    return {"name": path.parent.name if is_dir_style else path.stem,
            "file": path.name, "path": rel, "dir_style": is_dir_style,
            "description": desc[:120], "size": st.st_size,
            "mtime": time.strftime("%Y-%m-%d %H:%M:%S",
                                   time.localtime(st.st_mtime))}


@router.get("/api/skills")
async def admin_list_skills(request: Request):
    _check_token(request)
    d = _skill_dir()
    return {"skills": [_describe_skill(p) for p in _skill_files()],
            "dir": str(d)}


@router.get("/api/skills/view")
async def admin_view_skill(request: Request, name: str = "", path: str = ""):
    _check_token(request)
    p = _resolve_skill_path(name, path)
    if not p.is_file():
        raise HTTPException(status_code=404, detail="文件不存在")
    return {"name": name or p.stem, "path": p.relative_to(_skill_dir()).as_posix(),
            "content": p.read_text(encoding="utf-8", errors="replace")}


@router.post("/api/skills/save")
async def admin_save_skill(request: Request):
    _check_token(request)
    body = await request.json()
    name = (body.get("name") or "").strip()
    rel_path = (body.get("path") or "").strip()
    content = body.get("content")
    if not (name or rel_path) or content is None or len(content) > EDIT_MAX_BYTES:
        raise HTTPException(status_code=400, detail="参数缺失或内容过大")
    p = _resolve_skill_path(name, rel_path)
    p.parent.mkdir(parents=True, exist_ok=True)
    bak = _backup(p)
    p.write_text(content, encoding="utf-8")  # skill 每次事件处理动态加载，即时生效
    return {"ok": True, "name": name or p.stem, "path": p.relative_to(_skill_dir()).as_posix(),
            "backup": str(bak) if bak else None,
            "note": "保存即时生效（调度员每次事件处理时动态加载 data/skills）"}


# ---------- 4) 记忆管理 ----------

_MEM_FILES = {"memory": config.MEMORY_PATH, "agents": config.AGENTS_MD_PATH}


def _mem_path(which: str) -> Path:
    p = _MEM_FILES.get(which)
    if not p:
        raise HTTPException(status_code=400, detail="file 只能是 memory 或 agents")
    return p


@router.get("/api/memory")
async def admin_get_memory(request: Request):
    _check_token(request)
    out = {}
    for which in ("memory", "agents"):
        p = _mem_path(which)
        out[which] = {
            "path": str(p),
            "content": p.read_text(encoding="utf-8", errors="replace")
            if p.exists() else "",
        }
    return out


@router.post("/api/memory/save")
async def admin_save_memory(request: Request):
    _check_token(request)
    body = await request.json()
    which = (body.get("file") or "").strip()
    content = body.get("content")
    if content is None or len(content) > EDIT_MAX_BYTES:
        raise HTTPException(status_code=400, detail="内容缺失或过大")
    p = _mem_path(which)
    p.parent.mkdir(parents=True, exist_ok=True)
    bak = _backup(p)  # .bak 备份（memory/AGENTS.md 均为调度员核心文件，谨慎覆盖）
    p.write_text(content, encoding="utf-8")
    return {"ok": True, "file": which, "path": str(p),
            "backup": str(bak) if bak else None,
            "note": "修改即时生效（memory/AGENTS.md 每次事件处理时由调度员重新读取）"}
