# -*- coding: utf-8 -*-
"""Session 复用最小验证：临时 DB + mock CLI，不触碰真实 data/agent_hub.sqlite3。

运行：.venv/bin/python tests/test_session_reuse.py

派发解耦后：run_cli_agent 提交即返回；session 复用判定发生在派发时（结果在返回
摘要里），执行结果由 hook 异步回报。测试里起本地回调服务器 + 终态轮询。

用例：
1. 同一主题派发两次 → 第二次复用同一 cli session id 且 session_reused=True；
2. 追加式表述（"继续，…"）→ 复用同 agent 同目录最近 session；
3. 显式 session_key：不同主题文本但相同 [session_key:x] → 复用；
4. resume 失败（模拟 CLI 报 unknown option）→ hook 回报 failed 后自动降级新建重派；
5. 新主题任务 → 新建 session（不复用）。
"""
import asyncio
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(ROOT / "tests"))

import app.config as config  # noqa: E402

# 在 import db 之前把 DB/工作区指到临时目录（隔离真实数据库）
_TMP = Path(tempfile.mkdtemp(prefix="agent_hub_session_test_"))
config.DB_PATH = _TMP / "test.sqlite3"
config.WORKSPACE_DIR = _TMP / "ws"
config.SESSION_REUSE_ENABLED = True
config.TASK_RUNS_DIR = _TMP / "task_runs"

from app import agent_sessions, cli_agents, db  # noqa: E402
from hook_helper import hook_url, start_hook_server, wait_run_done  # noqa: E402

db.init_db()

# 注册一个模拟 CLI agent：新建时 --session-id 固定 id 并回显；resume 时校验 --resume
MOCK_SCRIPT = """
import sys
_args = sys.argv[1:]
if '--resume-broken' in _args:
    print('error: unknown option --resume')
    sys.exit(2)
if '--resume' in _args:
    _sid = _args[_args.index('--resume') + 1]
    print('[mock] resume session:', _sid)
elif '--session-id' in _args:
    _sid = _args[_args.index('--session-id') + 1]
else:
    _sid = 'untracked'
print('session_id=' + _sid)
print('[mock] task:', sys.stdin.read().strip()[:60])
"""
_RESUME_TPL = [sys.executable, "-c", MOCK_SCRIPT, "--resume", "{cli_session_id}"]

config.AGENT_SPECS["mocksess"] = {
    "label": "Mock Session Agent",
    "argv": [sys.executable, "-c", MOCK_SCRIPT],
    "stdin_prompt": True,
    "session": {
        "force_id_argv": ["--session-id", "{cli_session_id}"],
        "resume_argv": _RESUME_TPL,
    },
}
config.AGENT_SPECS["mockbroken"] = {
    "label": "Mock Resume-Broken Agent",
    "argv": [sys.executable, "-c", MOCK_SCRIPT],
    "stdin_prompt": True,
    "session": {
        "force_id_argv": ["--session-id", "{cli_session_id}"],
        "resume_argv": [sys.executable, "-c", MOCK_SCRIPT, "--resume-broken",
                        "{cli_session_id}"],
    },
}

CHAT = "test-chat"
received: list = []
srv = None
results: list[str] = []


def check(name: str, cond: bool, detail: str = "") -> None:
    results.append(f"{'PASS' if cond else 'FAIL'}  {name}  {detail}")
    if not cond:
        raise SystemExit("\n".join(results))


async def main() -> None:
    global srv
    srv = start_hook_server(cli_agents, received)[0]
    config.AGENT_HUB_HOOK_URL = hook_url(srv)

    # 用例 1：同一主题两次 → 复用（前序 hook 回报完成后才派发下一个，避免排队）
    r1 = await cli_agents.run_cli_agent("mocksess", "写一个快速排序算法并用示例验证",
                                        CHAT, 1, task_id="t1")
    await wait_run_done(db, 1)
    r2 = await cli_agents.run_cli_agent("mocksess", "写一个快速排序算法并用示例验证",
                                        CHAT, 2, task_id="t2")
    check("同主题第二次复用", r2["session_reused"] and
          r2["cli_session_id"] == r1["cli_session_id"],
          f"id={r1['cli_session_id']} reused={r2['session_reused']}")
    await wait_run_done(db, 2)

    # 用例 2：追加式表述 → 复用最近 session
    r3 = await cli_agents.run_cli_agent("mocksess", "继续，把快速排序改成支持自定义比较器",
                                        CHAT, 3, task_id="t3")
    check("追加表述复用最近 session", r3["session_reused"] and
          r3["cli_session_id"] == r1["cli_session_id"],
          f"reused={r3['session_reused']} reason={agent_sessions.normalize_topic('继续')}")
    await wait_run_done(db, 3)

    # 用例 3：显式 session_key
    r4 = await cli_agents.run_cli_agent("mocksess", "重构 pay 模块 [session_key:proj-pay]",
                                        CHAT, 4)
    await wait_run_done(db, 4)
    r5 = await cli_agents.run_cli_agent("mocksess", "给 pay 模块加日志 [session_key:proj-pay]",
                                        CHAT, 5)
    check("显式 session_key 复用", r5["session_reused"] and
          r5["cli_session_id"] == r4["cli_session_id"],
          f"id={r4['cli_session_id']}")
    await wait_run_done(db, 5)

    # 用例 4：resume 失败 → hook 回报 failed → finalize 自动降级新建重派
    await cli_agents.run_cli_agent("mockbroken", "写一个快速排序算法并用示例验证",
                                   CHAT, 6)
    await wait_run_done(db, 6)
    rb = await cli_agents.run_cli_agent("mockbroken", "写一个快速排序算法并用示例验证",
                                        CHAT, 7)
    check("resume 失败的 run 以复用身份派发", rb["session_reused"],
          f"reused={rb['session_reused']}")
    row7 = await wait_run_done(db, 7)
    check("resume 失败被 hook 回报为 failed", row7["status"] == "failed",
          f"status={row7['status']}")
    await asyncio.sleep(1.5)  # finalize 触发的降级重派（新建）时间
    redo = db.get_runs_for_message(7)
    check("resume 失败自动降级新建重派且成功",
          len(redo) >= 2 and redo[-1]["status"] == "done" and
          not redo[-1]["session_reused"] and
          redo[-1]["cli_session_id"] != row7["cli_session_id"],
          f"runs={[(r['status'], r['session_reused'], r['cli_session_id']) for r in redo]}")

    # 用例 5：新主题 → 新建
    r6 = await cli_agents.run_cli_agent("mocksess", "部署一个 nginx 反向代理",
                                        CHAT, 8)
    check("新主题新建 session", not r6["session_reused"] and
          r6["cli_session_id"] not in {r1["cli_session_id"], r4["cli_session_id"]},
          f"id={r6['cli_session_id']}")
    await wait_run_done(db, 8)

    # 台账核对：agent_runs 记录了 session；agent_sessions 表有台账
    with_db = db.list_agent_sessions()
    check("agent_sessions 表落库", len(with_db) >= 4, f"rows={len(with_db)}")
    run_row = db.get_runs_for_message(2)[0]
    check("agent_runs 记录 session 与复用标记",
          run_row["cli_session_id"] == r1["cli_session_id"] and run_row["session_reused"] == 1,
          f"run_cli_session={run_row['cli_session_id']}")

    srv.shutdown()
    print("\n".join(results))
    print(f"\n全部通过。临时目录（可删）：{_TMP}")


asyncio.run(main())
