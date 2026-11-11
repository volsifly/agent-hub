# -*- coding: utf-8 -*-
"""opcnode（OpenCode，经 ACP 接入）端到端最小验证：临时 DB + 真实 `opencode acp`。

运行：.venv/bin/python tests/test_opcnode_acp.py

链路：cli_agents.run_cli_agent（detached）→ task_hook_runner → acp_runner.py
（ACP client：initialize → session/new|load → prompt）→ hook 回调 → finalize 落账。

用例：
0. 单元断言：AGENT_SPECS.opcnode 模板占位符替换 / ses_ session id 解析 /
   resume 失败特征识别 / @opencode 别名路由。
1. 首次派发：run 完成 status=done，输出含答复，session id（ses_…）解析落库，
   agent_sessions 复用表登记该 session（收尾补登记，此前只有派发时有 id 才登记）。
2. 同 session_key 二次派发：reused=True，经 session/load 续接上下文
   （问上一轮答了什么，验证答案正确）。
3. 伪造失效 session id 派发：适配器自动降级新建（session_load_failed 标记），
   任务仍完成，收尾把复用表轮换到新 id。

前置：本机已安装 opencode 且已完成 `opencode auth login`（模型凭据沿用其自身配置）。
"""
import asyncio
import json
import sys
import tempfile
import uuid
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(ROOT / "tests"))

import app.config as config  # noqa: E402

_TMP = Path(tempfile.mkdtemp(prefix="agent_hub_opcnode_test_"))
config.DB_PATH = _TMP / "test.sqlite3"
config.WORKSPACE_DIR = _TMP / "ws"
config.TASK_RUNS_DIR = _TMP / "task_runs"
config.SESSION_REUSE_ENABLED = True

from app import agent_sessions, cli_agents, db, pipeline  # noqa: E402
from hook_helper import hook_url, start_hook_server, wait_run_done  # noqa: E402

db.init_db()

CHAT = "test-opcnode"


def check(name: str, cond: bool, detail: str = "") -> bool:
    print(f"{'✅' if cond else '❌'} {name}" + (f"：{detail}" if detail else ""),
          flush=True)
    return cond


def unit_checks() -> bool:
    ok = True
    # 0a. AGENT_SPECS 模板占位符替换（新建 / resume）
    spec = config.get_agent_specs()["opcnode"]
    argv = cli_agents._build_argv(spec, "/tmp/ws1", None, False)
    ok &= check("opcnode argv 新建模板", argv == [
        sys.executable, str(ROOT / "app" / "acp_runner.py"), "--cwd", "/tmp/ws1"],
        " ".join(argv))
    argv2 = cli_agents._build_argv(spec, "/tmp/ws1", "ses_abc123defgh", True)
    ok &= check("opcnode argv resume 模板",
                argv2[-2:] == ["--resume", "ses_abc123defgh"]
                and "--cwd" in argv2, " ".join(argv2))
    # 0b. ses_ session id 解析（acp_runner 输出格式）
    sid = agent_sessions.parse_cli_session_id(
        "[acp] session new ok: ses_e37c26fd2ffet9kPDTzosk3Dge\n"
        "session_id=ses_e37c26fd2ffet9kPDTzosk3Dge\n正文可能含其他 ses_xxx 字样")
    ok &= check("ses_ session id 解析", sid == "ses_e37c26fd2ffet9kPDTzosk3Dge", str(sid))
    ok &= check("旧格式 session id 解析不受影响",
                agent_sessions.parse_cli_session_id("session id: 3fa85f64-5717-4562")
                == "3fa85f64-5717-4562")
    # 0c. resume 失败特征（适配器降级标记 + OpenCode cwd 不匹配报错）
    ok &= check("session_load_failed 标记识别",
                agent_sessions.looks_like_resume_failure(
                    "[acp] session_load_failed: ... does not belong to cwd: /x"))
    # 0d. @前缀路由（@opencode 别名 → opcnode）
    m = pipeline._PREFIX_RE.match("@opencode 写个脚本")
    m2 = pipeline._PREFIX_RE.match("@opcnode 写个脚本")
    ok &= check("@opencode/@opcnode 前缀命中",
                bool(m and m2)
                and pipeline._PREFIX_ALIAS.get(m.group(1).lower()) == "opcnode"
                and pipeline._PREFIX_ALIAS.get(m2.group(1).lower(), m2.group(1).lower())
                == "opcnode")
    return bool(ok)


async def dispatch(task: str, msg_id: int, session_key: str) -> dict:
    sub = await cli_agents.schedule_cli_agent(
        "opcnode", task, CHAT, msg_id, session_key=session_key,
        emit=cli_agents._noop_emit)
    assert sub.get("submitted"), f"派发失败: {sub}"
    return sub


