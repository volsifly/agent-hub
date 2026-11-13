# -*- coding: utf-8 -*-
"""同 CLI session 排队与停止的最小验证：临时 DB + 假 CLI（sleep 模拟）。

运行：.venv/bin/python tests/test_session_queue.py

派发解耦后的语义：run_cli_agent 提交即返回（detached 独立会话），完成回报由
hook（本地测试回调服务器模拟 POST /api/events → finalize_run_from_event）异步落账。

用例：
a) 同 session 两次提交 → 第二个 run 落 status='queued'，第一个的完成 hook 回来后
   自动拉起，且第二个的开始时间 ≥ 第一个的结束时间（严格串行不并发）；
b) 触发停止（session_policy="restart"）→ 旧 run 进程组按 pid killpg 被杀、状态
   terminated、错误注明"用户变更内容，已停止"，新 run 立即开始并在旧进程的睡眠
   时间内完成。
"""
import asyncio
import json
import os
import re
import sys
import tempfile
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(ROOT / "tests"))

import app.config as config  # noqa: E402

_TMP = Path(tempfile.mkdtemp(prefix="agent_hub_queue_test_"))
config.DB_PATH = _TMP / "test.sqlite3"
config.WORKSPACE_DIR = _TMP / "ws"
config.SESSION_REUSE_ENABLED = True
config.TASK_RUNS_DIR = _TMP / "task_runs"

from app import cli_agents, db  # noqa: E402
from hook_helper import hook_url, start_hook_server, wait_run_done  # noqa: E402

db.init_db()

# 假 CLI：从 stdin 任务里解析 sleep=<秒>，打印开始/结束的 unix 时间戳
SLEEP_SCRIPT = """
import fcntl, sys, time, uuid
_args = sys.argv[1:]
if '--resume' in _args:
    _sid = _args[_args.index('--resume') + 1]
elif '--session-id' in _args:
    _sid = _args[_args.index('--session-id') + 1]
else:
    _sid = 'untracked'
print('session_id=' + _sid)
_lock = open('.fake-writer-' + _sid, 'w')
fcntl.flock(_lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
_prompt = sys.stdin.read()
import re as _re
_n = _re.search(r'sleep=(\\d+)', _prompt)
_n = int(_n.group(1)) if _n else 1
print(f'start={time.time():.2f} pid={__import__("os").getpid()} pgid={__import__("os").getpgid(0)}')
time.sleep(_n)
print(f'end={time.time():.2f}')
"""
_RESUME_TPL = [sys.executable, "-c", SLEEP_SCRIPT, "--resume", "{cli_session_id}"]

config.AGENT_SPECS["sleepagent"] = {
    "label": "Sleep Agent",
    "argv": [sys.executable, "-c", SLEEP_SCRIPT],
    "stdin_prompt": True,
    "session": {
        "force_id_argv": ["--session-id", "{cli_session_id}"],
        "resume_argv": _RESUME_TPL,
    },
}

received: list = []
srv = None

CHAT = "queue-chat"
results: list[str] = []


def check(name: str, cond: bool, detail: str = "") -> None:
    results.append(f"{'PASS' if cond else 'FAIL'}  {name}  {detail}")
    if not cond:
        raise SystemExit("\n".join(results))


def _pid_alive(pid: int) -> bool:
    try:
        os.kill(pid, 0)
        return True
    except (ProcessLookupError, PermissionError):
        return False


