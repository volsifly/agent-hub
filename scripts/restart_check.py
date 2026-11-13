#!/usr/bin/env python
# -*- coding: utf-8 -*-
"""重启后自检守护进程（由 restart_self 以 detached 子进程拉起，完全脱离父进程组）。

流程：sleep 延迟（等 pm2 restart_delay=2000 + 服务启动）→ 探测健康
（pm2 status==online 且 HTTP GET / 返回 200）→ 成功则经 messages 表推送
「重启成功+耗时」（复用既有出站通道，dingtalk outbound loop 拾取）；
失败则 `pm2 restart agent-hub` 重试，最多 MAX_ATTEMPTS 次，用尽后推送失败通知。
重试计数持久化在 data/restart_state.json；自检成功后清零。
日志：logs/restart_check.log。

用法（正常由 restart_self 调用，也可手动 / 演练）：
  .venv/bin/python scripts/restart_check.py \
      --session default --start-epoch 1762750000 \
      [--delay 10] [--attempts 3] [--dry-run]
--dry-run：探测照常执行，但不触发 pm2 restart、不写用户消息（只写日志），用于验证分支逻辑。
"""
import argparse
import json
import os
import subprocess
import sys
import time
from pathlib import Path

BASE_DIR = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(BASE_DIR))

STATE_PATH = BASE_DIR / "data" / "restart_state.json"
LOG_PATH = BASE_DIR / "logs" / "restart_check.log"
PM2_NAME = "agent-hub"
PROBE_PATH = "/"          # FastAPI 根路由（app/server.py @app.get("/")），轻量且必在
PROBE_TIMEOUT = 5.0


def log(msg: str) -> None:
    line = f"[{time.strftime('%Y-%m-%d %H:%M:%S')}] {msg}"
    try:
        LOG_PATH.parent.mkdir(parents=True, exist_ok=True)
        with open(LOG_PATH, "a", encoding="utf-8") as f:
            f.write(line + "\n")
    except OSError:
        pass
    # restart_self 拉起时 stdout 已被重定向到同一份日志文件（见 orchestrator
    # restart_self），此时再 print 会造成每行双写；仅当 stdout 不是该文件才打印。
    try:
        if os.fstat(1).st_ino != os.stat(LOG_PATH).st_ino:
            print(line, flush=True)
    except OSError:
        print(line, flush=True)


def read_state() -> dict:
    try:
        return json.loads(STATE_PATH.read_text(encoding="utf-8"))
    except Exception:  # noqa: BLE001
        return {}


def write_state(state: dict) -> None:
    try:
        STATE_PATH.parent.mkdir(parents=True, exist_ok=True)
        STATE_PATH.write_text(
            json.dumps(state, ensure_ascii=False, indent=2), encoding="utf-8")
    except OSError as exc:
        log(f"状态文件写入失败（忽略）: {exc}")


def clear_state() -> None:
    try:
        STATE_PATH.unlink(missing_ok=True)
    except OSError:
        pass


def push_user_message(session_id: str, text: str) -> None:
    """经既有出站通道通知用户：assistant 行写入 messages 表，
    由 dingtalk outbound loop（及 Web 前端轮询）拾取推送。不另造通道。"""
    from app import db  # noqa: PLC0415  轻量导入，复用项目 DB 访问
    db.insert_message(session_id, "assistant", "restart_check", text, channel="system")
    log(f"通知已写入 messages 表 session={session_id} channel=system（广播至已接入渠道）")


def pm2_online() -> tuple[bool, str]:
    """pm2 jlist 判断 agent-hub 是否 status==online。"""
    try:
        out = subprocess.run(["pm2", "jlist"], capture_output=True,
                             text=True, timeout=15).stdout
        apps = json.loads(out or "[]")
    except Exception as exc:  # noqa: BLE001
        return False, f"pm2 jlist 失败: {exc}"
    for app in apps:
        if app.get("name") == PM2_NAME:
            status = (app.get("pm2_env") or {}).get("status", "unknown")
            restarts = (app.get("pm2_env") or {}).get("restart_time", "?")
            return status == "online", f"status={status} restarts={restarts}"
    return False, f"pm2 中未找到 {PM2_NAME}"


def http_ok(base_url: str) -> tuple[bool, str]:
    """HTTP 探测 GET /（不依赖额外健康端点）。"""
    try:
        import urllib.request
        with urllib.request.urlopen(base_url + PROBE_PATH, timeout=PROBE_TIMEOUT) as resp:
            return resp.status < 400, f"HTTP {resp.status}"
    except Exception as exc:  # noqa: BLE001
        return False, f"{type(exc).__name__}: {str(exc)[:100]}"


