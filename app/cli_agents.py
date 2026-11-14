# -*- coding: utf-8 -*-
"""CLI agent 执行器：把任务派发给本机 codex / claude / codebuddy。

派发解耦（hook 驱动回报，无监督进程）：
- 每个 run 以独立会话（setsid / start_new_session=True）拉起
  `python3 task_hook_runner.py <meta.json>`，脱离调度员进程生命周期——
  调度员重启不会带走正在执行的 agent；stdout/stderr 重定向到
  data/task_runs/<run_id>.log，退出码由 hook 执行器写入 <run_id>.exit.json。
- 完成回报走 hook：task_hook_runner 在 CLI 结束后向调度员本地事件入口
  （POST /api/events，event_name=agent_completed）推"状态 + 退出码 + 输出
  文件路径 + 摘要"，有限次重试跨过调度员重启窗口。
- 降级路径（明确说明，不静默）：若某 agent/环境完全不支持上述回调（回调
  重试耗尽、或进程被外部杀死），.exit.json + log 留在磁盘，由启动对账
  （reconcile_stale_runs）或下一次完成事件触发扫描收尾。
- 进程内不再等待/监督 agent 结果：run_cli_agent 提交后立即返回；
  也没有独立的监督/轮询进程（task_hook_runner 与 CLI 同生命周期，随其结束
  而退出，属于该次派发的 detached 进程树本身）。
- 兜底对账只依据**文件信号**（runner 心跳 .heartbeat、投递结束标记
  .hook.json、完成标记 .exit.json），绝不轮询/探活子进程；进程级操作
  （killpg 等）仅发生在用户主动点停（stop_run）的链路上。
"""
import asyncio
import json
import os
import re
import subprocess
import sys
import time
import threading
from contextlib import contextmanager
from functools import wraps
from pathlib import Path

from . import agent_sessions, cli_breaker, cli_processes, config, db, \
    profile_sessions, quota_guard

_emit_fn = None  # 类型：(event: str, payload: dict) -> None

_HOOK_RUNNER = Path(__file__).resolve().parent / "task_hook_runner.py"


async def _noop_emit(event: str, payload: dict) -> None:
    pass


_lifecycle_lock = threading.RLock()
_lifecycle_state = threading.local()


@contextmanager
def run_lifecycle():
    """串行执行停止、派发、认领和对账，含共享运行目录上的跨进程锁。"""
    with _lifecycle_lock:
        if getattr(_lifecycle_state, "locked", False):
            yield
            return
        with cli_processes.file_lock(config.TASK_RUNS_DIR / ".lifecycle.lock"):
            _lifecycle_state.locked = True
            try:
                yield
            finally:
                _lifecycle_state.locked = False


def _serialized(fn):
    @wraps(fn)
    def run(*args, **kwargs):
        with run_lifecycle():
            return fn(*args, **kwargs)
    return run


def _pid_alive(pid: int | None) -> bool:
    return cli_processes.alive(cli_processes.process(pid))


def _run_meta_path(row: dict) -> Path:
    if row.get("exit_path"):
        return Path(row["exit_path"]).with_suffix("").with_suffix(".meta.json")
    return config.TASK_RUNS_DIR / f"{row['id']}.meta.json"


def _run_identities(row: dict, meta_path: Path) -> list[dict] | None:
    """从已记录身份或仍在运行的旧 runner 恢复可验证的进程会话。"""
    stopped = cli_processes.read_json(cli_processes.artifact(meta_path, "stop.json"))
    if stopped.get("boot_id") == cli_processes.BOOT_ID and stopped.get("identities") is not None:
        return stopped["identities"]
    recorded = cli_processes.read_json(cli_processes.artifact(meta_path, "pids.json"))
    if recorded:
        if recorded.get("boot_id") != cli_processes.BOOT_ID:
            return []
        return [p for p in (recorded.get("runner"), recorded.get("cli")) if p]
    runner = cli_processes.process(row.get("pid"))
    meta = cli_processes.read_json(meta_path)
    if runner and cli_processes.matches_runner(runner["pid"], meta_path, _HOOK_RUNNER):
        if meta.get("managed_processes"):
            return [runner]
        children = [p for p in cli_processes.processes() if p["ppid"] == runner["pid"]]
        # 旧 runner 没有启动闸门。只有在子进程已经 setsid 或已写完退出标记时才定位。
        if children and all(p["sid"] == p["pid"] for p in children):
            return [runner, *children]
        if row.get("exit_path") and Path(row["exit_path"]).is_file():
            return [runner]
        return None
    if meta.get("managed_processes") and not cli_processes.alive(runner):
        return []
    if row["status"] == "queued" or (not row.get("pid") and not meta):
        return []
    return None  # 老 runner 已消失或 PID 已复用，无法安全定位孤儿 CLI


def _run_members(identities: list[dict]) -> list[dict]:
    return list({p["pid"]: p for identity in identities
                 for p in cli_processes.session_members(identity)}.values())


@_serialized
def stop_run(row: dict, reason: str) -> bool:
    """关闭启动闸门，确认 CLI 和 runner 退出后才持久化 terminated。"""
    current = db.get_run(row["id"])
    if not current or current["status"] not in ("running", "queued", "stopping"):
        return False
    meta_path = _run_meta_path(current)
    stop_path = cli_processes.artifact(meta_path, "stop.json")
    with cli_processes.file_lock(cli_processes.artifact(meta_path, "launch.lock")):
        identities = _run_identities(current, meta_path)
        # 停止处理中即使迟到 hook 到达，也不得改写结果或拉起排队项。
        cli_processes.write_json(stop_path, {"reason": reason, "run_id": current["id"],
                                            "boot_id": cli_processes.BOOT_ID,
                                            "identities": identities})
        db.mark_run_stopping(current["id"], reason)
    if identities is None:
        print(f"[cli-agents] run#{current['id']} 无法核验旧进程身份，等待人工确认",
              flush=True)
        return False
    try:
        cli_pid = identities[-1]["pid"] if current["agent_name"] == "opcnode" and len(identities) > 1 else None
        dead = cli_processes.terminate_groups(lambda: _run_members(identities),
                                             graceful_pid=cli_pid)
    except (OSError, RuntimeError) as exc:
        print(f"[cli-agents] run#{current['id']} 停止失败: {exc}", flush=True)
        return False
    if not dead:
        print(f"[cli-agents] run#{current['id']} 仍有活进程，保留 stopping", flush=True)
        return False
    exit_path = Path(current["exit_path"]) if current.get("exit_path") else cli_processes.artifact(meta_path, "exit.json")
    # 停止链路同步把 CLI 真实身份回填 DB（runner 落库失败的兜底），便于排查存档
    recorded = cli_processes.read_json(cli_processes.artifact(meta_path, "pids.json"))
    cli_info = recorded.get("cli") if recorded.get("boot_id") == cli_processes.BOOT_ID else None
    if cli_info and cli_info.get("pid") != current.get("cli_pid"):
        try:
            db.set_run_cli_pid(current["id"], cli_info["pid"], cli_info.get("pgid"))
        except OSError as exc:
            print(f"[cli-agents] run#{current['id']} cli_pid 回填失败（忽略）: {exc}", flush=True)
    cli_processes.write_json(exit_path, {"run_id": current["id"], "status": "terminated",
                                         "exit_code": None, "error": reason,
                                         "signal": "SIGTERM;SIGKILL",
                                         "duration_ms": 0, "finished_at": time.time()})
    if not current.get("exit_path"):
        db.set_run_paths(current["id"], current.get("log_path"), str(exit_path))
    print(f"[cli-agents] run#{current['id']} 已确认 runner/CLI 全部退出", flush=True)
    return db.finish_run(current["id"], "terminated", None, reason, 0, current.get("output") or "")


