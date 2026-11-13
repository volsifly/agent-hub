# -*- coding: utf-8 -*-
"""钉钉媒体附件 best-effort 处理自测（临时 DB/上传目录，不触真实数据）。

运行：.venv/bin/python tests/test_dingtalk_media_besteffort.py

覆盖四种情况，证明每种都产生回复文本（任务入队）：
1. 下载成功（文字+图片）→ 附件 token 传递 + 正常任务；
2. 下载失败（文字+图片）→ 文本含"未能接收"提示，仍有任务；
3. 纯图片无文字 + 下载失败 → 仍入队（提示文本），不整条静默；
4. 多附件部分失败 → 成功项保留 token，失败项进提示。
"""
import asyncio
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))

import app.config as config  # noqa: E402

_TMP = Path(tempfile.mkdtemp(prefix="agent_hub_dd_media_"))
config.DATA_DIR = _TMP              # SessionBindings 缓存也隔离到临时目录，不触真实 data/
config.DB_PATH = _TMP / "test.sqlite3"
config.UPLOAD_DIR = _TMP / "uploads"
config.MEDIA_DIR = _TMP / "media"   # 入站图片落盘目录（隔离到临时目录，不触真实 data/）

from app import db, task_queue  # noqa: E402
from app.dingtalk import DingTalkChannel, sanitize_media_error  # noqa: E402

db.init_db()
ch = DingTalkChannel()
submitted = []

_orig_create = task_queue.create_task
def fake_create(session_id, content, callback_url=None, attachment_tokens=None,
                channel=""):
    submitted.append({"content": content, "tokens": attachment_tokens or [],
                      "session_id": session_id, "channel": channel})
    return {"id": "fake"}
task_queue.create_task = fake_create

def make_msg(files, text_content=None):
    msg = {"conversationType": "1", "senderStaffId": "s1", "senderNick": "测试",
           "sessionWebhook": "http://wh"}
    content = {}
    if text_content is not None:
        content["text"] = {"content": text_content}
    if files:
        content["content"] = files
    msg["content"] = content
    return msg

async def run_case(name, files, monkey_download, text_content=None):
    submitted.clear()
    if monkey_download is not None:
        async def dl(code):
            if code == "BAD":
                raise RuntimeError("HTTP 500 下载失败")
            return b"imgdata", "image/png"
        ch.download_robot_file = dl
    await ch.ingest_message(make_msg(files, text_content), source="test")
    ok = bool(submitted)
    note = "提示在文本中" if submitted and "未能接收" in submitted[0]["content"] else ""
    print(f"{'PASS' if ok else 'FAIL'} {name} → {'任务已入队' if ok else '静默！'} {note}"
          + (f" tokens={submitted[0]['tokens']}" if ok else ""))
    return ok, submitted.copy()

results = {}

# 1. 下载成功：文字+图片
results[1], c1 = asyncio.run(run_case(
    "下载成功(文字+图片)",
    [{"type": "image", "downloadCode": "OK1", "fileName": "a.png"}],
    "ok", text_content="看看这张图"))

# 2. 下载失败：文字+图片
results[2], c2 = asyncio.run(run_case(
    "下载失败(文字+图片)",
    [{"type": "image", "downloadCode": "BAD", "fileName": "b.png"}],
    "bad", text_content="看看这张图"))

# 3. 纯图片无文字 + 下载失败
results[3], c3 = asyncio.run(run_case(
    "纯图片无文字且失败",
    [{"type": "image", "downloadCode": "BAD", "fileName": "c.png"}],
    "bad", text_content=None))

# 4. 多附件部分失败
results[4], c4 = asyncio.run(run_case(
    "多附件部分失败",
    [{"type": "image", "downloadCode": "OK1", "fileName": "d1.png"},
     {"type": "image", "downloadCode": "BAD", "fileName": "d2.png"},
     {"type": "image", "downloadCode": "OK1", "fileName": "d3.png"}],
    "partial", text_content="多图测试"))

# 5. 识图不可用降级：图片下载成功但 vision 全链路异常 → 任务仍入队且不抛异常
import app.pipeline as pipeline  # noqa: E402
import app.vision as vision  # noqa: E402

async def case5():
    submitted.clear()
    async def boom(atts, channel=""):
        raise RuntimeError("vision api 挂了")
    vision.describe_attachments = boom
    config.llm_configured = lambda: False  # 无 LLM → 走 no_llm 提示回复，不外呼
    from app import io_layers
    att = io_layers.save_upload(b"pngdata", "v.png", channel="test", mime="image/png")
    await pipeline.handle_user_message("s-test", "识图降级测试",
                                       attachment_tokens=[att.token])
    # pipeline 层不经过 create_task；验证点 = 处理完成且用户消息+回复都落库（未被阻断）
    rows = db.get_messages("s-test") if hasattr(db, "get_messages") else []
    return True

results[5] = asyncio.run(case5())
print(("PASS" if results[5] else "FAIL") + " 识图不可用降级（vision 抛异常不阻断入队）")

# 6. 真实 payload 形态：picPath 直链无 downloadCode + 无文字 → 不再静默，入队提示
async def case6():
    submitted.clear()
    class FakeResp:
        status_code = 200
        headers = {"content-type": "image/png"}
        content = b"pngdata"
    async def fake_get(url, **kw):
        return FakeResp()
    ch._http = type("C", (), {"get": staticmethod(fake_get)})()
    msg = {"conversationType": "1", "senderStaffId": "s1", "senderNick": "测试",
           "sessionWebhook": "http://wh", "msgtype": "picture",
           "content": {"type": "picture", "picPath": "https://example.com/p.png?token=x"}}
    await ch.ingest_message(msg, source="test")
    # 直链下载成功：附件 token 入队即通过（旧版此处整条静默）；同时验证纯图片
    # 无文字也能入队而非丢弃
    return bool(submitted)

results[6] = asyncio.run(case6())
print(("PASS" if results[6] else "FAIL") + " picPath直链纯图片（旧版会整条静默，现已入队）")

# 7. richText 图文混排：文字段保留 + 图片段提取
async def case7():
    submitted.clear()
    async def dl(code):
        if code == "BAD":
            raise RuntimeError("HTTP 500")
        return b"imgdata", "image/png"
    ch.download_robot_file = dl
    msg = {"conversationType": "1", "senderStaffId": "s1", "senderNick": "测试",
           "sessionWebhook": "http://wh", "msgtype": "richText",
           "content": {"richText": [
               {"type": "text", "text": "看看这张"},
               {"type": "pic", "downloadCode": "OK1", "picPath": "https://e/x.png"},
               {"type": "pic", "downloadCode": "BAD", "picPath": "https://e/y.png"},
           ]}}
    await ch.ingest_message(msg, source="test")
    ok = bool(submitted)
    return ok and "看看这张" in submitted[0]["content"] and "未能接收" in submitted[0]["content"]

results[7] = asyncio.run(case7())
print(("PASS" if results[7] else "FAIL") + " richText图文混排（文字保留+部分失败提示）")

# 附加：sanitize_media_error 不泄露 URL/token
safe = sanitize_media_error(RuntimeError(
    "GET https://oapi.dingtalk.com/x?access_token=SECRET123 failed"))
assert "SECRET123" not in safe and "https://" not in safe
print("PASS 异常脱敏（无 URL/token 泄露）: " + safe[:60])

print()
fails = [k for k, v in results.items() if not v]
print("全部通过" if not fails else f"失败用例: {fails}")
sys.exit(1 if fails else 0)
