# -*- coding: utf-8 -*-
"""quota_guard 单测：派发前额度预检 + 本地 usage-limit 兜底，全 mock 不打面板、不派发。

运行：AGENT_HUB_DATA_DIR=<临时目录> .venv/bin/python tests/test_quota_guard.py

用例：
1. 恢复时间解析：真实事故文本 "try again at Nov 13th, 2026 6:04 PM" → 本地 2026-11-13 18:04；
2. 记录：命中 usage limit → 写本地兜底状态（reset_at）；未命中不写；
3. 面板预检（mock 快照）：7 天窗口耗尽 → 拒绝 + 原因含恢复时间/替代 agent；
   剩余充足 → 放行；阈值边界（剩余 4% 拒、6% 放）；非 codex 不拦；
4. 缓存：预检只走 quota 层既有快照缓存（force=False，不强制打面板）；
5. 本地兜底：面板不可达 + 未到期 usage-limit 记录 → 拒绝；记录过期/无记录 →
   放行并如实注明"无法探针"；
6. 接线：_make_dispatch_tool 的 dispatch 在预检拒绝时不调 schedule_cli_agent，
   放行时正常提交；self_evolve 同理。
"""
import asyncio
import json
import sys
import tempfile
from datetime import datetime, timedelta
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))
sys.path.insert(0, str(ROOT / "tests"))

import app.config as config  # noqa: E402

_TMP = Path(tempfile.mkdtemp(prefix="agent_hub_quota_guard_test_"))
config.DATA_DIR = _TMP
config.DB_PATH = _TMP / "test.sqlite3"

from app import cli_agents, orchestrator, quota, quota_guard  # noqa: E402

results: list[str] = []


def check(name: str, cond: bool, detail: str = "") -> None:
    results.append(f"{'PASS' if cond else 'FAIL'}  {name}  {detail[:120]}")
    if not cond:
        raise SystemExit("\n".join(results))


INCIDENT_OUTPUT = (
    "ERROR: You\u2019ve hit your usage limit. Upgrade to Pro "
    "(https://chatgpt.com/explore/pro), visit https://chatgpt.com/settings/usage "
    "to purchase more credits or try again at Nov 13th, 2026 6:04 PM."
)


def _snapshot(codex=None, glm=None):
    async def fake(force: bool = False):
        return {"glm": glm, "codex": codex, "collected_at": 0}
    return fake


def _write_state(reset_at: datetime, failed_at="2026-11-12T22:55:24+08:00") -> None:
    quota_guard._state_path().write_text(json.dumps({
        "agent": "codex", "failed_at": failed_at,
        "reset_at": reset_at.isoformat(timespec="seconds"),
        "source": "cli-output",
    }, ensure_ascii=False), encoding="utf-8")


# ---- 1. 恢复时间解析（真实事故文本）----
got = quota_guard._parse_reset_time(INCIDENT_OUTPUT)
check("①解析恢复时间", got is not None and
      datetime.fromisoformat(got) == datetime(2026, 11, 13, 18, 4).astimezone(),
      f"got={got}")
check("①b无Ordinal也解析", quota_guard._parse_reset_time(
    "try again at Nov 3, 2026 9:00 AM") is not None, "Nov 3, 2026 9:00 AM")
check("①c非UsageLimit输出返回None", quota_guard._parse_reset_time("all good") is None)

# ---- 2. 记录兜底状态 ----
state = quota_guard.record_usage_limit_failure("codex", INCIDENT_OUTPUT)
saved = quota_guard._load_local_state()
check("②命中即写状态", state is not None and saved is not None and
      saved.get("reset_at") == state.get("reset_at") and
      saved.get("agent") == "codex", f"saved={saved}")
check("②b未命中不写", quota_guard.record_usage_limit_failure(
    "codex", "normal output, exit 0") is None)

# ---- 3. 面板预检：7 天窗口耗尽 → 拒绝 ----
reset_epoch = datetime(2026, 11, 13, 18, 4).astimezone().timestamp()
quota.get_quota_snapshot = _snapshot(
    codex={"weekly_used_pct": 100, "weekly_reset_at": reset_epoch},
    glm={"window_5h_used_pct": 3})
v = asyncio.run(quota_guard.check_dispatch("codex"))
check("③耗尽拒绝", not v["allowed"], v["reason"])
check("③b原因含恢复时间", "2026-11-13" in v["reason"], v["reason"])
check("③c原因含替代agent", "opcnode" in v["reason"] and "codebuddy" in v["reason"]
      and "GLM 5h 剩 97%" in v["reason"], v["reason"])
check("③d原因含改派回执要求", "改派" in v["reason"])

# 剩余充足 → 放行
quota.get_quota_snapshot = _snapshot(
    codex={"weekly_used_pct": 50, "weekly_reset_at": reset_epoch})
v = asyncio.run(quota_guard.check_dispatch("codex"))
check("③e剩余50%放行", v["allowed"] and "50%" in v["reason"], v["reason"])

# 阈值边界：默认剩余 <5% 拒、=6% 放
quota_guard.BLOCK_REMAINING_PCT = 5.0
quota.get_quota_snapshot = _snapshot(
    codex={"weekly_used_pct": 96, "weekly_reset_at": reset_epoch})
v = asyncio.run(quota_guard.check_dispatch("codex"))
check("③f剩余4%拒绝", not v["allowed"], v["reason"])
quota.get_quota_snapshot = _snapshot(
    codex={"weekly_used_pct": 94, "weekly_reset_at": reset_epoch})
v = asyncio.run(quota_guard.check_dispatch("codex"))
check("③g剩余6%放行", v["allowed"], v["reason"])
quota_guard.BLOCK_REMAINING_PCT = float(
    getattr(config, "CODEX_WEEKLY_BLOCK_REMAINING_PCT", 5.0))