def _truncate(text: str, limit: int, head_ratio: float = 0.6) -> str:
    if len(text) <= limit:
        return text
    head = int(limit * head_ratio)
    tail = limit - head
    return text[:head] + "\n\n...[输出过长，中间已截断]...\n\n" + text[-tail:]


def _inject_permission_args(agent_name: str, argv: list[str]) -> list[str]:
    """按 config.CLI_PERMISSION_ARGS 注入权限放行参数（已存在则去重）。

    codex 的选项必须插在子命令 "exec" 之后（resume 是子命令，放尾部会被当成
    位置参数报错）；其余 agent 追加到尾部。
    """
    perm = list(config.CLI_PERMISSION_ARGS.get(agent_name, []))
    if not perm:
        return argv
    argv = list(argv)
    if argv and argv[0] == "codex" and "exec" in argv:
        pos = argv.index("exec") + 1
    else:
        pos = len(argv)
    for arg in perm:
        if arg not in argv:
            argv.insert(pos, arg)
            pos += 1
    return argv


# cwd 解析的工作根目录：只在这些白名单根下匹配项目，绝不落到 /tmp 或系统目录
CWD_WORKSPACE_ROOTS = [Path("/home/volsifly/AI-WORK-SPACE")]


def _is_writable_dir(p: Path) -> bool:
    return p.is_dir() and os.access(p, os.W_OK)


def resolve_cwd(agent_name: str, task: str, session_id: str,
                explicit: str | None = None) -> Path:
    """智能挑选 CLI 执行工作目录（优先级从高到低，绝不默认 /tmp）：

    ① 任务显式指定的目录（workdir_override / 任务文本里出现的绝对路径）——
       存在且可写才采用；
    ② 任务关键词命中已知项目根（CWD_WORKSPACE_ROOTS 下的一级目录名，
       如任务里提到 "agent-hub" 命中 /home/volsifly/AI-WORK-SPACE/agent-hub）；
    ③ 会话专属可写目录 agent_workspace/<session_id>（默认会话即
       agent_workspace/default，保持既有 session 机制不变）；
    ④ 以上全部不可写 → agent_workspace/<agent>/scratch 自动创建兜底。
    返回值会记入 agent_runs.cwd 与日志，便于排查。
    """
    fallback = config.WORKSPACE_DIR / agent_name / "scratch"

    def _take(p: Path, why: str) -> Path:
        print(f"[cli-agents] cwd 解析 agent={agent_name} -> {p}（{why}）", flush=True)
        return p

    # ① 显式指定：override 优先，其次任务文本中的既有绝对路径
    candidates: list[tuple[Path, str]] = []
    if explicit:
        candidates.append((Path(explicit).expanduser(), "显式 override"))
    for m in re.findall(r"/(?:home|root|data|mnt|srv)[^\s\"'`,;)）】]*", task or ""):
        candidates.append((Path(m), "任务文本中的路径"))
    for raw, why in candidates:
        try:
            p = raw.resolve()
        except OSError:
            continue
        if _is_writable_dir(p):
            return _take(p, why)
        print(f"[cli-agents] cwd 候选不可用（{why}）: {p}，继续降级", flush=True)

    # ② 关键词匹配已知项目根（白名单根下的一级目录名出现在任务文本中）
    for root in CWD_WORKSPACE_ROOTS:
        if not root.is_dir():
            continue
        for child in sorted(root.iterdir()):
            if child.is_dir() and child.name in (task or "") and _is_writable_dir(child):
                return _take(child, f"任务关键词命中项目根 {root}")

    # ③ 会话专属目录（既有行为）；不可写 → ④ agent scratch 兜底
    session_dir = config.WORKSPACE_DIR / session_id
    session_dir.mkdir(parents=True, exist_ok=True)
    if _is_writable_dir(session_dir):
        return _take(session_dir, "会话工作目录（默认）")
    fallback.mkdir(parents=True, exist_ok=True)
    return _take(fallback, "会话目录不可写，回退 agent scratch")


def _build_argv(spec: dict, workdir: str, cli_session_id: str | None,
                reuse: bool, agent_name: str = "") -> list[str]:
    """构造 CLI argv：复用时用 resume 模板；新建时若支持则用 --session-id 固定 id。

    占位符用 replace 而非 str.format：argv 里可能含内联脚本（花括号会被 format 误解析）。
    """
    def _sub(tpl: str) -> str:
        return tpl.replace("{workdir}", workdir).replace("{cli_session_id}",
                                                         cli_session_id or "")

    sess = spec.get("session") or {}
    if reuse and cli_session_id and sess.get("resume_argv"):
        return [_sub(a) for a in sess["resume_argv"]]
    argv = [_sub(a) for a in spec["argv"]]
    force = sess.get("force_id_argv")
    if force and cli_session_id:
        argv += [_sub(a) for a in force]
    return argv


@_serialized
def stop_cli_session(cli_session_id: str, reason: str = "用户变更内容，已停止",
                     *, promote: bool = True) -> list[int]:
    return _stop_queue(f"cli:{cli_session_id}", reason, promote=promote)


def _stop_queue(queue_key: str, reason: str, *, promote: bool) -> list[int]:
    rows = db.get_queue_runs(queue_key, "running", "stopping")
    stopped = [row["id"] for row in rows if stop_run(row, reason)]
    if promote and stopped and not db.get_queue_runs(queue_key, "running", "stopping"):
        _promote_next_queued(queue_key)
    return stopped


