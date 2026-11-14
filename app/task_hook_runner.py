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

文件信号约定（调度员对账只看这些文件，绝不探活本进程）：
- <run_id>.heartbeat：心跳文件，等待 CLI 与回调重试期间每 HEARTBEAT_INTERVAL
  秒 touch 一次——mtime 停止更新即代表本进程已死、钩子不会再回来；
- <run_id>.hook.json：钩子投递结束标记，POST 成功或重试耗尽后写入
  （delivered/error）——调度员据此判定"不会再有事件从本次运行发出"，
  可安全按 .exit.json 收尾。

不使用 CLI 厂商的原生 hook 配置（claude 的 Stop hooks 需改用户全局/项目 settings、
codex 的 notify 需改 ~/.codex/config.toml，均侵入用户配置且随 cwd/版本漂移），
改用与 CLI 同生命周期的进程级 hook：对所有 agent 行为一致、零配置、可靠。
CLI 与 runner 共用独立会话、各自使用进程组。停止方确认整次运行退出后写完成标记。
"""
import json
import os
import subprocess
import sys
import time
import urllib.request
from pathlib import Path

if __package__:
    from . import agent_sessions, cli_processes
else:
    # 脚本方式运行（python3 task_hook_runner.py <meta.json>，派发主路径）：
    # app/ 在 sys.path[0]，但 agent_sessions 是包内相对导入，必须把仓库根目录
    # 补进 sys.path 后以 app.agent_sessions 身份加载，否则 ImportError 即死。
    sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
    from app import agent_sessions, cli_processes

# 心跳文件 touch 间隔（秒）：等待 CLI 与回调重试期间每片时间 touch 一次，
# 调度员对账以 mtime 判断本进程是否存活（文件信号，不探进程）。
HEARTBEAT_INTERVAL = 15.0


def _touch_heartbeat(meta_file: Path) -> None:
    """touch 本 run 的心跳文件（best-effort：失败不影响执行）。"""
    try:
        cli_processes.artifact(meta_file, "heartbeat").touch()
    except OSError:
        pass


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


def _session_id_from_log(log_path: str) -> str:
    """从本次 run 日志解析 CLI session id（codex "session id: uuid"、
    opcnode/ACP 首行 "session_id=ses_…"）。读全量日志（设上限防异常大文件），
    避免"session id 行在日志开头、被 tail 截掉"的漏解析。"""
    try:
        with open(log_path, "rb") as f:
            data = f.read(8 << 20)
    except OSError:
        return ""
    return agent_sessions.parse_cli_session_id(data.decode("utf-8", errors="replace")) or ""


def _post_event(url: str, body: dict, retries: int, interval: float,
                heartbeat=None) -> tuple[bool, str]:
    """POST 完成事件，有限次重试（调度员重启窗口内回调失败可被后续重试跨过）。

    每次尝试前 touch 心跳：投递阶段同样是"runner 活着"的文件信号。
    """
    data = json.dumps(body, ensure_ascii=False).encode("utf-8")
    last_err = ""
    for attempt in range(1, retries + 1):
        if heartbeat:
            heartbeat()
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


def _record_cli_pid(run_id, cli_pid: int) -> None:
    """CLI 真实 pid/pgid 落库（best-effort：失败不阻断执行，pids.json 仍是权威来源）。"""
    try:
        sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
        from app import db  # 脚本进程按需导入；cwd=项目根，venv 环境依赖齐全
        info = cli_processes.process(cli_pid) or {}
        db.set_run_cli_pid(run_id, cli_pid, info.get("pgid"))
    except Exception as exc:  # noqa: BLE001
        print(f"[task-hook] CLI pid 落库失败（忽略，pids.json 仍可用）: {exc}", flush=True)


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

    meta_file = Path(meta_path)
    _touch_heartbeat(meta_file)  # 首跳：启动即写，调度员对账据此识别"runner 在途"
    with cli_processes.file_lock(cli_processes.artifact(meta_file, "launch.lock")):
        if cli_processes.artifact(meta_file, "stop.json").exists():
            return 0
        identities = {"boot_id": cli_processes.BOOT_ID,
                      "runner": cli_processes.process(os.getpid())}
        cli_processes.write_json(cli_processes.artifact(meta_file, "pids.json"), identities)
        stdin_file = open(prompt_path, "rb") if prompt_path else subprocess.DEVNULL
        try:
            with open(log_path, "ab") as log_file:
                # CLI 组独立，仍留在 runner 会话中，超时可单独停止 CLI。
                proc = subprocess.Popen(
                    argv, stdin=stdin_file, stdout=log_file, stderr=subprocess.STDOUT,
                    cwd=cwd, env=meta.get("env") or None, process_group=0,
                )
            identities["cli"] = cli_processes.process(proc.pid)
            cli_processes.write_json(cli_processes.artifact(meta_file, "pids.json"), identities)
            _record_cli_pid(meta["run_id"], proc.pid)
        finally:
            if stdin_file is not subprocess.DEVNULL:
                stdin_file.close()
    def cli_group():
        return [p for p in cli_processes.session_members(identities["runner"])
                if p["pgid"] == proc.pid]

    # 分片等待 CLI 退出，每片 touch 一次心跳文件（runner 存活的文件信号，
    # 调度员对账据此判断"钩子是否还会回来"，绝不探活本进程）。
    # 整体超时语义不变：超过 timeout 只结束 CLI 组，runner 仍负责写退出标记。
    exit_code: int = 0
    status: str | None = None
    error: str | None = None
    deadline = (started + timeout) if timeout else None
    while True:
        _touch_heartbeat(meta_file)
        try:
            exit_code = proc.wait(timeout=HEARTBEAT_INTERVAL)
            break
        except subprocess.TimeoutExpired:
            pass
        if deadline is not None and time.monotonic() >= deadline:
            if not cli_processes.terminate_groups(cli_group):
                raise RuntimeError("CLI 超时后仍未退出")
            proc.wait()
            exit_code = 124
            status = "timeout"
            error = f"执行超过 {int(timeout)}s，已终止"
            break
    if status is None:
        status = "done" if exit_code == 0 else "failed"
        error = None if exit_code == 0 else f"CLI 以退出码 {exit_code} 结束"
    if cli_group() and not cli_processes.terminate_groups(cli_group):
        raise RuntimeError("CLI 退出后仍有进程占用执行组")
    duration_ms = int((time.monotonic() - started) * 1000)

    # 完成标记文件：hook 重试耗尽时的兜底数据源（对账扫描据此收尾）
    exit_info = {
        "run_id": meta["run_id"], "status": status, "exit_code": exit_code,
        "error": error, "duration_ms": duration_ms, "finished_at": time.time(),
    }
    if cli_processes.artifact(meta_file, "stop.json").exists():
        return 0
    cli_processes.write_json(Path(exit_path), exit_info)

    tail_log = _read_log_tail(log_path)
    payload = dict(meta.get("payload") or {})
    payload.update({
        "run_id": meta["run_id"], "status": status, "exit_code": exit_code,
        "error": error, "duration_ms": duration_ms,
        "output": tail_log, "output_tail": tail_log,
        "log_path": log_path, "exit_path": exit_path,
    })
    # 源头带 CLI session id：派发时未预生成（codex / opcnode 等由 CLI 侧生成）→
    # 从本次 run 日志解析实际 id 写入 payload，服务端免回查 ~/.codex/sessions 等文件。
    cli_session_id = payload.get("cli_session_id")
    if not isinstance(cli_session_id, str) or not cli_session_id.strip():
        cli_session_id = _session_id_from_log(log_path)
    cli_session_id = (cli_session_id or "").strip()
    if cli_session_id:
        payload["cli_session_id"] = cli_session_id
    tail = tail_log
    label = payload.get("label") or payload.get("agent") or "agent"
    first_line = tail.splitlines()[0][:120] if tail else ""
    content = (f"{label} 任务结束：status={status} exit_code={exit_code} "
               f"run_id={meta['run_id']} {first_line}")
    if cli_session_id:
        content += f" [session: {cli_session_id}]"
    body = {
        "event_name": "agent_completed",
        "channel": "agent_hook",
        "source": "task_hook_runner",
        "session_id": meta.get("session_id") or "default",
        "content": content,
        "payload": payload,
        "metadata": {"hook": "task_hook_runner", "meta_path": meta_path},
    }
    ok, err = _post_event(meta["hook_url"], body,
                          int(meta.get("retry_times") or 6),
                          float(meta.get("retry_interval") or 3),
                          heartbeat=lambda: _touch_heartbeat(meta_file))
    # 投递结束标记（文件信号）：无论成功/重试耗尽，此后不会再有事件从本次
    # 运行发出——调度员对账可据此安全按 .exit.json 收尾，不再依赖进程探活。
    cli_processes.write_json(cli_processes.artifact(meta_file, "hook.json"), {
        "run_id": meta["run_id"], "delivered": bool(ok), "error": err,
        "finished_at": time.time(),
    })
    if not ok:
        # 明确降级：不静默。事件没送出去，.exit.json/log 已落盘，
        # 等启动对账或下一次完成事件触发扫描时收尾。
        print(f"[task-hook] ⚠️ 完成事件重试耗尽（降级为标记文件对账）: {err}", flush=True)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main())
