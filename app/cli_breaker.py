# -*- coding: utf-8 -*-
"""CLI 派发熔断器：阻止"0 秒失败 → 自动改派 → 无限轮转"的雪崩循环。

背景（2026-11-11 故障）：CLI 复用被锁死的 session/thread（codex "already has an
active writer"）导致全部 agent 在启动阶段秒退；调度员每收到一个失败 hook 就立刻
改派另一个 agent，形成 claude→codex→codebuddy→opcnode 十几轮暴毙。

规则：
- 连续 `CLI_FAST_FAIL_THRESHOLD` 次"快速失败"（失败/超时且 0 秒级退出或 exit=None）
  → 该 task_id 熔断：退避 `CLI_BREAKER_BACKOFF_SECONDS * 2^n` 秒内拒绝再派发；
- 退避期满允许重试一次（计数不清零，再失败退避时间翻倍）；
- 正常时长结束（成功或慢失败）→ 计数清零；
- 用户发"停"→ stop_task：该任务在途/排队执行与后续 hook 汇报全部终止。

状态是进程内存态（与 asyncio 队列同生命周期）；调度员重启即清零，与任务队列
重启恢复语义一致。跨任务不联动：熔断只作用于同一 task_id 的自动改派链，
用户新发的任务（新 task_id）不受影响。
"""
import time

from . import config


class CircuitOpenError(RuntimeError):
    """熔断/退避期间拒绝派发。"""



def _log(msg: str) -> None:
    print(f"[cli-breaker] {msg}", flush=True)


def _state(task_id: str) -> dict:
    return _states.setdefault(task_id, {
        "fast_failures": 0, "blocked_until": 0.0, "last_block_seconds": 0.0,
        "stopped": False,
    })


_states: dict[str, dict] = {}
# (agent, cli_session_id) -> 最近一次快速失败时间戳：派发前自愈用
# （该 session 疑似被锁死/僵死，后续派发强制新建 session 而不是 resume）
_suspect_sessions: dict[tuple[str, str], float] = {}


def is_fast_failure(status: str | None, exit_code, duration_ms) -> bool:
    """0 秒级失败判定：failed/timeout 且 exit=None（没跑起来）或耗时低于阈值。"""
    if status not in ("failed", "timeout"):
        return False
    if exit_code is None:
        return True
    return (duration_ms or 0) <= config.CLI_FAST_FAIL_MS


def note_run_finished(task_id: str | None, status: str | None, exit_code,
                      duration_ms, agent: str = "",
                      cli_session_id: str | None = None) -> dict:
    """hook 收尾时上报一次 run 结果；返回（可能更新的）状态 dict。

    快速失败累计到阈值 → 打开熔断（退避窗口）；正常结束 → 计数清零。
    """
    if not task_id:
        return {}
    st = _state(task_id)
    if st.get("stopped"):
        return st
    if not is_fast_failure(status, exit_code, duration_ms):
        if st["fast_failures"]:
            _log(f"task={task_id[:8]} 本次执行正常时长结束"
                 f"（{status}/exit={exit_code}/{duration_ms}ms），快速失败计数清零")
        st["fast_failures"] = 0
        st["blocked_until"] = 0.0
        return st

    st["fast_failures"] += 1
    if cli_session_id and agent:
        _suspect_sessions[(agent, cli_session_id)] = time.time()
    threshold = max(1, config.CLI_FAST_FAIL_THRESHOLD)
    if st["fast_failures"] >= threshold:
        n = st["fast_failures"] - threshold  # 第 n 次触发 → 退避 base * 2^n
        delay = float(config.CLI_BREAKER_BACKOFF_SECONDS) * (2 ** n)
        st["blocked_until"] = time.time() + delay
        st["last_block_seconds"] = delay
        _log(f"⚡ task={task_id[:8]} 连续 {st['fast_failures']} 次快速失败"
             f"（agent={agent}，exit={exit_code}，{duration_ms}ms）→ 熔断，"
             f"退避 {delay:.0f}s 内拒绝自动改派")
    else:
        _log(f"task={task_id[:8]} 快速失败 {st['fast_failures']}/"
             f"{threshold}（agent={agent}，exit={exit_code}，{duration_ms}ms）")
    return st