def compose_prompt(task: str) -> str:
    """把任务描述包装成发给 CLI 的最终 prompt。

    注意：刻意不把聊天记录原文带进来——派发方（调度 LLM 或用户 @前缀）
    必须给出自包含的任务描述，CLI agent 只看任务本身。
    末尾固定附加澄清机制说明（由代码保证，不依赖调度 LLM 记得写）：
    CLI agent 应先自行探索解决，确实无法继续才把问题带回来。
    """
    hint = (
        "补充说明：执行时如遇到缺少关键信息的情况，先尽力探索（读文件、查工具、"
        "查资料）自行解决，或按任务中写明的假设继续；只有探索后仍无法继续时，"
        "才在输出末尾以【需要用户澄清】列出具体问题。"
    )
    return f"<task>\n{task}\n\n{hint}\n</task>"


# ---------- 派发解耦：独立会话提交 + hook 回调 ----------


def _diagnose_fast_failure(row: dict, status: str, exit_code,
                           duration_ms: int) -> str:
    """0 秒退出 / exit=None 时的失败诊断（目标 D）：

    把 CLI 的 stdout/stderr 原始尾部（log 文件）与完整启动参数追加进执行记录，
    便于定位"启动阶段就挂"类故障（如 codex thread-store conflict、空 session id）。
    非快速失败返回空串；读不到日志/参数时给出明确占位说明，绝不抛异常。
    """
    try:
        if not cli_breaker.is_fast_failure(status, exit_code, duration_ms):
            return ""
        parts = [f"\n[启动失败诊断 status={status} exit={exit_code} "
                 f"duration={duration_ms}ms]"]
        meta_path = config.TASK_RUNS_DIR / f"{row['id']}.meta.json"
        if meta_path.exists():
            try:
                meta = json.loads(meta_path.read_text(encoding="utf-8"))
                argv = meta.get("argv") or []
                if argv:
                    parts.append("启动命令: " + " ".join(str(a) for a in argv))
                sess = (meta.get("payload") or {}).get("cli_session_id")
                if sess:
                    parts.append(f"cli_session_id={sess} "
                                 f"session_reused={(meta.get('payload') or {}).get('session_reused')}")
            except Exception as exc:  # noqa: BLE001
                parts.append(f"meta.json 解析失败: {exc}")
        else:
            parts.append("meta.json 不存在（run 文件已被清理？）")
        log_path = row.get("log_path")
        tail = ""
        if log_path and Path(log_path).exists():
            try:
                raw = Path(log_path).read_text(encoding="utf-8", errors="replace")
                tail = raw[-4000:] if len(raw) > 4000 else raw
            except OSError as exc:
                tail = f"（日志读取失败: {exc}）"
        else:
            tail = f"（日志文件不存在: {log_path}——CLI 可能在写日志前就已退出）"
        parts.append("stderr/stdout 尾部:\n" + (tail.strip() or "（日志为空——"
                     "进程未产出任何输出即退出）"))
        print(f"[cli-agents] run#{row['id']} 快速失败，已写入诊断"
              f"（{len(tail)} 字节日志尾部）", flush=True)
        return "\n".join(parts) + "\n"
    except Exception as exc:  # noqa: BLE001
        print(f"[cli-agents] 快速失败诊断生成异常（忽略）: {exc}", flush=True)
        return ""


def _prepare_run_files(run_id: int, argv: list[str], workdir: Path, prompt: str,
                       use_stdin: bool):
    """生成一次派发的运行产物：prompt 文件、log 文件、meta.json。

    返回 (prompt_path, log_path, meta_path)。exit 文件路径按约定
    <run_id>.exit.json（由 task_hook_runner 写入，对账扫描读取）。
    """
    runs_dir = config.TASK_RUNS_DIR
    runs_dir.mkdir(parents=True, exist_ok=True)
    prompt_path = runs_dir / f"{run_id}.prompt"
    log_path = runs_dir / f"{run_id}.log"
    exit_path = runs_dir / f"{run_id}.exit.json"
    meta_path = runs_dir / f"{run_id}.meta.json"
    prompt_path.write_text(prompt, encoding="utf-8")
    log_path.write_text("", encoding="utf-8")
    return prompt_path if use_stdin else None, log_path, exit_path, meta_path


def _submit_detached(run_id: int, meta_path: Path) -> int:
    """以独立会话 + double-fork 拉起 task_hook_runner。

    - start_new_session：脱离调度员进程生命周期，调度员重启不带走 agent；
    - double-fork：hook 执行器由 fork 出的中间进程 exec 而来，中间进程立即退出、
      调度员 wait 它，真正的 runner 被 init 收养——调度员既不持有其句柄（无
      waitpid/轮询监督），也不会留僵尸（否则 kill(pid,0) 永远"存活"，对账误判）。
    返回 runner 的 pid。CLI 的 PID、进程组和会话由 runner 单独记录。
    """
    spawner_code = (
        "import os, sys\n"
        "pid = os.fork()\n"
        "if pid == 0:\n"
        "    fd = os.open(os.devnull, os.O_WRONLY)\n"
        "    os.dup2(fd, 1)  # runner 不得继承 stdout 管道，否则调度员会等到 CLI 结束\n"
        "    os.execv(sys.executable, [sys.executable, sys.argv[1], sys.argv[2]])\n"
        "print(pid, flush=True)\n"
        "os._exit(0)\n"
    )
    proc = subprocess.Popen(
        [sys.executable, "-c", spawner_code, str(_HOOK_RUNNER), str(meta_path)],
        stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL,
        cwd=str(config.BASE_DIR),
        start_new_session=True,  # 脱离调度员进程生命周期；重启不带走 agent
    )
    out, _ = proc.communicate(timeout=10)  # 中间进程立即退出，不阻塞、无僵尸
    pid = int(out.split()[0])
    db.set_run_pid(run_id, pid)
    return pid


