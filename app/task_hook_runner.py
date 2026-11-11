# -*- coding: utf-8 -*-
"""任务完成 hook 执行器（每个 run 一次性进程，随 CLI 结束而退出，不是守护进程）。

派发解耦方案里的"hook 回调"载体：调度员（server 进程）派发任务时为每个 run 生成
一份 meta.json（含 CLI argv、prompt/log/exit 文件路径、回调地址、事件载荷基础字段），
然后用 `python3 task_hook_runner.py <meta.json>` 以独立会话（setsid）拉起。

它做的事（与 CLI 同生命周期，跑完即退出）：
1. 以独立进程组运行 CLI agent：stdin=prompt 文件、stdout/stderr → log 文件、
   超时（config.CLI_TIMEOUT_SECONDS，超时 killpg 整组）；
2. 退出码写入 <run_id>.exit.json（完成标记文件，兜底对账的数据来源）；
3. 向调度员本地事件入口 POST 一条 agent_completed 事件（有限次重试，
   跨过调度员重启窗口）；重试耗尽也不丢：.exit.json + log 留在磁盘，
   由启动对账（reconcile_stale_runs）或下一次事件扫描收尾。

不使用 CLI 厂商的原生 hook 配置（claude 的 Stop hooks 需改用户全局/项目 settings、
codex 的 notify 需改 ~/.codex/config.toml，均侵入用户配置且随 cwd/版本漂移），
改用与 CLI 同生命周期的进程级 hook：对所有 agent 行为一致、零配置、可靠。
CLI 若被外部 killpg 停止，本进程同属该进程组会一并被杀，.exit.json 不写，
由停止方（stop_cli_session）负责置 canceled。
"""
import json
import os
import signal
import subprocess
import sys
import time
import urllib.request
from pathlib import Path


def _read_log_tail(log_path: str, limit: int = 4000) -> str:
    try:
        with open(log_path, "rb") as f:
            f.seek(0, os.SEEK_END)
            size = f.tell()
            f.seek(max(0, size - limit * 4))
            data = f.read()
        return data.decode("utf-8", errors="replace").strip()[-limit:]
    except OSError:
        return ""


def _post_event(url: str, body: dict, retries: int, interval: float) -> tuple[bool, str]:
    """POST 完成事件，有限次重试（调度员重启窗口内回调失败可被后续重试跨过）。"""
    data = json.dumps(body, ensure_ascii=False).encode("utf-8")
    last_err = ""
    for attempt in range(1, retries + 1):
        try:
            req = urllib.request.Request(
                url, data=data, method="POST",
                headers={"Content-Type": "application/json"})
            with urllib.request.urlopen(req, timeout=10) as resp:
                resp.read()
            print(f"[task-hook] run#{body['payload'].get('run_id')} 完成事件已回报 "
                  f"(第 {attempt} 次尝试)", flush=True)
            return True, ""
        except Exception as exc:  # noqa: BLE001
            last_err = f"{type(exc).__name__}: {exc}"
            print(f"[task-hook] 回调失败（{attempt}/{retries}）: {last_err}", flush=True)
            if attempt < retries:
                time.sleep(interval)
    return False, last_err


def main() -> int:
    meta_path = sys.argv[1]
    meta = json.loads(Path(meta_path).read_text(encoding="utf-8"))
    argv = meta["argv"]
    cwd = meta["cwd"]
    prompt_path = meta.get("prompt_path")
    log_path = meta["log_path"]
    exit_path = meta["exit_path"]
    timeout = float(meta.get("timeout") or 0) or None
    started = time.monotonic()

    stdin_file = open(prompt_path, "rb") if prompt_path else subprocess.DEVNULL
    log_file = open(log_path, "ab")
    try:
        # start_new_session：独立进程组 leader，超时/停止时 killpg 连带 CLI 派生的子进程
        proc = subprocess.Popen(
            argv, stdin=stdin_file, stdout=log_file, stderr=subprocess.STDOUT,
            cwd=cwd, env=meta.get("env") or None, start_new_session=True,
        )
    finally:
        if stdin_file is not subprocess.DEVNULL:
            stdin_file.close()
    try:
        exit_code = proc.wait(timeout=timeout)
        status = "done" if exit_code == 0 else "failed"
        error = None if exit_code == 0 else f"CLI 以退出码 {exit_code} 结束"
    except subprocess.TimeoutExpired:
        # 超时：killpg 杀整组（本进程是父，不是组员，killpg 不伤自己）
        try:
            os.killpg(os.getpgid(proc.pid), signal.SIGKILL)
        except (ProcessLookupError, PermissionError, OSError):
            proc.kill()
        proc.wait()
        exit_code = 124
        status = "timeout"
        error = f"执行超过 {int(timeout)}s，已终止"
    duration_ms = int((time.monotonic() - started) * 1000)

    # 完成标记文件：hook 重试耗尽时的兜底数据源（对账扫描据此收尾）
    exit_info = {
        "run_id": meta["run_id"], "status": status, "exit_code": exit_code,
        "error": error, "duration_ms": duration_ms, "finished_at": time.time(),
    }
    Path(exit_path).write_text(json.dumps(exit_info, ensure_ascii=False),
                               encoding="utf-8")

    tail_log = _read_log_tail(log_path)
    payload = dict(meta.get("payload") or {})
    payload.update({
        "run_id": meta["run_id"], "status": status, "exit_code": exit_code,
        "error": error, "duration_ms": duration_ms,
        "output": tail_log, "output_tail": tail_log,
        "log_path": log_path, "exit_path": exit_path,
    })
    tail = tail_log
    label = payload.get("label") or payload.get("agent") or "agent"
    first_line = tail.splitlines()[0][:120] if tail else ""
    body = {
        "event_name": "agent_completed",
        "channel": "agent_hook",
        "source": "task_hook_runner",
        "session_id": meta.get("session_id") or "default",
        "content": f"{label} 任务结束：status={status} exit_code={exit_code} "
                   f"run_id={meta['run_id']} {first_line}",
        "payload": payload,
        "metadata": {"hook": "task_hook_runner", "meta_path": meta_path},
    }
    ok, err = _post_event(meta["hook_url"], body,
                          int(meta.get("retry_times") or 6),
                          float(meta.get("retry_interval") or 3))
    if not ok:
        # 明确降级：不静默。事件没送出去，.exit.json/log 已落盘，
        # 等启动对账或下一次完成事件触发扫描时收尾。
        print(f"[task-hook] ⚠️ 完成事件重试耗尽（降级为标记文件对账）: {err}", flush=True)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main())
