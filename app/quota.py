# -*- coding: utf-8 -*-
"""用量面板轻量客户端：采集 GLM / Codex 两套餐的窗口用量百分比。

数据源是本机用量面板 http://localhost:4189（无需 cookie/token）。
隔离原则：超时 3 秒、结果缓存 60 秒、任何异常都吞掉返回 None 并只记
debug 日志——采集失败绝不抛错、绝不拖慢任务派发与完成汇报。
"""
import asyncio
import logging
import time

import httpx

logger = logging.getLogger(__name__)

PANEL_BASE = "http://127.0.0.1:4189"
TIMEOUT_SECONDS = 3.0
CACHE_TTL_SECONDS = 60.0

_cache: dict | None = None  # 最近一次成功快照（含 cached_at）
_cache_at: float = 0.0


async def _fetch_json(path: str) -> dict | None:
    """GET 面板接口并解析 JSON；任何失败返回 None。"""
    try:
        async with httpx.AsyncClient(
            timeout=TIMEOUT_SECONDS, trust_env=False,  # 绕过系统代理
        ) as client:
            resp = await client.get(f"{PANEL_BASE}{path}")
            resp.raise_for_status()
            return resp.json()
    except Exception as exc:  # noqa: BLE001
        logger.debug("[quota] 采集 %s 失败: %s", path, exc)
        return None


def _parse_glm(data: dict | None) -> dict | None:
    """GLM：TOKENS_LIMIT.percentage = 5h 窗口已用%，TIME_LIMIT = 工具调用用量。"""
    if not isinstance(data, dict):
        return None
    body = data.get("body") or data
    payload = body.get("data") if isinstance(body.get("data"), dict) else body
    limits = payload.get("limits") or []
    tokens = tools = None
    for item in limits:
        t = item.get("type")
        if t == "TOKENS_LIMIT":
            tokens = item.get("percentage")
        elif t == "TIME_LIMIT":
            tools = item.get("percentage")
    if tokens is None and tools is None:
        return None
    return {
        "level": payload.get("level"),
        "window_5h_used_pct": tokens,
        "tool_usage_pct": tools,
        "next_reset_at": (next((i for i in limits if i.get("type") == "TOKENS_LIMIT"), {})
                          .get("nextResetTime")),
    }


def _parse_codex(data: dict | None) -> dict | None:
    """Codex：rate_limit.primary/secondary_window.used_percent = 5h / 周窗口。"""
    if not isinstance(data, dict):
        return None
    body = data.get("body") if isinstance(data.get("body"), dict) else data
    rl = body.get("rate_limit")
    if not isinstance(rl, dict):
        return None
    primary = rl.get("primary_window") or {}
    secondary = rl.get("secondary_window") or {}
    if not primary and not secondary:
        return None
    return {
        "plan": body.get("plan_type"),
        "primary_used_pct": primary.get("used_percent"),
        "primary_reset_at": primary.get("reset_at"),
        "weekly_used_pct": secondary.get("used_percent"),
        "weekly_reset_at": secondary.get("reset_at"),
    }


async def get_quota_snapshot(force: bool = False) -> dict | None:
    """采集两套餐结构化用量快照（带缓存）；失败返回上次缓存或 None。"""
    global _cache, _cache_at
    if not force and _cache is not None and time.monotonic() - _cache_at < CACHE_TTL_SECONDS:
        return _cache
    glm_raw, codex_raw = await _fetch_json("/api/quota"), await _fetch_json("/api/codex")
    snapshot = {
        "glm": _parse_glm(glm_raw),
        "codex": _parse_codex(codex_raw),
        "collected_at": int(time.time()),
    }
    if snapshot["glm"] is None and snapshot["codex"] is None:
        return _cache  # 全失败：退回缓存（可能已过期），仍可为 None
    _cache, _cache_at = snapshot, time.monotonic()
    return snapshot


def _delta_label(before, after) -> str | None:
    """单个窗口的增量文本，如 "62%（本次 +3%）"；不可比较（重置等）时降级。"""
    if after is None:
        return None
    pct = f"{after:g}%"
    if before is None:
        return f"{pct}（无前值可比）"
    diff = round(after - before, 1)
    if abs(diff) < 0.01:
        return f"{pct}（本次 ±0%）"
    sign = "+" if diff > 0 else ""
    return f"{pct}（本次 {sign}{diff:g}%）"