@_serialized
def _promote_next_queued(queue_key: str) -> int | None:
    for row in db.get_queue_runs(queue_key, "queued"):
        meta_path = _run_meta_path(row)
        meta = cli_processes.read_json(meta_path)
        if not meta:
            db.finish_run(row["id"], "failed", None, "排队运行缺少启动信息", 0, "")
            continue
        if cli_breaker.is_stopped((meta.get("payload") or {}).get("task_id")):
            stop_run(row, "用户已停止")
            continue
        if not config.agent_enabled(row["agent_name"]):
            db.finish_run(row["id"], "failed", None, f"agent {row['agent_name']} 已停用", 0, "")
            continue
        cid = row.get("cli_session_id")
        if cid and db.cli_session_is_closed(row["agent_name"], cid):
            spec = config.get_agent_specs()[row["agent_name"]]
            argv = _inject_permission_args(
                row["agent_name"], _build_argv(spec, row["cwd"], None, False,
                                              agent_name=row["agent_name"]))
            meta["argv"] = argv
            meta["payload"].update(cli_session_id=None, session_reused=False)
            cli_processes.write_json(meta_path, meta)
            new_queue = db.run_queue_key({"session_id": row["session_id"]})
            db.reset_queued_cli_session(row["id"], new_queue, " ".join(argv))
            promoted = _promote_next_queued(new_queue)
            if promoted:
                return promoted
            continue
        if not db.claim_queued_run(row["id"], queue_key):
            return None
        try:
            meta["managed_processes"] = True
            cli_processes.write_json(meta_path, meta)
            pid = _submit_detached(row["id"], meta_path)
        except Exception as exc:
            stop_run(db.get_run(row["id"]), f"排队启动失败：{exc}")
            raise
        print(f"[cli-agents] queue：run#{row['id']} 开始执行（{queue_key}，pid={pid}）", flush=True)
        return row["id"]
    return None


def _resolve_session_for_run(row: dict, payload: dict | None) -> dict | None:
    """收尾时重建派发时的 session 归属（登记/轮换 session 复用表用）。

    派发时解析出的 session_key 随完成 hook payload 带回（权威来源）；
    payload 缺失（启动对账路径）时按派发同款规则从任务文本重算，尽力而为。
    返回值满足 agent_sessions.record_usage 的入参形状。
    """
    agent = row["agent_name"]
    key = ((payload or {}).get("session_key") or "").strip()
    if key:
        sess_row = db.find_active_session_by_key(key)
        if sess_row:
            return {"agent": agent, "session_key": sess_row["session_key"],
                    "topic": sess_row.get("topic") or "",
                    "project_path": sess_row.get("project_path") or "",
                    "session_row": sess_row}
        # 派发时 id 尚未生成（codex / opcnode 等 CLI 侧生成 id 的 agent），
        # record_usage 被跳过 → 复用表还没有该行：用派发 key + 派发同款
        # 主题/路径字段补建
        _, cleaned = agent_sessions.extract_session_key(row["task"] or "")
        return {"agent": agent, "session_key": key,
                "topic": agent_sessions.normalize_topic(cleaned),
                "project_path": agent_sessions.normalize_path(row["cwd"]),
                "session_row": None}
    try:
        return agent_sessions.resolve_session(agent, row["task"], task_id=None,
                                              project_path=row["cwd"])
    except Exception:  # noqa: BLE001
        return None


# ---------- session id 兜底扫描（profile_scan 反查，仅降级链路） ----------

# 兜底扫描最小间隔：兜底不应成为常规路径，限流防频繁扫盘（测试可改写）。
fallback_scan_interval = 30.0
_fallback_scan_last = 0.0
_fallback_scan_lock = threading.Lock()


def _fallback_scan_session_id(agent: str, cwd: str) -> str:
    """兼容兜底：完成事件 payload 与 CLI 输出都没有 session id 时，
    才扫描本机既有 session 反查（与 profile_scan 同源，rollout JSONL 已逐行解析）。
    匹配规则：agent 一致必选；项目路径命中 cwd 优先；其余按最近使用在前。
    主路径始终是事件源头携带 session id，本函数只服务降级链路。
    """
    items = profile_sessions.scan_profile_sessions()
    norm = agent_sessions.normalize_path(cwd or "")
    best: dict | None = None
    for it in items:
        if it.get("agent") != agent or not it.get("cli_session_id"):
            continue
        if best is None:
            best = it
            continue
        best_hit = bool(norm) and best.get("project_path") == norm
        it_hit = bool(norm) and it.get("project_path") == norm
        if it_hit != best_hit:
            if it_hit:
                best = it
            continue
        if (it.get("last_used_at") or "") > (best.get("last_used_at") or ""):
            best = it
    return (best or {}).get("cli_session_id") or ""


# 兜底扫描实现（测试可替换，对应 Go 侧 profileScanFallback 变量）
profile_scan_fallback = _fallback_scan_session_id


def _fallback_session_id(run_id: int, row: dict) -> str:
    """兜底入口：限流 + 日志标明走了兜底，再反查 session id。"""
    global _fallback_scan_last
    with _fallback_scan_lock:
        skip = fallback_scan_interval > 0 and \
            (time.time() - _fallback_scan_last) < fallback_scan_interval
        _fallback_scan_last = time.time()
    if skip:
        print(f"[cli-agents] run#{run_id} 无 session id，但 profile_scan 兜底扫描"
              f"距上次不足 {fallback_scan_interval:.0f}s，跳过", flush=True)
        return ""
    print(f"[cli-agents] run#{run_id} payload 与输出均无 session id，"
          f"走 profile_scan 兜底扫描（agent={row['agent_name']} cwd={row['cwd']}）",
          flush=True)
    sid = profile_scan_fallback(row["agent_name"], row["cwd"])
    if sid:
        print(f"[cli-agents] run#{run_id} profile_scan 兜底扫描命中 session id: "
              f"{sid}", flush=True)
    else:
        print(f"[cli-agents] run#{run_id} profile_scan 兜底扫描未命中"
              f"（agent={row['agent_name']}）", flush=True)
    return sid


