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
"""
import asyncio
import json
import os
import re
import signal
import subprocess
import sys
import time
from pathlib import Path

from . import agent_sessions, cli_breaker, config, db

_emit_fn = None  # 类型：(event: str, payload: dict) -> None

_HOOK_RUNNER = Path(__file__).resolve().parent / "task_hook_runner.py"


async def _noop_emit(event: str, payload: dict) -> None:
    pass


def _pid_alive(pid: int | None) -> bool:
    if not pid:
        return False
    try:
        os.kill(pid, 0)
        return True
    except (ProcessLookupError, PermissionError, OSError):
        return False


def _kill_pid_tree(pid: int | None) -> bool:
    """按 pid 杀掉整个进程组（派发时 start_new_session=True，pgid=pid）。"""
    if not pid:
        return False
    try:
        os.killpg(os.getpgid(int(pid)), signal.SIGKILL)
        return True
    except (ProcessLookupError, PermissionError, OSError, ValueError):
        return False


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


def stop_cli_session(cli_session_id: str,
                     reason: str = "用户变更内容，已停止") -> list[int]:
    """停止某 CLI session 正在运行的全部执行（按 pid/进程组 killpg，置 canceled）。

    派发已解耦：调度员进程内没有子进程句柄，统一按 DB 台账里的 pid killpg
    （pid 是独立会话 leader，killpg 连带 CLI 派生的子进程与 hook 执行器）。
    停止后拉起该 session 排队中的下一个 run（restart/停止语义的后续衔接）。
    返回被停止的 run_id 列表。
    """
    stopped: list[int] = []
    try:
        rows = db.get_running_runs_by_cli_session(cli_session_id)
    except Exception:  # noqa: BLE001
        rows = []
    for row in rows:
        if not _kill_pid_tree(row["pid"]):
            # 进程已不在：仍要收尾台账，避免残留假 running
            pass
        db.finish_run(row["id"], "canceled", None, reason, 0, "")
        stopped.append(row["id"])
    if stopped:
        print(f"[cli-agents] session {cli_session_id} 已停止 {len(stopped)} 个执行"
              f"（{reason}）：{stopped}", flush=True)
        _promote_next_queued(cli_session_id)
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
    返回 runner 的 pid（即整棵 detached 进程树的进程组成员，停止时按
    os.getpgid(pid) killpg 连带 CLI 及其子进程）。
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


def _promote_next_queued(cli_session_id: str) -> int | None:
    """某 run 结束/被停后，拉起同 cli_session 排队中的下一个 run。

    这是进程内的一次性动作（由完成回调/停止回调触发），不是轮询监督：
    排队语义由"前序结束事件 → 拉起下一个"驱动，事件丢失时由启动对账兜底。
    """
    try:
        rows = db.get_queued_runs_by_cli_session(cli_session_id)
    except Exception:  # noqa: BLE001
        return None
    if not rows:
        return None
    row = rows[0]
    if not config.agent_enabled(row["agent_name"]):
        db.finish_run(row["id"], "failed", None, f"agent {row['agent_name']} 已停用", 0, "")
        return _promote_next_queued(cli_session_id)
    meta_path = config.TASK_RUNS_DIR / f"{row['id']}.meta.json"
    if not meta_path.exists():
        return None
    # 用户已停止该任务（目标 C）：排队 run 不再拉起，直接置 canceled
    try:
        queued_task_id = str((json.loads(meta_path.read_text(encoding="utf-8"))
                              .get("payload") or {}).get("task_id") or "")
    except Exception:  # noqa: BLE001
        queued_task_id = ""
    if queued_task_id and cli_breaker.is_stopped(queued_task_id):
        db.finish_run(row["id"], "canceled", None, "用户已停止", 0, "")
        print(f"[cli-agents] queue：task={queued_task_id[:8]} 已被用户停止，"
              f"排队 run#{row['id']} 取消，不再拉起", flush=True)
        return None
    db.update_run_status(row["id"], "running")
    pid = _submit_detached(row["id"], meta_path)
    print(f"[cli-agents] queue：run#{row['id']} 开始执行（session {cli_session_id}，"
          f"pid={pid}）", flush=True)
    return row["id"]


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


def _finalize_run(run_id: int, status: str, exit_code, error,
                  duration_ms: int, output: str,
                  payload: dict | None = None) -> None:
    """收尾一个 run 台账；随后拉起同 session 排队中的下一个。

    session id 同步（复用表 agent_sessions）：
    - 派发时无 id（codex / opcnode 等，id 由 CLI/ACP 侧生成）→ 从输出解析并
      补登记（agent_sessions 约定"首次派发完成后解析 id 落库"）；
    - ACP（opcnode）resume 失败时适配器已进程内降级新建并完成任务 → 输出含
      session_load_failed 标记 + 新 id：把复用表轮换到新 id，不重派任务。
    """
    row = db.get_run(run_id)
    if not row or row["status"] not in ("running", "queued"):
        return  # 已被停止/对账收尾过，不覆盖
    if re.search(r"EACCES|permission denied|EPERM|read-only file system",
                 output or "", re.IGNORECASE):
        print(f"[cli-agents] ⚠️ 检测到权限类报错 run_id={run_id} "
              f"exit_code={exit_code}；请检查任务输出与目录权限", flush=True)
    db.finish_run(run_id, status, exit_code, error, duration_ms, output)
    output = output or ""
    cli_session_id = row.get("cli_session_id")
    old_cli_session_id = cli_session_id
    parsed = agent_sessions.parse_cli_session_id(output)
    if not cli_session_id:
        # session id 收尾：codex / opcnode（ACP）等 id 从输出解析（补写一次）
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
    if cli_session_id:
        _promote_next_queued(cli_session_id)
    if old_cli_session_id and cli_session_id and old_cli_session_id != cli_session_id:
        # ACP session 轮换场景：轮换期间排队的 run 仍登记在旧 id 下，一并拉起
        # （排队 run 的 argv 已按旧 id 构造，适配器会在进程内再次降级新建）
        _promote_next_queued(old_cli_session_id)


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

    # 用户已停止该任务：只置 canceled 收账，不拉起排队、不触发后续汇报
    if cli_breaker.is_stopped(task_id):
        if row["status"] in ("running", "queued"):
            db.finish_run(run_id, "canceled", payload.get("exit_code"),
                          "用户已停止", duration_ms, output[-2000:])
        print(f"[cli-agents] task={task_id[:8] or '?'} 已被用户停止，"
              f"run#{run_id} 静默收账（canceled），不再汇报", flush=True)
        return {"run_id": run_id, "status": "canceled", "stopped": True}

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

    # resume 降级：CLI 不支持 resume / session 失效 → 关闭旧 session，新建重跑一次
    # （熔断/退避/停止期间不自动重跑，避免无限降级循环）
    if row.get("session_reused") and status == "failed" and \
            agent_sessions.looks_like_resume_failure(output) and \
            not cli_breaker.blocked_reason(task_id):
        print(f"[cli-agents] resume 疑似不被支持（agent={row['agent_name']}），"
              f"降级新建重跑 run#{run_id}", flush=True)
        try:
            resolved = agent_sessions.resolve_session(
                row["agent_name"], row["task"],
                task_id=None, project_path=row["cwd"],
            )
            agent_sessions.mark_resume_failed(resolved)
        except Exception as exc:  # noqa: BLE001
            print(f"[cli-agents] resume 降级标记失败（忽略）: {exc}", flush=True)
        try:
            loop = asyncio.get_running_loop()
            loop.create_task(run_cli_agent(
                row["agent_name"], row["task"], row["session_id"], row["message_id"],
                workdir_override=row["cwd"], task_id=None,
                force_new_session=True, _allow_fallback=False,
            ))
        except RuntimeError:
            # 无事件循环（启动对账等同步上下文）：降级重跑无法发起，明确说明不静默
            print(f"[cli-agents] resume 降级重跑未发起（无事件循环，"
                  f"run#{run_id} 需手动重派）", flush=True)
    return {"run_id": run_id, "status": status}


async def run_cli_agent(agent_name: str, task: str,
                        session_id: str, message_id: int,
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

    # 派发前自愈（目标 B）：清僵尸 running（pid 已死才动，不误杀活进程）
    resolved = agent_sessions.resolve_session(
        agent_name, task, task_id=task_id, project_path=str(workdir),
        explicit_key=session_key or "", force_new=force_new_session,
    )
    heal_note = cli_breaker.preflight_heal(agent_name, resolved.get("cli_session_id"))
    if heal_note:
        print(f"[cli-agents] 派发前自愈 agent={agent_name}: {heal_note}", flush=True)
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

    # 同 cli_session 并发控制（DB 台账判定，跨进程一致）：
    # 占用中 → restart 停旧再跑 / queue 落排队队列（前序结束回调拉起）
    queued = False
    if cli_session_id and db.get_running_runs_by_cli_session(cli_session_id):
        if session_policy == "restart":
            stopped = stop_cli_session(cli_session_id,
                                       reason="用户变更内容，已停止（新任务要求重做）")
            print(f"[cli-agents] restart 语义：已停止旧执行 {stopped}，重新提交",
                  flush=True)
        else:
            queued = True
            print(f"[cli-agents] session {cli_session_id} 占用中，本 run 排队", flush=True)

    run_id = db.insert_run(
        session_id=session_id, message_id=message_id, agent_name=agent_name,
        task=task, prompt=prompt, command=command_display, cwd=str(workdir),
        cli_session_id=cli_session_id, session_reused=reused,
        status="queued" if queued else "running",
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
            # 派发时解析的 session_key 随 hook 带回：收尾时据此登记/轮换复用表
            "session_key": resolved["session_key"],
        },
        "env": {k: v for k, v in child_env.items()},
    }
    meta_path.write_text(json.dumps(meta, ensure_ascii=False), encoding="utf-8")

    pid = None
    if not queued:
        pid = _submit_detached(run_id, meta_path)
    await emit("run_started", {
        "run_id": run_id, "agent": agent_name, "label": spec["label"],
        "command": command_display, "cwd": str(workdir), "task": task,
        "cli_session_id": cli_session_id, "session_reused": reused,
        "queued": queued, "pid": pid,
        "log_path": str(log_path),
    })
    summary = {
        "run_id": run_id, "agent": agent_name, "label": spec["label"],
        "status": "queued" if queued else "running", "exit_code": None,
        "error": None, "duration_ms": 0, "output": "", "cwd": str(workdir),
        "task": task, "cli_session_id": cli_session_id, "session_reused": reused,
        "pid": pid, "log_path": str(log_path),
    }
    print(f"[cli-agents] run#{run_id} 已提交（status={summary['status']}，"
          f"pid={pid}），完成回报由 hook 推送 {config.AGENT_HUB_HOOK_URL}", flush=True)
    return summary


def reconcile_stale_runs() -> dict:
    """启动对账（也用于运行期兜底扫描，明确降级路径，绝不静默）：

    - status=running 且 pid 已死：残留假 running。若 .exit.json 存在 → 从
      标记文件收尾（hook 回调重试耗尽的降级路径）；否则置 interrupted 并
      作为系统事件上报。
    - status=queued 且所属 cli_session 无 running：前序结束事件丢失导致
      排队卡住 → 直接拉起（queue 兜底）。
    返回摘要 dict（interrupted / finalized / promoted 的 run_id 列表）。
    """
    interrupted: list[int] = []
    finalized: list[int] = []
    promoted: list[int] = []
    for row in db.get_runs_by_status("running", "queued"):
        run_id = row["id"]
        if row["status"] == "queued":
            cid = row.get("cli_session_id")
            if cid and not db.get_running_runs_by_cli_session(cid):
                if _promote_next_queued(cid):
                    promoted.append(run_id)
            continue
        if _pid_alive(row.get("pid")):
            continue  # 还在跑（可能属另一进程树），不动
        exit_info = None
        exit_path = row.get("exit_path")
        if exit_path and Path(exit_path).exists():
            try:
                exit_info = json.loads(Path(exit_path).read_text(encoding="utf-8"))
            except (OSError, ValueError):
                exit_info = None
        if exit_info:
            # 降级路径生效：hook 没送达，但标记文件完整，从文件收尾
            output = ""
            log_path = row.get("log_path")
            if log_path and Path(log_path).exists():
                try:
                    output = Path(log_path).read_text(encoding="utf-8",
                                                      errors="replace").strip()
                    output = _truncate(output, config.OUTPUT_LIMIT_CHARS)
                except OSError:
                    output = ""
            _finalize_run(run_id, exit_info.get("status") or "failed",
                          exit_info.get("exit_code"), exit_info.get("error"),
                          int(exit_info.get("duration_ms") or 0), output)
            finalized.append(run_id)
            print(f"[cli-agents] 对账：run#{run_id} 从完成标记文件收尾"
                  f"（status={exit_info.get('status')}，hook 回调未送达的降级路径）",
                  flush=True)
        else:
            db.finish_run(run_id, "interrupted", None,
                          "调度员重启/进程丢失，任务中断", 0, "")
            interrupted.append(run_id)
            print(f"[cli-agents] 对账：run#{run_id} pid={row.get('pid')} 已死且无"
                  f"完成标记，置 interrupted", flush=True)
    return {"interrupted": interrupted, "finalized": finalized,
            "promoted": promoted}


async def schedule_cli_agent(agent_name: str, task: str, session_id: str,
                             message_id: int, task_id: str | None = None,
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
            print(f"[cli-agents] run#{summary.get('run_id')} 已 detached 提交，"
                  f"调度员不再等待；完成汇报由 hook 推送", flush=True)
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
    _background[bg_task] = agent_name
    bg_task.add_done_callback(lambda t: _background.pop(t, None))
    return {"submitted": True, "agent": agent_name, "task": task}


# run_id → 后台派发任务（仅用于观测，派发即返回，不阻塞）
_background: dict = {}
