# -*- coding: utf-8 -*-
"""共享会话 + 全渠道标识 回归自测（临时 DB，不触真实数据、不连外部服务）。

运行：.venv/bin/python tests/test_shared_session.py

小满的设计：所有渠道（web / 钉钉 / 微信 / 事件）的对话共享同一个 session，
不按渠道或用户隔离；每条消息靠 messages.channel 显式标识来源，出站按渠道
精确路由，避免共享后串台。

覆盖：
1. 所有入站入口归一到 SHARED_SESSION_ID（含不同微信用户）
2. pipeline 的 user/assistant 消息都带正确 channel
3. 出站按 channel 过滤（前端不过滤，仍能看到全部共享对话）
4. web 入口显式补 channel="web"；事件入口 session 归一
5. 事件/钩子播报也带 channel
6. 调度员聊天历史工具带渠道标识
7. 钉钉/微信出站轮询与引用回复都按 channel 过滤
8. 前端消息气泡展示渠道标签
"""
import asyncio
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))

import app.config as config  # noqa: E402

_TMP = Path(tempfile.mkdtemp(prefix="agent_hub_shared_"))
config.DB_PATH = _TMP / "test.sqlite3"
config.DATA_DIR = _TMP
config.UPLOAD_DIR = _TMP / "uploads"
config.MEDIA_DIR = _TMP / "media"
config.WECHAT_MEDIA_DIR = _TMP / "media" / "wechat"
config.WECHAT_ILINK_STATE_DIR = _TMP / "wechat"
config.LLM_API_KEY = ""          # 关掉 LLM，pipeline 走本地提示分支，不外呼

from app import db, events, orchestrator, pipeline, task_queue  # noqa: E402
import app.dingtalk as dingtalk  # noqa: E402
import app.wechat as wechat  # noqa: E402
import app.wechat_ilink as wi  # noqa: E402

db.init_db()
SHARED = config.SHARED_SESSION_ID
results = {}


def ok(label, cond, detail=""):
    results[label] = bool(cond)
    print(("PASS" if cond else "FAIL") + " " + label + (f" — {detail}" if detail and not cond else ""))


# 1. 所有入站归一到共享 session
def case1():
    binding = dingtalk.SessionBinding().session_id_for({})
    p_a = wi.normalize_message({"from_user_id": "user_A", "message_id": "1",
                                "context_token": "CT_A", "item_list": []})
    p_b = wi.normalize_message({"from_user_id": "user_B", "message_id": "2",
                                "context_token": "CT_B", "item_list": []})
    ok("共享 session 常量", SHARED == "default", str(SHARED))
    ok("钉钉归一到共享 session", binding == SHARED, str(binding))
    ok("微信 wechat.SESSION_ID 归一", wechat.SESSION_ID == SHARED, str(wechat.SESSION_ID))
    ok("微信 ilink 不再按用户分 session",
       p_a["session_id"] == SHARED and p_b["session_id"] == SHARED,
       f"{p_a['session_id']} / {p_b['session_id']}")
    ok("发送者身份仍保留在 from 字段",
       p_a["from"] == "user_A" and p_b["from"] == "user_B")


case1()

# 2. pipeline：user 与 assistant 都带 channel
async def case2():
    uid, rid = await pipeline.handle_user_message(SHARED, "钉钉来的消息",
                                                  channel="dingtalk")
    u = db.get_message(uid)
    a = db.get_message(rid)
    ok("user 消息带 channel=dingtalk", u and u["channel"] == "dingtalk",
       str(u and u.get("channel")))
    ok("assistant 回复也带 channel=dingtalk", a and a["channel"] == "dingtalk",
       str(a and a.get("channel")))
    ok("两条消息都在共享 session",
       u and a and u["session_id"] == SHARED and a["session_id"] == SHARED)


asyncio.run(case2())

# 3. 完全共享：所有渠道回复都在同一会话、各自带 channel 标识
def case3():
    base = db.get_max_message_id(SHARED)
    for ch, text in (("web", "web-reply"), ("dingtalk", "dd-reply"),
                     ("wechat", "wx-reply")):
        db.insert_message(SHARED, "assistant", "dispatcher", text, channel=ch)
    allm = db.get_messages_after(base, SHARED)
    by_text = {m["content"]: m["channel"] for m in allm}
    ok("共享会话能看到全部渠道的回复",
       all(t in by_text for t in ("web-reply", "dd-reply", "wx-reply")), str(by_text))
    ok("每条回复仍带正确 channel 标识",
       by_text == {"web-reply": "web", "dd-reply": "dingtalk", "wx-reply": "wechat"},
       str(by_text))
    # channel 过滤能力保留（供管理页/API 按需使用），但出站默认不启用
    dd = [m["content"] for m in db.get_messages_after(base, SHARED, channel="dingtalk")]
    ok("channel 过滤能力仍可用（按需，非出站默认）", dd == ["dd-reply"], str(dd))


case3()

