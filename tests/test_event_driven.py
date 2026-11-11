# -*- coding: utf-8 -*-
"""事件驱动 + hook 回报自测：临时 DB，验证完成通知只来自 hook、走通汇报链路。

运行：.venv/bin/python tests/test_event_driven.py

用例：
1. 派发解耦：run 正常结束**不**经进程侧投递 task_completed（唯一来源是 hook 推送）；
2. hook 推送模拟（Event(type=task_completed, hook 风格 payload)）→
   pipeline.handle_event 消费：落账 + 产出汇报消息落库（无 LLM 时走模板汇报）；
3. 降级路径：hook 回调不可达 → .exit 标记文件落盘 → reconcile_stale_runs 对账收尾；
4. 事件名约定映射：server._resolve_event_type 把 agent_completed 等
   event_name 映射为内部 task_completed。
"""
import asyncio
import sys
import tempfile
import time
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(ROOT / "tests"))

import app.config as config  # noqa: E402

_TMP = Path(tempfile.mkdtemp(prefix="agent_hub_eventdriven_test_"))
config.DB_PATH = _TMP / "test.sqlite3"
config.WORKSPACE_DIR = _TMP / "ws"
config.TASK_RUNS_DIR = _TMP / "task_runs"
config.LLM_API_KEY = ""      # 强制无 LLM：hook 消费走模板汇报，可断言落库
config.LLM_MODEL = ""

from app import cli_agents, db, events, pipeline  # noqa: E402
from hook_helper import hook_url, start_hook_server, wait_run_done  # noqa: E402

db.init_db()

SLEEP_SCRIPT = """
import sys, time
sys.stdin.read()
print('done quickly')
"""
config.AGENT_SPECS["quickagent"] = {
    "label": "Quick Agent",
    "argv": [sys.executable, "-c", SLEEP_SCRIPT],
    "stdin_prompt": True,
}

results: list[str] = []


def check(name: str, cond: bool, detail: str = "") -> None:
    results.append(f"{'PASS' if cond else 'FAIL'}  {name}  {detail}")
    if not cond:
        raise SystemExit("\n".join(results))


async def main() -> None:
    emitted: list[dict] = []
    orig_emit = events.emit_task_completed

    async def spy_emit(summary, task_id=None, session_id="default", quota_before=None):
        emitted.append({"task_id": task_id, "status": summary.get("status")})
        await orig_emit(summary, task_id=task_id, session_id=session_id,
                        quota_before=quota_before)

    events.emit_task_completed = spy_emit
    srv = start_hook_server(cli_agents)[0]
    config.AGENT_HUB_HOOK_URL = hook_url(srv)

    # ---- 用例 1：hook 回报链路（不经进程侧投递） ----
    await cli_agents.schedule_cli_agent("quickagent", "快速任务", "ev-chat", 1)
    run_row = await wait_run_done(db, 1)
    check("hook 回报：run 正常结束不经进程侧投递完成事件", len(emitted) == 0,
          f"emitted={emitted}")
    check("台账由完成回调落账（done）", run_row["status"] == "done",
          f"status={run_row['status']}")

    # ---- 用例 2：hook 推送（hook 风格 payload）→ 落账 + 汇报落库 ----
    hook_payload = {
        "task_id": "", "agent": "codex", "label": "Codex CLI",
        "status": "done", "exit_code": 0, "duration_ms": 1234,
        "task": "模拟任务", "output": "hook 推送的输出节选",
        "cwd": "/tmp", "run_id": run_row["id"],
    }
    await pipeline.handle_event(events.Event(
        type=events.TASK_COMPLETED, session_id="ev-chat", payload=hook_payload))
    await asyncio.sleep(0.1)
    msgs = db.get_messages_after(0, "ev-chat")
    reports = [m for m in msgs if m["role"] == "assistant"]
    check("hook 推送 → 事件消费产出汇报落库",
          len(reports) == 1 and "hook 推送的输出节选" in reports[0]["content"],
          f"reports={len(reports)}")

    # ---- 用例 3：降级路径：回调不可达 → 标记文件 → 启动对账收尾 ----
    config.AGENT_HUB_HOOK_URL = "http://127.0.0.1:9/api/events"  # 不可达端口
    config.HOOK_RETRY_TIMES = 1
    config.HOOK_RETRY_INTERVAL_SECONDS = 0.1
    await cli_agents.schedule_cli_agent("quickagent", "回调不可达的任务", "ev-chat", 2)
    deadline = time.monotonic() + 5
    while time.monotonic() < deadline and not db.get_runs_for_message(2):
        await asyncio.sleep(0.1)
    run2 = db.get_runs_for_message(2)[0]
    exit_path = Path(run2["exit_path"])
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline and not exit_path.exists():
        await asyncio.sleep(0.2)
    check("hook 回调不可达：完成标记文件仍落盘（降级数据源）", exit_path.exists(),
          f"exit={exit_path}")
    # 等 hook 执行器进程退出（.exit 在 POST 之前写，进程可能还在重试/收尾）
    deadline = time.monotonic() + 10
    while time.monotonic() < deadline and cli_agents._pid_alive(run2["pid"]):
        await asyncio.sleep(0.2)
    run2 = db.get_runs_for_message(2)[0]
    check("回调未送达前台账仍 running（等待对账）", run2["status"] == "running",
          f"status={run2['status']}")
    report = cli_agents.reconcile_stale_runs()
    run2 = db.get_runs_for_message(2)[0]
    check("对账从标记文件收尾（finalized）",
          run2["id"] in report["finalized"] and run2["status"] == "done",
          f"report={report} status={run2['status']}")

    # ---- 用例 4：事件名约定映射 ----
    from app.server import _resolve_event_type, AGENT_COMPLETION_EVENT_NAMES
    ok = all(_resolve_event_type(n, "") == events.TASK_COMPLETED
             for n in ("agent_completed", "task_completed", "agent_done"))
    ok = ok and _resolve_event_type("agent_completed", "system") == events.TASK_COMPLETED
    ok = ok and _resolve_event_type("custom_event", "") == "system"
    ok = ok and _resolve_event_type("custom_event", "email") == "email"
    check("事件名约定映射（agent_completed 等 → task_completed，其余不变）", ok,
          f"names={sorted(AGENT_COMPLETION_EVENT_NAMES)}")

    events.emit_task_completed = orig_emit
    srv.shutdown()
    print("\n".join(results))
    print(f"\n全部通过。临时目录（可删）：{_TMP}")


asyncio.run(main())