async def main() -> None:
    global srv
    srv = start_hook_server(cli_agents, received)[0]
    config.AGENT_HUB_HOOK_URL = hook_url(srv)

    # ---- 用例 a：排队串行（提交即返回 + hook 异步落账） ----
    t0 = time.monotonic()
    s1 = await cli_agents.run_cli_agent(
        "sleepagent", "实现功能 alpha 主体 sleep=2", CHAT, 1)
    dispatch_secs = time.monotonic() - t0
    check("run1 提交即返回（不等执行）", s1["status"] == "running" and
          dispatch_secs < 1.5, f"status={s1['status']} 耗时={dispatch_secs:.2f}s")
    check("run1 独立会话（独立进程组，脱离调度员进程组）",
          _pid_alive(s1["pid"]) and os.getpgid(s1["pid"]) != os.getpgid(0),
          f"pid={s1['pid']} pgid={os.getpgid(s1['pid'])} my_pgid={os.getpgid(0)}")

    row1 = db.get_runs_for_message(1)[0]
    check("run1 台账 running + pid", row1["status"] == "running" and row1["pid"],
          f"status={row1['status']} pid={row1['pid']}")

    s2 = await cli_agents.run_cli_agent(
        "sleepagent", "继续，补充一个细节 sleep=1", CHAT, 2)
    check("run2 提交即返回且排队（queued）", s2["status"] == "queued",
          f"status={s2['status']}")

    await wait_run_done(db, 1)
    row2 = await wait_run_done(db, 2)
    check("run1 hook 回报完成（done）",
          db.get_runs_for_message(1)[0]["status"] == "done",
          f"status={db.get_runs_for_message(1)[0]['status']}")
    check("run2 排队后自动完成且复用同 session",
          row2["status"] == "done" and
          row2["cli_session_id"] == s1["cli_session_id"],
          f"status={row2['status']} sid={row2['cli_session_id']}")

    log1 = Path(s1["log_path"]).read_text(encoding="utf-8")
    log2 = Path(row2["log_path"]).read_text(encoding="utf-8")
    m1 = re.search(r"end=([\d.]+)", log1)
    m2 = re.search(r"start=([\d.]+)", log2)
    check("严格串行：run2 开始 ≥ run1 结束（无并发写 session）",
          m1 and m2 and float(m2.group(1)) >= float(m1.group(1)) - 0.05,
          f"run1_end={m1 and m1.group(1)} run2_start={m2 and m2.group(1)}")

    # ---- 用例 b：变更内容 → 按 pid killpg 停止旧执行再重跑 ----
    s3 = await cli_agents.run_cli_agent(
        "sleepagent", "准备重做回归 sleep=5", CHAT, 3, session_key="restart-regression")
    await asyncio.sleep(0.8)
    row3 = db.get_runs_for_message(3)[0]
    check("run3 运行中", row3["status"] == "running" and row3["pid"],
          f"status={row3['status']} pid={row3['pid']}")
    old_pid = row3["pid"]
    identities = json.loads((_TMP / "task_runs" / f"{row3['id']}.pids.json").read_text())
    old_cli = identities["cli"]["pid"]
    check("真实 CLI 与 runner 分组", identities["cli"]["pgid"] != identities["runner"]["pgid"])
    waiting = await cli_agents.run_cli_agent(
        "sleepagent", "队列任务 sleep=1", CHAT, 5, session_key="restart-regression")
    check("重做前有等待项", waiting["status"] == "queued")

    t0 = time.monotonic()
    s4 = await cli_agents.run_cli_agent(
        "sleepagent", "重做一下这个功能 sleep=0.5", CHAT, 4,
        session_policy="restart", session_key="restart-regression")
    dispatch_secs = time.monotonic() - t0
    check("restart 提交即返回 running", s4["status"] == "running",
          f"status={s4['status']}")
    check("重做提交前旧 runner 与 CLI 均退出",
          not cli_agents._pid_alive(old_pid) and not cli_agents._pid_alive(old_cli))
    check("重做提交时不抢跑排队项", db.get_run(waiting["run_id"])["status"] == "queued")
    row4 = await wait_run_done(db, 4)
    elapsed = time.monotonic() - t0
    check("restart 新执行完成", row4["status"] == "done",
          f"status={row4['status']}")
    check("restart 未等旧 run 的 5s 睡眠（旧进程确被杀）", elapsed < 3.5,
          f"耗时 {elapsed:.1f}s")
    check("同 session 复用（重做后上下文延续）",
          row4["cli_session_id"] == s3["cli_session_id"],
          f"sid={row4['cli_session_id']}")

    row3 = db.get_runs_for_message(3)[0]
    check("run3 状态 terminated", row3["status"] == "terminated",
          f"status={row3['status']}")
    check("run3 错误注明用户变更", "用户变更内容" in (row3["error"] or ""),
          f"error={row3['error']!r}")
    marker = json.loads(Path(row3["exit_path"]).read_text())
    check("run3 持久化退出标记", marker["status"] == "terminated")
    check("旧 writer flock 已释放，同一会话排队项随后完成",
          (await wait_run_done(db, 5))["status"] == "done")

    srv.shutdown()
    print("\n".join(results))
    print(f"\n全部通过。临时目录（可删）：{_TMP}")


asyncio.run(main())
