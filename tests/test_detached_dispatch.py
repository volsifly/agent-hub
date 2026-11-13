# -*- coding: utf-8 -*-
"""派发解耦自测：独立会话派发、文件信号对账（interrupted / 标记文件收尾 / 排队拉起）。

运行：.venv/bin/python tests/test_detached_dispatch.py

用例：
a) 独立会话派发：调度员提交即返回，CLI（sleep 脚本）在调度员"不再等待"的情况下
   独立跑完并经 hook 回调落账；
b) 文件信号对账：runner 心跳失联（<run>.heartbeat mtime 过期）+ 无完成标记
   → reconcile_stale_runs 置 interrupted（不探活进程）；
b2) 心跳新鲜（runner 活着、钩子在途）→ 对账不动，继续等钩子事件；
c) 排队兜底：queued run 因前序结束事件丢失而卡住 → 对账直接拉起执行；
d) 调度员侧无任何等待/监督协程：派发后立即返回，无 _running_procs 式注册表。
"""
import asyncio
import os
import sys
import tempfile
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(ROOT / "tests"))

import app.config as config  # noqa: E402

_TMP = Path(tempfile.mkdtemp(prefix="agent_hub_detached_test_"))
config.DB_PATH = _TMP / "test.sqlite3"
config.WORKSPACE_DIR = _TMP / "ws"
config.TASK_RUNS_DIR = _TMP / "task_runs"
config.SESSION_REUSE_ENABLED = True

from app import cli_agents, db  # noqa: E402
from hook_helper import hook_url, start_hook_server, wait_run_done  # noqa: E402

db.init_db()

SLEEP_SCRIPT = """
import sys, time
sys.stdin.read()
print('session_id=fixed-1')
time.sleep(2)
print('detached done')
"""
config.AGENT_SPECS["slowagent"] = {
    "label": "Slow Agent",
    "argv": [sys.executable, "-c", SLEEP_SCRIPT],
    "stdin_prompt": True,
    "session": {"force_id_argv": ["--session-id", "{cli_session_id}"]},
}

received: list = []
srv = None
results: list[str] = []


def check(name: str, cond: bool, detail: str = "") -> None:
    results.append(f"{'PASS' if cond else 'FAIL'}  {name}  {detail}")
    if not cond:
        raise SystemExit("\n".join(results))


def _pid_alive(pid: int) -> bool:
    try:
        os.kill(pid, 0)
        return True
    except (ProcessLookupError, PermissionError, OSError):
        return False