def _finalize_run(run_id: int, status: str, exit_code, error,
                  duration_ms: int, output: str,
                  payload: dict | None = None) -> None:
    """收尾一个 run 台账；随后拉起同 session 排队中的下一个。

    session id 同步（复用表 agent_sessions）：
    - 事件 payload 自带 cli_session_id（codex thread id / ACP session id，
      源头回报）优先；缺失再从输出解析并补登记（agent_sessions 约定
      "首次派发完成后解析 id 落库"）；
    - ACP（opcnode）resume 失败时适配器已进程内降级新建并完成任务 → 输出含
      session_load_failed 标记 + 新 id：把复用表轮换到新 id，不重派任务；
    - payload 与输出均无 id 时才走 profile_scan 文件扫描兜底（30s 限流）。
    """
    row = db.get_run(run_id)
    if not row or row["status"] not in ("running", "queued"):
        return  # 已被停止/对账收尾过，不覆盖
    if re.search(r"EACCES|permission denied|EPERM|read-only file system",
                 output or "", re.IGNORECASE):
        print(f"[cli-agents] ⚠️ 检测到权限类报错 run_id={run_id} "
              f"exit_code={exit_code}；请检查任务输出与目录权限", flush=True)
    if not db.finish_run(run_id, status, exit_code, error, duration_ms, output):
        return
    queue_key = db.run_queue_key(row)
    output = output or ""
    cli_session_id = row.get("cli_session_id")
    # session id 来源优先级（源头回报优先，免回查会话文件）：
    # ① 事件 payload 自带的 cli_session_id（codex thread id / ACP session id）；
    # ② 兼容旧行为：从 CLI 输出文本解析。
    parsed = ((payload or {}).get("cli_session_id") or "").strip() \
        or agent_sessions.parse_cli_session_id(output)
    if not cli_session_id:
        # session id 收尾：codex / opcnode（ACP）等 id 从事件/输出解析（补写一次）
        if parsed:
            db.set_run_session(run_id, parsed, False)
            cli_session_id = parsed
            resolved = _resolve_session_for_run(row, payload)
            if resolved:
                agent_sessions.record_usage(resolved, cli_session_id=parsed)
                print(f"[cli-agents] run#{run_id} 解析出 session id 并登记复用表: "
                      f"{parsed}", flush=True)
    elif parsed and parsed != cli_session_id and \
            agent_sessions.looks_like_resume_failure(output):
        # ACP resume 失败已降级新建并完成任务：复用表轮换到新 session id
        print(f"[cli-agents] run#{run_id} session 轮换 {cli_session_id} → {parsed}"
              f"（resume 失败降级，任务已在降级 session 完成）", flush=True)
        db.set_run_session(run_id, parsed, False)
        cli_session_id = parsed
        resolved = _resolve_session_for_run(row, payload)
        if resolved:
            agent_sessions.record_usage(resolved, cli_session_id=parsed)
    # 兼容兜底：payload 与输出都拿不到 session id（如 agent 未暴露、旧版 hook 脚本）
    # 才回落 profile_scan 文件扫描反查；主路径始终是事件源头携带。
    if not cli_session_id:
        sid = _fallback_session_id(run_id, row)
        if sid:
            db.set_run_session(run_id, sid, False)
            cli_session_id = sid
            resolved = _resolve_session_for_run(row, payload)
            if resolved:
                agent_sessions.record_usage(resolved, cli_session_id=sid)
    if row.get("session_reused") and status == "failed" and row.get("cli_session_id") and \
            agent_sessions.looks_like_resume_failure(output):
        db.close_cli_session(row["agent_name"], row["cli_session_id"])
    _promote_next_queued(queue_key)


@_serialized
def finalize_run_from_event(payload: dict) -> dict | None:
    """完成 hook 事件的落账处理：更新 agent_runs + 拉起排队中的下一个 run。

    payload 即 task_hook_runner 推送的 agent_completed 事件载荷（含 run_id/
    status/exit_code/duration_ms/output/log_path）。best-effort：任何异常只记
    日志，不影响事件总线的后续消费。
    resume 不被 CLI 支持时在此降级：关闭旧 session，按原参数新建重派一次。
    """
    run_id = payload.get("run_id")
    try:
        run_id = int(run_id)
    except (TypeError, ValueError):
        return None
    row = db.get_run(run_id)
    if not row:
        return None
    task_id = str(payload.get("task_id") or "")
    status = payload.get("status") or "failed"
    output = payload.get("output") or ""
    duration_ms = int(payload.get("duration_ms") or 0)

    # stop 标记按 run 持久化，任务 ID 缺失或服务重启也能挡住迟到回调。
    if row["status"] in ("stopping", "terminated", "canceled") or \
            cli_processes.artifact(_run_meta_path(row), "stop.json").exists() or \
            cli_breaker.is_stopped(task_id):
        return {"run_id": run_id, "status": row["status"], "stopped": True}

    # 0 秒失败诊断（目标 D）：原始 stderr/stdout 尾部 + 启动参数写进执行记录
    # 仅对尚未收账的 run 生效：重复 hook 不重复诊断、不重复累计熔断计数
    if row["status"] not in ("running", "queued"):
        return {"run_id": run_id, "status": row["status"], "already_finalized": True}
    diag = _diagnose_fast_failure(row, status, payload.get("exit_code"), duration_ms)

    _finalize_run(run_id, status, payload.get("exit_code"),
                  payload.get("error"),
                  duration_ms, output + diag,
                  payload=payload)

    # 熔断计数（目标 A）：快速失败累计到阈值 → 退避期内拒绝自动改派
    cli_breaker.note_run_finished(task_id, status, payload.get("exit_code"),
                                  duration_ms, agent=row["agent_name"],
                                  cli_session_id=row.get("cli_session_id"))

    # 额度兜底记录（quota_guard）：输出命中 usage limit → 记失败与解析出的
    # 恢复时间，派发预检在面板不可达时据此拒派。落账为主，本记录失败只记日志
    try:
        quota_guard.record_usage_limit_failure(row["agent_name"], output)
    except Exception as exc:  # noqa: BLE001
        print(f"[cli-agents] usage-limit 记录失败（忽略）: {exc}", flush=True)

    # resume 降级：CLI 不支持 resume / session 失效 → 关闭旧 session，新建重跑一次
    # （熔断/退避/停止期间不自动重跑，避免无限降级循环）
    if row.get("session_reused") and status == "failed" and \
            agent_sessions.looks_like_resume_failure(output) and \
            payload.get("allow_fallback", True) and not cli_breaker.blocked_reason(task_id):
        print(f"[cli-agents] resume 疑似不被支持（agent={row['agent_name']}），"
              f"降级新建重跑 run#{run_id}", flush=True)
        try:
            loop = asyncio.get_running_loop()
            retry = loop.create_task(run_cli_agent(
                row["agent_name"], row["task"], row["session_id"], row["message_id"],
                workdir_override=row["cwd"], task_id=task_id or None,
                session_key=(payload.get("session_key") or "").partition("|named|")[2] or None,
                force_new_session=True, _allow_fallback=False,
            ))
            _track_dispatch(retry, row["session_id"], task_id or None)
        except RuntimeError:
            # 无事件循环（启动对账等同步上下文）：降级重跑无法发起，明确说明不静默
            print(f"[cli-agents] resume 降级重跑未发起（无事件循环，"
                  f"run#{run_id} 需手动重派）", flush=True)
    return {"run_id": run_id, "status": status}