async def main() -> int:
    if unit_checks() is False:
        return 1

    srv, received = start_hook_server(cli_agents)
    config.AGENT_HUB_HOOK_URL = hook_url(srv)

    # 1. 首次派发（真实 opencode acp）
    msg1 = 101
    await dispatch("请只回复两个字母：PING。不要执行任何工具，不要解释。", msg1,
                   session_key="acp-e2e")
    row1 = await wait_run_done(db, msg1, timeout=180)
    ok = check("首次派发 status=done", row1["status"] == "done",
               f"status={row1['status']} exit={row1['exit_code']} err={row1['error']}")
    ok &= check("首次输出含 PING", "PING" in (row1["output"] or ""),
                (row1["output"] or "")[-200:])
    sid = row1.get("cli_session_id") or ""
    ok &= check("session id 已解析落库（ses_…）", sid.startswith("ses_"), sid)
    reg = db.find_active_session_by_key(
        agent_sessions.named_session_key("opcnode", "acp-e2e"))
    ok &= check("复用表已登记（收尾补登记）",
                bool(reg) and reg.get("cli_session_id") == sid,
                f"row={bool(reg)} id={reg.get('cli_session_id') if reg else None}")
    if not ok or not sid:
        return 1

    # 2. 同 session_key 二次派发 → session/load 续接上下文
    msg2 = 102
    await dispatch("我上一轮让你回复的两个字母是什么？只回复那两个字母本身，不要解释。",
                   msg2, session_key="acp-e2e")
    row2 = await wait_run_done(db, msg2, timeout=180)
    ok &= check("二次派发 status=done", row2["status"] == "done",
                f"status={row2['status']} exit={row2['exit_code']}")
    ok &= check("二次派发复用同一 session",
                row2.get("session_reused") == 1 and row2.get("cli_session_id") == sid,
                f"reused={row2.get('session_reused')} id={row2.get('cli_session_id')}")
    ok &= check("上下文已续接（答出 PING）", "PING" in (row2["output"] or ""),
                (row2["output"] or "")[-200:])

    # 3. 失效 session id → 适配器降级新建，复用表轮换
    msg3 = 103
    await dispatch("请只回复两个字母：DOG。不要执行任何工具，不要解释。",
                   msg3, session_key="acp-e2e")
    row3 = await wait_run_done(db, msg3, timeout=180)
    ok &= check("三次派发 status=done（仍复用原 session）",
                row3["status"] == "done" and row3.get("cli_session_id") == sid
                and "DOG" in (row3["output"] or ""),
                f"status={row3['status']} id={row3.get('cli_session_id')}")
    if not ok:
        return 1
    # 此时复用表指向 sid；人为把复用表改成假 id，模拟"登记的 session 已失效"
    fake = "ses_deadbeefdeadbeef"
    reg = db.find_active_session_by_key(
        agent_sessions.named_session_key("opcnode", "acp-e2e"))
    db.upsert_agent_session(agent="opcnode",
                            session_key=reg["session_key"], cli_session_id=fake,
                            project_path=reg["project_path"], topic=reg["topic"])
    msg4 = 104
    await dispatch("我上一轮让你回复的两个字母是什么？只回复那两个字母本身。",
                   msg4, session_key="acp-e2e")
    row4 = await wait_run_done(db, msg4, timeout=180)
    ok &= check("失效 id 派发仍完成（降级新建）", row4["status"] == "done",
                f"status={row4['status']} err={row4['error']}")
    ok &= check("日志含 session_load_failed 降级标记",
                "session_load_failed" in (row4["output"] or ""))
    new_sid = row4.get("cli_session_id") or ""
    ok &= check("复用表轮换到新 session id",
                new_sid.startswith("ses_") and new_sid not in (sid, fake),
                f"old={sid} fake={fake} new={new_sid}")
    reg2 = db.find_active_session_by_key(
        agent_sessions.named_session_key("opcnode", "acp-e2e"))
    ok &= check("复用表当前指向新 id",
                bool(reg2) and reg2.get("cli_session_id") == new_sid,
                str(reg2.get("cli_session_id") if reg2 else None))
    ok &= check("降级后新 session 上下文独立（不应答出 DOG 之前的 PING）",
                "PING" not in (row4["output"] or ""),
                (row4["output"] or "")[-120:])

    srv.shutdown()
    print(f"\n临时目录（可查日志 data/task_runs ↔ {_TMP}）", flush=True)
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(asyncio.run(main()))