def format_quota_delta(before: dict | None, after: dict | None) -> str | None:
    """把两次快照的增量压缩成一句自然语言摘要；拿不到数据返回 None。"""
    if not after:
        return None
    parts: list[str] = []
    g_before = (before or {}).get("glm") or {}
    g_after = after.get("glm") or {}
    label = _delta_label(g_before.get("window_5h_used_pct"), g_after.get("window_5h_used_pct"))
    if label:
        parts.append(f"GLM 5h 窗口 {label}")
    c_before = (before or {}).get("codex") or {}
    c_after = after.get("codex") or {}
    label = _delta_label(c_before.get("primary_used_pct"), c_after.get("primary_used_pct"))
    if label:
        parts.append(f"Codex 主窗口 {label}")
    return "、".join(parts) if parts else None


async def take_quota_snapshot() -> dict | None:
    """强制绕过缓存采集一次快照（派发/汇报点使用）。失败返回 None。"""
    try:
        snapshot = await get_quota_snapshot(force=True)
    except Exception as exc:  # noqa: BLE001  兜底：绝不抛错
        logger.debug("[quota] 快照异常: %s", exc)
        return None
    # 采集成功后异步落库（quota_snapshots 表，供历史趋势与自动清理）；
    # 落库失败只记日志，绝不影响派发链路。同步 DB 操作丢线程池避免阻塞事件循环。
    if snapshot:
        try:
            loop = asyncio.get_running_loop()
            await loop.run_in_executor(None, _persist_snapshot, snapshot)
        except Exception as exc:  # noqa: BLE001
            logger.debug("[quota] 快照落库失败（忽略）: %s", exc)
    return snapshot


def _persist_snapshot(snapshot: dict) -> None:
    from . import db
    db.insert_quota_snapshot(snapshot)


# ---------- 过期明细自动清理 ----------

_cleanup_lock = asyncio.Lock()  # 并发安全：手动触发与定时任务不会同时清理


async def cleanup_expired(force_vacuum: bool = False) -> dict:
    """删除超过保留期（QUOTA_RETENTION_DAYS）的快照行。

    幂等（无过期行时删 0 行）、并发安全（同进程加锁串行）、异常隔离：
    任何失败只记日志并返回 ok=False，不影响主服务与派发链路。
    VACUUM 可选且在线程池执行，不阻塞事件循环。
    """
    from . import config
    async with _cleanup_lock:
        try:
            loop = asyncio.get_running_loop()

            def _do() -> int:
                from . import db
                return db.cleanup_quota_snapshots(config.QUOTA_RETENTION_DAYS)

            deleted = await loop.run_in_executor(None, _do)
            logger.info("[quota] 用量快照清理完成: 删除 %d 行（保留 %g 天）",
                        deleted, config.QUOTA_RETENTION_DAYS)
        except Exception as exc:  # noqa: BLE001
            logger.warning("[quota] 用量快照清理失败（忽略，不影响主服务）: %s", exc)
            return {"ok": False, "deleted": 0,
                    "retention_days": config.QUOTA_RETENTION_DAYS,
                    "error": str(exc)}
        vacuumed = False
        if force_vacuum or config.QUOTA_CLEANUP_VACUUM:
            try:
                loop = asyncio.get_running_loop()

                def _vacuum() -> None:
                    from . import db
                    db.vacuum_db()

                await loop.run_in_executor(None, _vacuum)
                vacuumed = True
            except Exception as exc:  # noqa: BLE001
                logger.warning("[quota] VACUUM 失败（忽略）: %s", exc)
        return {"ok": True, "deleted": deleted, "vacuumed": vacuumed,
                "retention_days": config.QUOTA_RETENTION_DAYS}


async def _cleanup_loop() -> None:
    """后台定时清理循环（服务启动时挂载；取消时安静退出）。"""
    from . import config
    interval = max(0.1, config.QUOTA_CLEANUP_INTERVAL_HOURS) * 3600
    logger.info("[quota] 快照自动清理任务已启动: 每 %g 小时一次，保留 %g 天",
                config.QUOTA_CLEANUP_INTERVAL_HOURS, config.QUOTA_RETENTION_DAYS)
    while True:
        await asyncio.sleep(interval)
        await cleanup_expired()


_cleanup_task: asyncio.Task | None = None


def start_cleanup_task() -> asyncio.Task:
    """在事件循环里挂后台清理任务（lifespan 启动时调用；重复调用幂等）。"""
    global _cleanup_task
    if _cleanup_task is None or _cleanup_task.done():
        _cleanup_task = asyncio.create_task(_cleanup_loop(), name="quota-cleanup")
    return _cleanup_task


async def stop_cleanup_task() -> None:
    global _cleanup_task
    if _cleanup_task is not None:
        _cleanup_task.cancel()
        try:
            await _cleanup_task
        except asyncio.CancelledError:
            pass
        _cleanup_task = None