async def run_cli_agent(agent_name: str, task: str,
                        session_id: str, message_id: int | None,
                        workdir_override: str | None = None,
                        session_key: str | None = None,
                        task_id: str | None = None,
                        session_policy: str = "queue",
                        force_new_session: bool = False,
                        _allow_fallback: bool = True,
                        emit=_noop_emit) -> dict:
    """独立会话提交一个 CLI agent 任务，**提交即返回**（不等待执行结果）。

    返回摘要 dict：status="running"（已 detached 拉起）或 "queued"
    （同 cli_session 有执行在跑且 policy=queue）；执行结果由完成 hook
    （task_hook_runner → POST /api/events）异步回报。

    session 复用 / 并发语义（session_policy）与原实现一致：
    - "queue"（默认）：同 cli_session 已有 running 时本 run 落 status='queued'，
      前序结束回调拉起下一个；
    - "restart"（变更内容）：先按 pid killpg 停掉该 session 正在运行的执行
      （置 canceled），再立即提交本次执行。
    resume 不被 CLI 支持时的降级新建重跑移到 finalize_run_from_event（hook 回来后）。
    """
    summary, progress = _start_cli_run(
        agent_name, task, session_id, message_id, workdir_override,
        session_key, task_id, session_policy, force_new_session, _allow_fallback,
    )
    await emit("run_started", progress)
    return summary


@_serialized
def _start_cli_run(agent_name, task, session_id, message_id, workdir_override,
                   session_key, task_id, session_policy, force_new_session, _allow_fallback):
    config.require_agent_enabled(agent_name)
    # 熔断/退避/停止期间拒绝发起（目标 A/C）：不换 agent 轮转、不无人值守重试
    blocked = cli_breaker.blocked_reason(task_id)
    if blocked:
        raise cli_breaker.CircuitOpenError(blocked)
    spec = config.get_agent_specs()[agent_name]
    # 智能挑选工作目录（显式 > 任务关键词命中项目根 > 会话目录 > agent scratch，
    # 绝不默认 /tmp），解析结果随 run 落库与日志
    workdir = resolve_cwd(agent_name, task, session_id, explicit=workdir_override)
    workdir.mkdir(parents=True, exist_ok=True)

    resolved = agent_sessions.resolve_session(
        agent_name, task, task_id=task_id, project_path=str(workdir),
        explicit_key=session_key or "", force_new=force_new_session,
    )
    # 该 cli_session 近期快速失败（疑似 thread/session 锁死）→ 关闭旧 session，
    # 强制全新 session，而不是 resume 复用（避免重蹈 codex active-writer 冲突）
    if resolved["reused"] and \
            cli_breaker.session_suspect(agent_name, resolved.get("cli_session_id")):
        print(f"[cli-agents] 派发前自愈：cli_session={resolved['cli_session_id']} "
              f"近期快速失败，关闭并强制新建 session", flush=True)
        agent_sessions.mark_resume_failed(resolved)
        resolved = agent_sessions.resolve_session(
            agent_name, task, task_id=task_id, project_path=str(workdir),
            explicit_key=session_key or "", force_new=True,
        )
    reused = resolved["reused"]
    cli_session_id = resolved["cli_session_id"]
    # 新建且 CLI 支持 --session-id：预生成固定 id，复用与落库都确定无疑
    if not reused and resolved.get("can_resume") and \
            (spec.get("session") or {}).get("force_id_argv"):
        cli_session_id = agent_sessions.generate_cli_session_id()

    argv = _inject_permission_args(
        agent_name, _build_argv(spec, str(workdir), cli_session_id, reused,
                                agent_name=agent_name))
    # session 行派发即落库（不只执行结束才写）：并发派发才能在此刻查到可复用 session
    if cli_session_id:
        agent_sessions.record_usage(
            resolved, cli_session_id=cli_session_id,
            task_id=task_id, message_id=message_id,
        )
    prompt = compose_prompt(task)
    command_display = " ".join(argv)
    print(f"[cli-agents] agent={agent_name} session_key={resolved['session_key'][:80]} "
          f"cli_session={cli_session_id} reused={reused} "
          f"reason={resolved['reason']} policy={session_policy}", flush=True)

    # 没有 CLI session ID 时仍按调度会话排队。
    queue_key = db.run_queue_key({"session_id": session_id, "cli_session_id": cli_session_id})
    active = db.get_queue_runs(queue_key, "running", "stopping")
    queued = False
    if session_policy == "restart":
        if active:
            _stop_queue(queue_key, "用户变更内容，已停止（新任务要求重做）", promote=False)
            if db.get_queue_runs(queue_key, "running", "stopping"):
                raise RuntimeError("旧 CLI 尚未确认退出，已拒绝提交重做任务")
    else:
        queued = bool(active or db.get_queue_runs(queue_key, "queued"))
    if message_id is None and task_id:
        message_id = (db.get_task(task_id) or {}).get("message_id")

    run_id = db.insert_run(
        session_id=session_id, message_id=message_id, agent_name=agent_name,
        task=task, prompt=prompt, command=command_display, cwd=str(workdir),
        cli_session_id=cli_session_id, session_reused=reused,
        status="queued" if queued else "running", queue_key=queue_key,
    )
    # 运行产物（prompt/log/exit/meta）+ 派发参数持久化：
    # meta.json 里含完整 argv 与回调载荷基础字段，排队 run 被拉起时直接复用
    prompt_path, log_path, exit_path, meta_path = _prepare_run_files(
        run_id, argv, workdir, prompt, bool(spec.get("stdin_prompt")))
    db.set_run_paths(run_id, str(log_path), str(exit_path))
    # npm/包安装类任务的可写 prefix：避免全局装包落到系统默认目录触发 EACCES
    npm_prefix = config.WORKSPACE_DIR / agent_name / config.CLI_NPM_PREFIX_DIRNAME
    try:
        npm_prefix.mkdir(parents=True, exist_ok=True)
    except OSError:
        npm_prefix = workdir
    child_env = dict(os.environ)
    child_env["npm_config_prefix"] = str(npm_prefix)
    meta = {
        "run_id": run_id,
        "managed_processes": True,
        "session_id": session_id,
        "argv": argv,
        "cwd": str(workdir),
        "prompt_path": str(prompt_path) if prompt_path else None,
        "log_path": str(log_path),
        "exit_path": str(exit_path),
        "timeout": config.CLI_TIMEOUT_SECONDS,
        "hook_url": config.AGENT_HUB_HOOK_URL,
        "retry_times": config.HOOK_RETRY_TIMES,
        "retry_interval": config.HOOK_RETRY_INTERVAL_SECONDS,
        "payload": {
            "agent": agent_name, "label": spec["label"], "task": task,
            "cwd": str(workdir), "task_id": task_id,
            "cli_session_id": cli_session_id, "session_reused": reused,
            "allow_fallback": _allow_fallback,
            # 派发时解析的 session_key 随 hook 带回：收尾时据此登记/轮换复用表
            "session_key": resolved["session_key"],
        },
        "env": {k: v for k, v in child_env.items()},
    }
    cli_processes.write_json(meta_path, meta)

    pid = None
    if not queued:
        try:
            pid = _submit_detached(run_id, meta_path)
        except Exception:
            stop_run(db.get_run(run_id), "启动失败，已关闭运行入口")
            raise
    elif not active:
        _promote_next_queued(queue_key)
        row = db.get_run(run_id)
        queued, pid = row["status"] == "queued", row["pid"]
    progress = {
        "run_id": run_id, "agent": agent_name, "label": spec["label"],
        "command": command_display, "cwd": str(workdir), "task": task,
        "cli_session_id": cli_session_id, "session_reused": reused,
        "queued": queued, "pid": pid,
        "log_path": str(log_path),
    }
    summary = {
        "run_id": run_id, "agent": agent_name, "label": spec["label"],
        "status": "queued" if queued else "running", "exit_code": None,
        "error": None, "duration_ms": 0, "output": "", "cwd": str(workdir),
        "task": task, "cli_session_id": cli_session_id, "session_reused": reused,
        "pid": pid, "log_path": str(log_path),
    }
    print(f"[cli-agents] run#{run_id} 已提交（status={summary['status']}，"
          f"pid={pid}），调度员不轮询不监视，等待钩子返回（hook → "
          f"{config.AGENT_HUB_HOOK_URL}）", flush=True)
    return summary, progress


