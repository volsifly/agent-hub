# -*- coding: utf-8 -*-
"""微信桥接骨架自测（临时 DB/目录，不触真实数据、不连微信）。

运行：.venv/bin/python tests/test_wechat_bridge.py

验证：归一化消息解析、默认禁用、入站文本/图片 → 任务队列 + 图片落盘、
出站 assistant 回复经 transport 发回、OpenClaw 接入层明确判定不可用。
"""
import asyncio
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))

import app.config as config  # noqa: E402

_TMP = Path(tempfile.mkdtemp(prefix="agent_hub_wechat_"))
config.DB_PATH = _TMP / "test.sqlite3"
config.UPLOAD_DIR = _TMP / "uploads"
config.MEDIA_DIR = _TMP / "media"
config.WECHAT_MEDIA_DIR = _TMP / "media" / "wechat"
config.WECHAT_ILINK_STATE_DIR = _TMP / "wechat-state"  # 出站策略状态文件隔离到临时目录

from app import db, task_queue, wechat  # noqa: E402
from app.wechat import (OpenclawCliTransport, WebhookTransport,  # noqa: E402
                        parse_wechat_payload, WechatChannel, SESSION_ID)

db.init_db()
PNG = b"\x89PNG\r\n\x1a\n" + b"wechat-png" * 6
results = {}


class FakeResp:
    status_code = 200
    headers = {"content-type": "image/png"}
    content = PNG
    text = ""


class FakeHttp:
    async def get(self, url, **kw):
        return FakeResp()


class FakeTransport(WebhookTransport):
    def __init__(self):
        super().__init__()
        self.sent = []

    def available(self):
        return True, ""

    async def send_text(self, to, text):
        self.sent.append((to, text))


def capture_tasks():
    submitted = []
    orig = task_queue.create_task

    def fake_create(session_id, content, callback_url=None, attachment_tokens=None,
                    channel=""):
        submitted.append({"session_id": session_id, "content": content,
                          "tokens": attachment_tokens or [], "channel": channel})
        return {"id": "fake"}
    task_queue.create_task = fake_create
    return submitted, orig


def restore(orig):
    task_queue.create_task = orig


# 1. 归一化消息解析
def case1():
    t, m = parse_wechat_payload({"content": "你好"})
    ok1 = (t == "你好" and not m)
    t2, m2 = parse_wechat_payload({"msg_type": "image",
                                   "image_url": "https://e/x.png"})
    ok2 = (t2 == "" and len(m2) == 1 and m2[0]["url"] == "https://e/x.png")
    t3, m3 = parse_wechat_payload({"text": {"content": "看图"},
                                   "media": [{"url": "https://e/a.png", "type": "image"},
                                             {"url": "https://e/b.jpg", "name": "b.jpg"}]})
    ok3 = (t3 == "看图" and len(m3) == 2)
    return ok1 and ok2 and ok3, ([] if ok1 and ok2 and ok3 else
                                 [f"解析异常: {(t, m, t2, m2, t3, m3)}"])


results[1], d1 = case1()
print(("PASS" if results[1] else "FAIL") + " 归一化消息解析（文本/单图/多图数组）")
for d in d1:
    print("   -", d)

# 2. 默认禁用：回调拒绝、状态 enabled=false
async def case2():
    config.WECHAT_ENABLED = False
    config.WECHAT_TRANSPORT = "none"
    wechat._channel = None
    r = await wechat.handle_http_callback({"content": "hi"})
    st = wechat.status()
    ok = ("error" in r and st["enabled"] is False)
    return ok, ([] if ok else [f"禁用态不对: r={r}, status={st}"])


results[2], d2 = asyncio.run(case2())
print(("PASS" if results[2] else "FAIL") + " 默认禁用（不启用、回调拒绝）")
for d in d2:
    print("   -", d)