def probe(base_url: str) -> tuple[bool, str]:
    ok1, info1 = pm2_online()
    ok2, info2 = http_ok(base_url)
    ok = ok1 and ok2
    return ok, f"pm2({info1}) http({info2})"


def trigger_restart(dry_run: bool) -> None:
    if dry_run:
        log("dry-run：跳过 pm2 restart")
        return
    subprocess.run(["pm2", "restart", PM2_NAME], capture_output=True,
                   text=True, timeout=30)
    log(f"已触发 pm2 restart {PM2_NAME}")


def main() -> int:
    ap = argparse.ArgumentParser(description="重启后自检守护进程")
    ap.add_argument("--session", default="default", help="通知写入的会话 id")
    ap.add_argument("--start-epoch", type=float, default=0,
                    help="重启触发时刻（epoch 秒），用于计算耗时")
    ap.add_argument("--delay", type=float, default=10, help="每次探测前等待秒数")
    ap.add_argument("--attempts", type=int, default=3, help="最大尝试次数")
    ap.add_argument("--base-url", default="", help="服务探测地址，缺省按 config")
    ap.add_argument("--dry-run", action="store_true", help="演练：不重启、不写用户消息")
    args = ap.parse_args()

    base_url = args.base_url
    if not base_url:
        from app import config  # noqa: PLC0415
        base_url = f"http://{config.HOST}:{config.PORT}"
    started = args.start_epoch or time.time()

    state = read_state()
    # 默认从 attempt=1 开始完整探测。仅当上一条失败记录足够新（10 分钟内，
    # 即同一轮重启里检查器中途被杀后重拉的现场）才继承计数，且最多继承到
    # attempts-1，保证本轮至少完整探测一次。旧逻辑无条件继承失败计数：
    # 某轮失败落盘 attempt=max 后，之后每次重启自检都 attempt=max+1 直接
    # 跳过 while 循环、零探测就误报「自检最终失败」（2026-11-12 12:44/20:06/20:07）。
    inherited = 0
    if state.get("result") == "fail":
        try:
            ts = time.mktime(time.strptime(
                str(state.get("updated_at", "")), "%Y-%m-%d %H:%M:%S"))
            if time.time() - ts <= 600:
                inherited = min(int(state.get("attempt", 0)),
                                max(args.attempts - 1, 0))
        except (ValueError, OverflowError):
            pass
    attempt = inherited + 1

    log(f"=== 自检开始 attempt={attempt}/{args.attempts} session={args.session} "
        f"base={base_url} delay={args.delay}s dry_run={args.dry_run} pid={os.getpid()}")

    while attempt <= args.attempts:
        time.sleep(args.delay)
        ok, info = probe(base_url)
        elapsed = time.time() - started
        if ok:
            log(f"探测成功（耗时 {elapsed:.1f}s）{info}")
            write_state({"session": args.session, "attempt": attempt,
                         "max_attempts": args.attempts,
                         "result": "success", "elapsed": round(elapsed, 1),
                         "updated_at": time.strftime("%Y-%m-%d %H:%M:%S")})
            if not args.dry_run:
                try:
                    push_user_message(args.session,
                                      f"✅ 重启成功，服务已恢复（耗时 {elapsed:.0f} 秒）。"
                                      "程序改动已生效。")
                except Exception as exc:  # noqa: BLE001  通知失败不影响自检结论
                    log(f"成功通知推送失败: {exc}")
            log("自检成功，状态已记录（下次触发重置计数）")
            return 0
        log(f"探测失败 attempt={attempt}: {info}")
        write_state({"session": args.session, "attempt": attempt,
                     "max_attempts": args.attempts, "result": "fail",
                     "last_probe": info,
                     "log": str(LOG_PATH),
                     "updated_at": time.strftime("%Y-%m-%d %H:%M:%S")})
        if attempt >= args.attempts:
            break
        log(f"{args.delay}s 后重试重启（第 {attempt + 1}/{args.attempts} 次）")
        time.sleep(args.delay)
        trigger_restart(args.dry_run)
        attempt += 1

    log(f"自检最终失败，已重试 {args.attempts} 次，放弃。"
        f"日志={LOG_PATH} pm2 日志=logs/{PM2_NAME}.err.log")
    if not args.dry_run:
        try:
            push_user_message(args.session,
                              f"❌ 重启失败：自检 {args.attempts} 次均未通过，已停止重试。"
                              f"诊断信息见 {LOG_PATH.name} 与 logs/{PM2_NAME}.err.log，"
                              "可尝试 pm2 restart agent-hub 人工恢复。")
        except Exception as exc:  # noqa: BLE001
            log(f"失败通知推送失败: {exc}")
    return 1


if __name__ == "__main__":
    sys.exit(main())