# ---------- 钩子/文件信号兜底对账（不轮询、不探活进程） ----------
#
# 纯事件驱动模型下，run 的正常收尾只来自完成钩子事件；本节的对账只处理
# "钩子丢了"的兜底场景，仅依据磁盘上的信号文件与时间上界判断，绝不扫描
# /proc、不检查任何进程是否存活：
# - <run>.heartbeat：runner 心跳（task_hook_runner 等待 CLI 与回调重试期间
#   每 15s touch），mtime 停止更新即 runner 已死、钩子不会再回来；
# - <run>.hook.json：钩子投递结束标记（POST 成功或重试耗尽后写入）；
# - <run>.exit.json：完成标记文件（钩子事件丢失时的兜底数据源）。
HEARTBEAT_STALE_SECONDS = 120.0  # 心跳失联阈值（> 3×心跳间隔，容忍调度延迟）
ORPHAN_EXTRA_SECONDS = 600.0     # 无心跳文件的旧版遗留 run：各时间上界的冗余


def _heartbeat_age(meta_path: Path) -> float | None:
    """心跳文件距今秒数；文件不存在返回 None（未知，交给其他信号兜底）。"""
    try:
        return time.time() - cli_processes.artifact(meta_path, "heartbeat").stat().st_mtime
    except OSError:
        return None


def _hook_retry_window() -> float:
    """runner 投递完成事件的重试窗口上界（秒）：次数 ×（HTTP 超时 10s + 间隔）。"""
    return max(0, int(config.HOOK_RETRY_TIMES or 0)) * (
        10.0 + max(0.0, float(config.HOOK_RETRY_INTERVAL_SECONDS or 0)))


def _hook_delivery_settled(row: dict, meta_path: Path) -> bool:
    """文件信号：该 run 的钩子投递阶段是否已结束（此后不会再有事件发出）。

    - .hook.json 存在：runner 明确写了"投递结束"（成功或重试耗尽）；
    - 心跳失联：runner 已死（等待与投递期间持续 touch，失联即不会再投递）；
    - 旧版派发遗留（无心跳/hook 文件）：按 .exit.json 写入时间 + 重试窗口上界。
    """
    if cli_processes.artifact(meta_path, "hook.json").is_file():
        return True
    stale = _heartbeat_age(meta_path)
    if stale is not None:
        return stale > HEARTBEAT_STALE_SECONDS
    try:
        wrote_at = Path(row["exit_path"]).stat().st_mtime
    except (OSError, TypeError):
        return True  # 标记内容已读到而元数据读不到：直接按收尾处理
    return (time.time() - wrote_at) > _hook_retry_window() + ORPHAN_EXTRA_SECONDS


def _hook_orphan_reason(row: dict, meta_path: Path) -> str | None:
    """无完成标记时，判断钩子是否已不可能回来（纯文件/时间信号，不探进程）。

    返回原因字符串（可安全置 interrupted）或 None（钩子可能在途，继续等）：
    - 心跳失联 → runner 已死，钩子不会再回来；
    - 心跳新鲜 → 钩子在途，继续等；
    - 无心跳文件 → 派发未完成（无 pid/pids.json）或旧版遗留（按 runner
      自身的超时上界 CLI_TIMEOUT_SECONDS + 回调窗口兜底，超时仍无标记即失联）。
    """
    stale = _heartbeat_age(meta_path)
    if stale is not None:
        if stale > HEARTBEAT_STALE_SECONDS:
            return f"runner 心跳失联 {int(stale)}s（阈值 {int(HEARTBEAT_STALE_SECONDS)}s）"
        return None
    if not row.get("pid") and \
            not cli_processes.artifact(meta_path, "pids.json").is_file():
        return "派发未完成（无 runner pid / pids.json / 心跳文件）"
    try:
        started_at = meta_path.stat().st_mtime
    except OSError:
        return None  # 连派发参数文件都没有：信号不足，宁可不动作（人工排查）
    bound = max(float(config.CLI_TIMEOUT_SECONDS or 0) + _hook_retry_window()
                + ORPHAN_EXTRA_SECONDS, ORPHAN_EXTRA_SECONDS)
    age = time.time() - started_at
    if age > bound:
        return f"超过 runner 超时上界 {int(bound)}s 仍无完成标记（已 {int(age)}s）"
    return None