# 3. 启用 webhook 后的入站：文本消息入队到独立 session
async def case3():
    config.WECHAT_ENABLED = True
    config.WECHAT_TRANSPORT = "webhook"
    config.WECHAT_WEBHOOK_URL = "http://127.0.0.1:9/bridge"  # 不发真实请求
    config.WECHAT_CALLBACK_TOKEN = ""
    wechat._channel = None
    submitted, orig = capture_tasks()
    try:
        r = await wechat.handle_http_callback(
            {"msg_id": "wx1", "from": "wxid_user", "content": "帮我写个脚本"})
    finally:
        restore(orig)
    ok = (r.get("ok") and len(submitted) == 1
          and submitted[0]["session_id"] == SESSION_ID
          and submitted[0]["content"] == "帮我写个脚本"
          and submitted[0]["tokens"] == []
          and submitted[0]["channel"] == "wechat")
    return ok, ([] if ok else [f"入站文本异常: r={r}, submitted={submitted}"])


results[3], d3 = asyncio.run(case3())
print(("PASS" if results[3] else "FAIL") + " 入站文本消息 → 共享会话 + 渠道标识")
for d in d3:
    print("   -", d)

# 4. 入站图片 → 落盘 data/media/wechat + 回执含本地路径
async def case4():
    config.WECHAT_ENABLED = True
    config.WECHAT_TRANSPORT = "webhook"
    wechat._channel = None
    ch = wechat.get_channel()
    ch._http = FakeHttp()
    submitted, orig = capture_tasks()
    try:
        await ch.ingest_message(
            {"msg_id": "wx2", "from": "wxid_user", "msg_type": "image",
             "image_url": "https://e/pic.png"}, source="test")
    finally:
        restore(orig)
    c = submitted[0]["content"] if submitted else ""
    files = list(Path(config.WECHAT_MEDIA_DIR).glob("*.png")) if Path(config.WECHAT_MEDIA_DIR).exists() else []
    ok = (bool(submitted) and "[收到微信图片" in c and "本地路径" in c
          and any(str(p) in c for p in files) and bool(submitted[0]["tokens"]))
    return ok, ([] if ok else [f"图片落盘异常: content={c[:160]!r}, files={files}"])


results[4], d4 = asyncio.run(case4())
print(("PASS" if results[4] else "FAIL") + " 入站图片落盘 + 本地路径回执")
for d in d4:
    print("   -", d)

# 5. 出站：即时回复推回微信；推送类消息（非微信渠道来源）被抑制不推
async def case5():
    tr = FakeTransport()
    ch = WechatChannel(transport=tr)
    ch._bindings[SESSION_ID] = {"to": "wxid_user", "from": "wxid_user"}
    db.insert_message(SESSION_ID, "assistant", "dispatcher", "这是回复",
                      channel="wechat")
    # 2026-11-12 出站策略：微信只推即时回复（channel='wechat'），
    # web/agent_hook 等推送类消息不再挤占微信配额（钉钉/Web 不受影响）
    db.insert_message(SESSION_ID, "assistant", "dispatcher", "这是网页回复",
                      channel="web")
    ch._last_message_id[SESSION_ID] = 0
    await ch._push_pending_replies()
    first = len(tr.sent)
    await ch._push_pending_replies()  # 再推一次不应重发
    texts = [t for _, t in tr.sent]
    ok = (first == 1 and "这是回复" in texts
          and "这是网页回复" not in "".join(texts)
          and ch._last_message_id[SESSION_ID] >= 0
          and ch._stats.get("suppressed_total", 0) >= 1
          and len(tr.sent) == 1)
    return ok, ([] if ok else [f"即时回复过滤/抑制异常: sent={tr.sent}, stats={ch._stats}"])


results[5], d5 = asyncio.run(case5())
print(("PASS" if results[5] else "FAIL") + " 即时回复推送 + 推送类消息抑制 + 不重发")
for d in d5:
    print("   -", d)

# 6. OpenClaw 接入层明确判定不可用（本机无 openclaw 宿主）
def case6():
    ok, reason = OpenclawCliTransport().available()
    ok = (ok is False and "openclaw" in reason.lower() and "扫码" in reason)
    wb_ok, _ = WebhookTransport().available()  # 上面 case3 已设 URL
    return ok, ([] if ok else [f"OpenClaw 判定异常: ({ok}, {reason})"])


results[6], d6 = case6()
print(("PASS" if results[6] else "FAIL") + " OpenClaw 接入层判定不可用并给出原因")
for d in d6:
    print("   -", d)

print()
fails = [k for k, v in results.items() if not v]
print("全部通过" if not fails else f"失败用例: {fails}")
sys.exit(1 if fails else 0)