def blocked_reason(task_id: str | None) -> str | None:
    """熔断/退避中返回拒绝原因（给调度员与派发层用）；否则 None。"""
    if not task_id:
        return None
    st = _states.get(task_id)
    if not st:
        return None
    if st.get("stopped"):
        return "任务已被用户停止"
    until = st.get("blocked_until") or 0.0
    if time.time() < until:
        return (f"已熔断，原因：CLI 层启动失败（连续 {st['fast_failures']} 次"
                f" 0 秒级退出），退避 {until - time.time():.0f}s 内不再自动改派")
    return None


def is_stopped(task_id: str | None) -> bool:
    return bool(task_id) and bool(_states.get(task_id, {}).get("stopped"))


def stop_task(task_id: str | None) -> None:
    """用户停止：终止该任务的自动重试链与排队执行，后续 hook 不再汇报。"""
    if not task_id:
        return
    _state(task_id)["stopped"] = True
    _log(f"task={task_id[:8]} 已被用户停止，重试链与 hook 汇报终止")


def session_suspect(agent: str, cli_session_id: str | None) -> bool:
    """该 CLI session 近期发生过快速失败（疑似被锁死）→ 派发前自愈：强制新建。"""
    if not cli_session_id:
        return False
    ts = _suspect_sessions.get((agent, cli_session_id))
    if not ts:
        return False
    if time.time() - ts > config.CLI_SESSION_HEAL_COOLDOWN_SECONDS:
        _suspect_sessions.pop((agent, cli_session_id), None)
        return False
    return True


def _kill_stale_pids(runs: list[dict]) -> list[int]:
    """僵尸 pid 判定 + 清理：pid 已死的假 running run 统一收尾，返回 run_id 列表。

    注意只在 pid 确认不存在（ProcessLookupError）时才收尾；
    pid 仍在（含 hook runner 存活的正常执行）一律不动，避免误杀。
    """
    import os

    cleaned: list[int] = []
    from . import db
    for row in runs:
        pid = row.get("pid")
        if not pid:
            continue
        try:
            os.kill(int(pid), 0)
            continue  # 进程仍在：不误杀
        except ProcessLookupError:
            pass
        except PermissionError:
            continue  # 存在但非本用户：视为存活
        except (TypeError, ValueError):
            continue
        db.finish_run(row["id"], "interrupted", None,
                      "派发前自愈：进程已不存在，清理假 running", 0, "")
        cleaned.append(row["id"])
    return cleaned


def preflight_heal(agent: str, cli_session_id: str | None) -> str:
    """派发前自愈（目标 B）：清僵尸 running + 判定是否需强制新建 session。

    返回 heal 说明文本（无动作返回空串）。
    """
    notes: list[str] = []
    try:
        from . import db
        stale = _kill_stale_pids(db.get_running_runs_by_cli_session(cli_session_id)
                                 if cli_session_id else [])
        if stale:
            notes.append(f"清理 {len(stale)} 个假 running（pid 已死）：{stale}")
    except Exception as exc:  # noqa: BLE001  自愈失败不阻断派发
        _log(f"僵尸 run 清理失败（忽略）: {exc}")
    if session_suspect(agent, cli_session_id):
        notes.append(f"session {cli_session_id} 近期快速失败（疑似锁死），强制新建")
    return "；".join(notes)


def reset(task_id: str | None) -> None:
    if task_id:
        _states.pop(task_id, None)


def snapshot() -> dict:
    """管理页/诊断用：当前熔断与停止状态摘要。"""
    now = time.time()
    return {
        tid: {
            "fast_failures": st["fast_failures"],
            "blocked_seconds_left": max(0, int(st["blocked_until"] - now)),
            "stopped": st["stopped"],
        }
        for tid, st in _states.items()
    }