@_serialized
def reconcile_stale_runs() -> dict:
    """钩子/文件信号驱动的补偿对账（调度员不轮询、不探活任何进程）。

    正常路径下 run 由完成钩子事件收尾（finalize_run_from_event）；本函数只在
    钩子丢失 / runner 异死时兜底，仅依据磁盘信号文件行动：
    - stop.json → 走 stop_run 收尾（用户停止链路，进程操作仅由点停触发）；
    - .exit.json 存在且投递已结束 → 按标记文件收尾（事件丢失的兜底数据源）；
    - 无 .exit.json 且钩子已不可能回来（心跳失联/派发未完成/超时上界已过）
      → 置 interrupted（任务不会有结果了，继续等钩子也无意义）；
    - 心跳新鲜 → 钩子在途，不动，继续等事件；
    - queued 卡住 → 纯 DB 信号拉起排队项。
    """
    interrupted, finalized, promoted = [], [], []
    for row in db.get_runs_by_status("running", "stopping"):
        run_id = row["id"]
        meta_path = _run_meta_path(row)
        stop_info = cli_processes.read_json(cli_processes.artifact(meta_path, "stop.json"))
        if row["status"] == "stopping" or stop_info:
            if stop_run(row, stop_info.get("reason") or row.get("error") or "用户停止"):
                finalized.append(run_id)
            continue
        exit_info = cli_processes.read_json(Path(row["exit_path"])) if row.get("exit_path") else {}
        if exit_info:
            # 钩子投递已结束（不会再有事件）：按完成标记文件收尾
            if _hook_delivery_settled(row, meta_path):
                output = ""
                if row.get("log_path"):
                    try:
                        output = _truncate(Path(row["log_path"]).read_text(encoding="utf-8", errors="replace").strip(),
                                           config.OUTPUT_LIMIT_CHARS)
                    except OSError:
                        pass
                _finalize_run(run_id, exit_info.get("status") or "failed", exit_info.get("exit_code"),
                              exit_info.get("error"), int(exit_info.get("duration_ms") or 0), output)
                finalized.append(run_id)
                print(f"[cli-agents] 对账：run#{run_id} 钩子事件未送达，"
                      f"按完成标记文件收尾（status={exit_info.get('status')}）", flush=True)
            continue  # 投递仍在途（心跳新鲜且无结束标记）：等钩子事件，不动
        reason = _hook_orphan_reason(row, meta_path)
        if not reason:
            continue  # 心跳新鲜 / 信号不足：钩子在途，不动，继续等
        if not row.get("pid") and \
                not cli_processes.artifact(meta_path, "pids.json").is_file():
            # 派发者可能在写入 runner PID 前退出。封住迟到的 runner 启动入口。
            meta_path.parent.mkdir(parents=True, exist_ok=True)
            cli_processes.write_json(cli_processes.artifact(meta_path, "stop.json"),
                                     {"run_id": run_id, "reason": "派发未完成",
                                      "boot_id": cli_processes.BOOT_ID, "identities": []})
        if db.finish_run(run_id, "interrupted", None, f"钩子已不可能回来：{reason}", 0, ""):
            interrupted.append(run_id)
            print(f"[cli-agents] 对账：run#{run_id} 钩子失联（{reason}），"
                  f"已标记 interrupted", flush=True)
    queues = dict.fromkeys(db.run_queue_key(row) for row in db.get_runs_by_status("queued"))
    for queue_key in queues:
        run_id = _promote_next_queued(queue_key)
        if run_id:
            promoted.append(run_id)
    return {"interrupted": interrupted, "finalized": finalized, "promoted": promoted}


async def reconcile_runs_periodically() -> None:
    """补偿扫描（文件信号驱动，非进程监督）：只读写磁盘信号文件与 DB，绝不
    探活进程。正常路径 run 由完成钩子事件收尾，本循环仅兜底钩子丢失/runner
    异死的场景，并拉起因事件丢失而卡住的排队 run。"""
    while True:
        await asyncio.sleep(45)
        try:
            report = reconcile_stale_runs()
            if any(report.values()):
                print(f"[cli-agents] 运行期对账完成: {report}", flush=True)
        except Exception as exc:  # noqa: BLE001
            print(f"[cli-agents] 运行期对账失败: {exc}", flush=True)


async def schedule_cli_agent(agent_name: str, task: str, session_id: str,
                             message_id: int | None, task_id: str | None = None,
                             cwd: str | None = None,
                             session_key: str | None = None,
                             session_policy: str = "queue",
                             emit=_noop_emit) -> dict:
    """后台提交式派发：立即返回，CLI 以独立会话 detached 执行。

    完成回报由 hook（task_hook_runner → POST /api/events，event_name=
    agent_completed）推送；派发体系自身异常（未跑起 CLI）仍投递失败事件。
    cwd 可指定 CLI 工作目录；session_key 显式指定复用会话；
    session_policy："queue"（默认）| "restart"。
    """
    import asyncio

    from . import events

    config.require_agent_enabled(agent_name)
    workdir_override = str(Path(cwd).resolve()) if cwd else None

    async def _bg():
        try:
            summary = await run_cli_agent(
                agent_name, task, session_id, message_id, emit=emit,
                workdir_override=workdir_override, session_key=session_key,
                task_id=task_id, session_policy=session_policy,
            )
            print(f"[cli-agents] run#{summary.get('run_id')} 已提交，等待钩子返回；"
                  f"调度员不等待、不轮询，完成汇报由 hook 推送", flush=True)
        except Exception as exc:  # noqa: BLE001
            # 派发体系自身异常（未跑起 CLI / 系统级失败）：hook 不会推送，
            # 必须投递失败事件，避免任务无声消失
            print(f"[cli-agents] 后台派发异常 agent={agent_name}: {exc}", flush=True)
            await events.emit_task_completed(
                {"agent": agent_name, "label": agent_name, "status": "failed",
                 "exit_code": None, "error": f"{type(exc).__name__}: {exc}",
                 "duration_ms": 0, "output": "", "cwd": workdir_override or "",
                 "task": task, "run_id": None},
                task_id=task_id, session_id=session_id,
                quota_before=None,
            )

    bg_task = asyncio.create_task(_bg(), name=f"cli-{agent_name}-{message_id}")
    _track_dispatch(bg_task, session_id, task_id)
    return {"submitted": True, "agent": agent_name, "task": task}


# 尚未完成提交的后台派发。
_background: dict[asyncio.Task, tuple[str, str | None]] = {}


def _track_dispatch(task: asyncio.Task, session_id: str, task_id: str | None) -> None:
    _background[task] = (session_id, task_id)
    task.add_done_callback(lambda completed: _background.pop(completed, None))


def cancel_pending_dispatches(session_id: str, task_id: str | None = None) -> None:
    for task, (session, owner) in list(_background.items()):
        if session == session_id and (task_id is None or owner == task_id):
            task.cancel()


def run_task_id(row: dict) -> str:
    meta = cli_processes.read_json(_run_meta_path(row))
    return str((meta.get("payload") or {}).get("task_id") or "")