async def main() -> None:
    global srv
    srv = start_hook_server(cli_agents, received)[0]
    config.AGENT_HUB_HOOK_URL = hook_url(srv)

    # ---- 用例 a：独立会话派发，CLI 独立跑完经 hook 落账 ----
    t0 = time.monotonic()
    s1 = await cli_agents.run_cli_agent("slowagent", "跑一个慢任务", "det-chat", 1)
    dispatch_secs = time.monotonic() - t0
    check("提交即返回（<1s，CLI 要睡 2s）", dispatch_secs < 1.0,
          f"耗时 {dispatch_secs:.2f}s")
    check("run 是 detached 进程树（不在调度员进程组）",
          os.getpgid(s1["pid"]) != os.getpgid(0) and _pid_alive(s1["pid"]),
          f"pid={s1['pid']} pgid={os.getpgid(s1['pid'])} my_pgid={os.getpgid(0)}")
    check("调度员无子进程句柄/监督注册表",
          not hasattr(cli_agents, "_running_procs"),
          "模块无 _running_procs（无监督进程/无句柄等待）")
    row1 = await wait_run_done(db, 1, timeout=30)
    check("CLI 独立跑完且 hook 回调落账（done，耗时≈2s）",
          row1["status"] == "done" and (row1["duration_ms"] or 0) > 1500,
          f"status={row1['status']} duration={row1['duration_ms']}ms")
    check("完成事件经回调入口送达（agent_completed）",
          any(e[0] == "event" and e[1]["event_name"] == "agent_completed"
              for e in received),
          f"received={len(received)} 条")
    check("输出日志与退出码文件齐备",
          Path(row1["log_path"]).exists() and Path(row1["exit_path"]).exists(),
          f"log={row1['log_path']}")

    # ---- 用例 b：runner 心跳失联（文件信号）+ 无完成标记 → 对账置 interrupted ----
    run_id = db.insert_run(session_id="det-chat", message_id=99, agent_name="slowagent",
                           task="残留任务", prompt="p", command="c", cwd="/tmp",
                           status="running")
    db.set_run_pid(run_id, 2**22)  # pid 仅为记录；对账不探活，只看心跳文件
    hb = config.TASK_RUNS_DIR / f"{run_id}.heartbeat"
    hb.parent.mkdir(parents=True, exist_ok=True)
    hb.touch()
    stale = time.time() - 300  # 心跳停在 5 分钟前：runner 已死、钩子不会再回来
    os.utime(hb, (stale, stale))
    report = cli_agents.reconcile_stale_runs()
    row = db.get_run(run_id)
    check("文件信号对账：心跳失联 + 无完成标记 → interrupted（不探进程）",
          run_id in report["interrupted"] and row["status"] == "interrupted",
          f"report={report} status={row['status']}")

    # ---- 用例 b2：心跳新鲜（钩子在途）→ 对账不动，继续等钩子 ----
    run_id2 = db.insert_run(session_id="det-chat", message_id=97, agent_name="slowagent",
                            task="心跳在途任务", prompt="p", command="c", cwd="/tmp",
                            status="running")
    db.set_run_pid(run_id2, 2**22)
    hb2 = config.TASK_RUNS_DIR / f"{run_id2}.heartbeat"
    hb2.touch()  # 刚 touch 过：runner 活着，钩子可能还在路上
    report = cli_agents.reconcile_stale_runs()
    row2 = db.get_run(run_id2)
    check("文件信号对账：心跳新鲜 → 不 interrupted（不探进程、继续等钩子）",
          run_id2 not in report["interrupted"] and row2["status"] == "running",
          f"report={report} status={row2['status']}")

    # ---- 用例 c：queued 卡住 → 对账拉起 ----
    qid = db.insert_run(session_id="det-chat", message_id=98, agent_name="slowagent",
                        task="排队的任务", prompt="p", command="c", cwd="/tmp",
                        cli_session_id="fixed-1", status="queued")
    # 伪造 meta.json（正常派发时由 run_cli_agent 生成）
    meta = {"run_id": qid, "session_id": "det-chat",
            "argv": [sys.executable, "-c", "print('ok')"],
            "cwd": str(_TMP), "prompt_path": None,
            "log_path": str(config.TASK_RUNS_DIR / f"{qid}.log"),
            "exit_path": str(config.TASK_RUNS_DIR / f"{qid}.exit.json"),
            "timeout": 10, "hook_url": hook_url(srv),
            "retry_times": 1, "retry_interval": 0.1,
            "payload": {"agent": "slowagent", "label": "Slow Agent"},
            "env": dict(os.environ)}
    (config.TASK_RUNS_DIR / f"{qid}.meta.json").write_text(
        __import__("json").dumps(meta), encoding="utf-8")
    report = cli_agents.reconcile_stale_runs()
    row = db.get_run(qid)
    check("排队兜底：前序结束事件丢失 → 对账拉起 queued run",
          qid in report["promoted"] and row["status"] == "running",
          f"report={report} status={row['status']}")
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline and db.get_run(qid)["status"] == "running":
        await asyncio.sleep(0.2)
    check("被拉起的 run 经 hook 正常收尾",
          db.get_run(qid)["status"] == "done", f"status={db.get_run(qid)['status']}")

    srv.shutdown()
    print("\n".join(results))
    print(f"\n全部通过。临时目录（可删）：{_TMP}")


asyncio.run(main())