# 非 codex 不拦
v = asyncio.run(quota_guard.check_dispatch("opcnode"))
check("③h非codex直放", v["allowed"] and v["reason"] == "")

# ---- 4. 缓存：预检只走 quota 层既有缓存快照，不强制打面板 ----
calls = {"n": 0, "forced": 0}


def _counting(codex):
    async def fake(force: bool = False):
        calls["n"] += 1
        calls["forced"] += 1 if force else 0
        return {"glm": None, "codex": codex, "collected_at": 0}
    return fake


quota.get_quota_snapshot = _counting(
    {"weekly_used_pct": 10, "weekly_reset_at": reset_epoch})
asyncio.run(quota_guard.check_dispatch("codex"))
asyncio.run(quota_guard.check_dispatch("codex"))
check("④走缓存快照（force=False）", calls["n"] == 2 and calls["forced"] == 0,
      f"调用={calls['n']}，强制={calls['forced']}")

# ---- 5. 本地兜底：面板不可达 ----
_write_state(datetime.now().astimezone() + timedelta(hours=18))
quota.get_quota_snapshot = _snapshot(codex=None, glm=None)
v = asyncio.run(quota_guard.check_dispatch("codex"))
check("⑤兜底拒派", not v["allowed"] and "面板不可达" in v["reason"]
      and "usage-limit" in v["reason"], v["reason"])

# 记录过期 → 放行但注明无法探针
_write_state(datetime.now().astimezone() - timedelta(hours=1),
             failed_at="2026-11-10T22:55:24+08:00")
v = asyncio.run(quota_guard.check_dispatch("codex"))
check("⑤b记录过期放行+注明", v["allowed"] and "无法探针" in v["reason"], v["reason"])

# 无记录 → 放行但注明无法探针
quota_guard._state_path().unlink()
v = asyncio.run(quota_guard.check_dispatch("codex"))
check("⑤c无记录放行+注明", v["allowed"] and "无法探针" in v["reason"], v["reason"])

# ---- 6. 接线：dispatch 工具在拒绝时不提交 ----
submitted = {"n": 0}


async def _fake_schedule(agent_name, task, session_id, message_id, **kw):
    submitted["n"] += 1
    return {"submitted": True, "agent": agent_name, "task": task}


_orig_schedule = cli_agents.schedule_cli_agent
cli_agents.schedule_cli_agent = _fake_schedule

quota.get_quota_snapshot = _snapshot(
    codex={"weekly_used_pct": 100, "weekly_reset_at": reset_epoch},
    glm={"window_5h_used_pct": 3})
tool = orchestrator._make_dispatch_tool("codex", "default", 1, lambda *a, **k: None)
reply = asyncio.run(tool("测试任务"))
check("⑥dispatch拒绝不提交", submitted["n"] == 0 and "⛔" in reply
      and "改派" in reply, reply[:120])

quota.get_quota_snapshot = _snapshot(
    codex={"weekly_used_pct": 50, "weekly_reset_at": reset_epoch})
reply = asyncio.run(tool("测试任务"))
check("⑥b放行正常提交", submitted["n"] == 1 and "已后台提交" in reply, reply[:120])

cli_agents.schedule_cli_agent = _fake_schedule  # self_evolve 用同一 fake
sev = orchestrator._make_program_evolution_tools("default", 1, lambda *a, **k: None)
quota.get_quota_snapshot = _snapshot(
    codex={"weekly_used_pct": 100, "weekly_reset_at": reset_epoch})
reply = asyncio.run(sev[0]("加个参数", "codex"))
check("⑥cself_evolve拒绝", submitted["n"] == 1 and "⛔" in reply, reply[:120])
quota.get_quota_snapshot = _snapshot(
    codex={"weekly_used_pct": 50, "weekly_reset_at": reset_epoch})
reply = asyncio.run(sev[0]("加个参数", "codex"))
check("⑥dself_evolve放行", submitted["n"] == 2 and "已后台提交" in reply, reply[:120])
cli_agents.schedule_cli_agent = _orig_schedule

# ---- 7. 接线：pipeline @codex 前缀直连路径同样被预检拦截 ----
from app import db, pipeline  # noqa: E402
db.init_db()
_emit_calls = {"n": 0}


async def _fake_emit(event, payload):
    _emit_calls["n"] += 1


quota.get_quota_snapshot = _snapshot(
    codex={"weekly_used_pct": 100, "weekly_reset_at": reset_epoch},
    glm={"window_5h_used_pct": 3})
cli_agents.schedule_cli_agent = _fake_schedule
_, rid = asyncio.run(pipeline.handle_user_message(
    "quota-guard-chat", "@codex 跑个脚本", emit=_fake_emit))
blocked_reply = db.get_message(rid)["content"] if hasattr(db, "get_message") else ""
if not blocked_reply:
    rows = db.get_recent_messages("quota-guard-chat", 5)
    blocked_reply = next((r["content"] for r in rows
                          if r["role"] == "assistant" and "⛔" in r["content"]), "")
check("⑦@codex前缀拒绝", submitted["n"] == 2 and "未派发" in blocked_reply
      and "改派" in blocked_reply, blocked_reply[:120])

quota.get_quota_snapshot = _snapshot(
    codex={"weekly_used_pct": 50, "weekly_reset_at": reset_epoch})
asyncio.run(pipeline.handle_user_message(
    "quota-guard-chat", "@codex 跑个脚本", emit=_fake_emit))
check("⑦b@codex前缀放行", submitted["n"] == 3)
cli_agents.schedule_cli_agent = _orig_schedule

print("\n".join(results))
print(f"\n共 {len(results)} 项，全部通过 ✅")