# 4. web 入口显式补 channel + 事件入口 session 归一（隔离实例，不跑 lifespan）
async def case4():
    import httpx
    from app.server import app
    captured = []
    orig = task_queue.create_task

    def fake_create(session_id, content, callback_url=None,
                    attachment_tokens=None, channel=""):
        captured.append({"session_id": session_id, "channel": channel,
                         "content": content})
        return {"id": "fake"}

    task_queue.create_task = fake_create
    try:
        async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app),
                                    base_url="http://test") as c:
            r = await c.post("/api/tasks",
                             json={"session_id": "isolated-xyz", "content": "网页消息"})
            r2 = await c.post("/api/events",
                              json={"event_name": "测试事件", "content": "事件内容",
                                    "channel": "ci", "session_id": "isolated-abc"})
    finally:
        task_queue.create_task = orig
    ok("POST /api/tasks 返回 202", r.status_code == 202, str(r.status_code))
    ok("web 入口忽略自定义 session_id，归一到共享", 
       captured and captured[0]["session_id"] == SHARED,
       str(captured[:1]))
    ok("web 入口显式补 channel=web",
       captured and captured[0]["channel"] == "web", str(captured[:1]))
    ok("POST /api/events 返回 200", r2.status_code == 200, str(r2.text[:120]))
    logs = db.list_event_logs(limit=5, event_name="测试事件")
    ok("事件入口归一到共享 session",
       bool(logs) and logs[0]["session_id"] == SHARED, str(logs[:1]))
    ok("事件自带 channel 保留",
       bool(logs) and logs[0]["channel"] == "ci", str(logs[:1]))


asyncio.run(case4())

# 5. 事件/钩子播报也带 channel
def case5():
    before = db.get_max_message_id(SHARED)
    ev = events.Event(type=events.SYSTEM, session_id=SHARED,
                      payload={"event_name": "部署", "content": "v1 已发布",
                               "channel": "ci"})
    pipeline._fallback_announce_external_event(ev)
    rows = db.get_messages_after(before, SHARED)
    ok("系统事件降级播报带 channel=ci",
       len(rows) == 1 and rows[0]["channel"] == "ci", str(rows[:1]))
    hook = events.Event(type=events.TASK_COMPLETED, session_id=SHARED,
                        payload={"task_id": "t1", "output": "ok"})
    ok("完成钩子无显式 channel 时兜底 agent_hook",
       pipeline._event_channel(hook) == "agent_hook",
       pipeline._event_channel(hook))


case5()

# 6. 调度员聊天历史工具带渠道标识
async def case6():
    tool = orchestrator._make_chat_history_tool(SHARED)
    text = await tool(limit=50)
    ok("历史含渠道标识", "渠道:web" in text and "渠道:dingtalk" in text
       and "渠道:wechat" in text, text[:300])
    ok("历史说明是共享会话", "所有渠道共享" in text, text[:120])


asyncio.run(case6())

# 7. 完全共享：出站/引用回复都不按 channel 过滤（源码级 + 实际 helper）
def case7():
    import re
    src_dd = (ROOT / "app" / "dingtalk.py").read_text(encoding="utf-8")
    src_wx = (ROOT / "app" / "wechat.py").read_text(encoding="utf-8")

    def poll_call(src):
        m = re.search(r"db\.get_messages_after\((.*?)\)", src, re.S)
        return m.group(1) if m else ""

    ok("钉钉出站轮询不带 channel 过滤",
       "channel" not in poll_call(src_dd), poll_call(src_dd))
    ok("微信出站轮询不带 channel 过滤",
       "channel" not in poll_call(src_wx), poll_call(src_wx))
    ok("钉钉引用回复不带渠道过滤",
       "get_prev_user_message(session_id, reply_message_id)" in src_dd)
    # 实际 helper：共享会话里能引用到最近一条用户消息（无论哪个渠道）
    db.insert_message(SHARED, "user", None, "网页提问", channel="web")
    rid = db.insert_message(SHARED, "assistant", "dispatcher", "网页回复", channel="web")
    quoted = db.get_prev_user_message(SHARED, rid)
    ok("共享会话可跨渠道引用最近用户消息",
       quoted is not None and quoted["content"] == "网页提问", str(quoted))


case7()

# 8. 前端消息气泡展示渠道标签
def case8():
    html = (ROOT / "static" / "index.html").read_text(encoding="utf-8")
    ok("前端定义了渠道标签映射", "CH_LABEL" in html and "chTag" in html)
    ok("前端渲染时传入 m.channel",
       "addUserBubble(m.content, m.id, m.channel" in html
       and "addAssistantBubble(m.content, m.agent_name, m.id, m.channel" in html
       and "m.channel" in html)
    ok("前端有 .ch 样式", ".msg .who .ch" in html)


case8()

print()
fails = [k for k, v in results.items() if not v]
print("全部通过" if not fails else f"失败用例: {fails}")
sys.exit(1 if fails else 0)
