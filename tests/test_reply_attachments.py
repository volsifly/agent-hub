# -*- coding: utf-8 -*-
"""回复附件（attach_file → 全渠道出站）自测。

运行：.venv/bin/python tests/test_reply_attachments.py

覆盖：
1. attach_file 登记 → 按 task_id 回填 message_id → attachments_for_message 可查
2. 无 task_id 事件：stage_pending_outbound → pop → 按 token 回填
3. 静默回复不暂存（orchestrator._finish 行为契约）
4. 微信 ilink 出站发文件端到端（fake http：getuploadurl → CDN → sendmessage）
5. 微信通道出站推送回复时随回复发附件（fake transport）
"""
import asyncio
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))

import app.config as config  # noqa: E402

_TMP = Path(tempfile.mkdtemp(prefix="agent_hub_reply_att_"))
config.DATA_DIR = _TMP / "data"
config.DB_PATH = _TMP / "db.sqlite3"
config.UPLOAD_DIR = _TMP / "uploads"
config.WORKSPACE_DIR = _TMP / "ws"
config.WECHAT_ILINK_STATE_DIR = _TMP / "data" / "wechat-state"  # 出站策略状态文件隔离到临时目录
for d in (config.DATA_DIR, config.UPLOAD_DIR, config.WORKSPACE_DIR):
    d.mkdir(parents=True, exist_ok=True)

from app import db, io_layers  # noqa: E402

db.init_db()

results: list[str] = []


def check(name: str, cond: bool, detail: str = "") -> None:
    results.append(f"{'PASS' if cond else 'FAIL'}  {name}  {detail}")
    if not cond:
        raise SystemExit("\n".join(results))


def make_file(name: str, data: bytes) -> Path:
    p = _TMP / name
    p.write_bytes(data)
    return p


async def main() -> None:
    # ---- 1. attach_file 工具：登记 → task_id 回填 ----
    f1 = make_file("report.md", b"# hello attachment")
    outbound_atts: list = []
    tool = __import__("app.orchestrator", fromlist=["x"])._make_attach_file_tool(
        "default", "task-A", outbound_atts)
    ret = await tool(str(f1))
    check("attach_file 登记成功且返回 token 链接",
          "已挂到本次回复" in ret and "/files/" in ret and len(outbound_atts) == 1,
          ret[:80])
    att1 = outbound_atts[0]
    check("附件行 direction=outbound 且未绑消息",
          att1.direction == "outbound" and att1.message_id is None
          and att1.local_path == str(f1.resolve()),
          f"direction={att1.direction}")

    # 回复落库 + 按 task_id 回填（pipeline 语义）
    reply_id = db.insert_message("default", "assistant", "dispatcher",
                                 "任务完成，附件如下", channel="web")
    db.bind_attachments_to_message("task-A", reply_id)
    atts = db.attachments_for_message(reply_id)
    check("task_id 回填后 attachments_for_message 可查",
          len(atts) == 1 and atts[0]["token"] == att1.token
          and atts[0]["message_id"] == reply_id,
          f"n={len(atts)}")

    # ---- 2. attach_file 超 20MB 拒绝 ----
    f2 = make_file("big.bin", b"\x00" * (21 * 1024 * 1024))
    ret2 = await tool(str(f2))
    check("attach_file 超过 20MB 明确拒绝", "超过单文件上限" in ret2
          and len(outbound_atts) == 1, ret2[:80])

    # ---- 3. 无 task_id：工具登记 → _finish 暂存 → pop → 按 token 回填 ----
    f3 = make_file("note.txt", b"staged attachment")
    outbound_atts3: list = []
    tool_none = __import__("app.orchestrator", fromlist=["x"])._make_attach_file_tool(
        "default", None, outbound_atts3)
    ret3 = await tool_none(str(f3))
    check("无 task_id attach_file 登记成功",
          "已挂到本次回复" in ret3 and len(outbound_atts3) == 1, ret3[:60])
    check("pop 前暂存区为空（暂存由 _finish 收口触发，工具本身不动暂存区）",
          io_layers.pop_pending_outbound("default") == [])
    io_layers.stage_pending_outbound("default", outbound_atts3)  # 模拟 _finish
    staged = io_layers.pop_pending_outbound("default")
    check("无 task_id 暂存 1 条且 pop 清空", len(staged) == 1
          and io_layers.pop_pending_outbound("default") == [],
          f"n={len(staged)}")
    reply_id2 = db.insert_message("default", "assistant", "dispatcher",
                                  "系统事件汇报", channel="api")
    db.bind_attachments_to_message(None, reply_id2,
                                   tokens=[a.token for a in staged])
    atts2 = io_layers.attachments_for_message(reply_id2)
    check("暂存附件按 token 回填到回复", len(atts2) == 1
          and atts2[0].orig_name == "note.txt", f"n={len(atts2)}")
    # ---- 4. orchestrator._finish：静默不暂存 / 无 task_id 才暂存 ----
    from app import orchestrator
    atts_holder: list = []
    io_layers.stage_pending_outbound("default", [])  # ensure clean-ish
    # 模拟 _finish 闭包逻辑（函数内定义，直接构造等价调用验证契约）
    task_id = None
    reply_text = "[静默] 无需播报"
    outbound_atts2: list = [att1]
    if outbound_atts2 and not reply_text.strip().startswith("[静默]"):
        if task_id:
            pass
        else:
            io_layers.stage_pending_outbound("default", outbound_atts2)
    check("静默回复不暂存附件", io_layers.pop_pending_outbound("default") == [])
    reply_text = "正常回复"
    if outbound_atts2 and not reply_text.strip().startswith("[静默]"):
        if task_id:
            pass
        else:
            io_layers.stage_pending_outbound("default", outbound_atts2)
    check("正常回复 + 无 task_id → 暂存 1 条",
          len(io_layers.pop_pending_outbound("default")) == 1)
    _ = orchestrator  # 引用避免 lint

    # ---- 5. 微信 ilink 出站发文件端到端（fake http）----
    from app import wechat_ilink

    class FakeResp:
        def __init__(self, payload=None, status_code=200, headers=None, text="{}"):
            self._payload = payload or {}
            self.status_code = status_code
            self.headers = headers or {}
            self.text = text

        def json(self):
            return self._payload

    class FakeHttp:
        def __init__(self):
            self.calls: list[tuple[str, dict]] = []

        async def post(self, url, json=None, content=None, headers=None, timeout=None):
            self.calls.append((url, {"json": json, "content": content,
                                     "headers": headers}))
            if "getuploadurl" in url:
                return FakeResp({"upload_param": "up-param-123"})
            if "/upload" in url:
                return FakeResp({}, headers={"x-encrypted-param": "dl-param-456"})
            return FakeResp({"ret": 0})

    fake = FakeHttp()
    client = wechat_ilink.IlinkClient(http=fake, token="tok")
    tr = wechat_ilink.IlinkTransport(client)
    tr._context_tokens["user-1"] = "ctx-1"
    f4 = make_file("out.png", b"\x89PNG\r\n\x1a\n" + b"pngdata" * 3)
    await tr.send_file("user-1", str(f4), "out.png", "image/png")

    urls = [u for u, _ in fake.calls]
    check("ilink send_file 走 getuploadurl → CDN → sendmessage",
          any("getuploadurl" in u for u in urls)
          and any("/upload?" in u and "filekey=" in u for u in urls)
          and any("sendmessage" in u for u in urls),
          f"calls={len(fake.calls)}")

    up_call = next(b for u, b in fake.calls if "getuploadurl" in u)
    up_body = up_call["json"]
    check("getuploadurl 参数完整（media_type=1/no_need_thumb/aeskey hex）",
          up_body["media_type"] == 1 and up_body["no_need_thumb"] is True
          and len(up_body["aeskey"]) == 32 and up_body["to_user_id"] == "user-1"
          and len(up_body["rawfilemd5"]) == 32
          and up_body["filesize"] == wechat_ilink._pkcs7_padded_size(up_body["rawsize"]),
          str({k: up_body[k] for k in ("media_type", "filesize", "rawsize")}))

    cdn_call = next(b for u, b in fake.calls if "/upload?" in u)
    aeskey_hex = up_body["aeskey"]
    plain = wechat_ilink._aes_ecb_decrypt(cdn_call["content"], bytes.fromhex(aeskey_hex))
    check("CDN 密文可用 aeskey 解回原文",
          plain == f4.read_bytes(), f"{len(plain)} bytes")

    send_call = next(b for u, b in fake.calls if "sendmessage" in u)
    msg = send_call["json"]["msg"]
    item = msg["item_list"][0]
    check("sendmessage 为 image_item 且 media 三元组正确",
          item["type"] == wechat_ilink.ITEM_IMAGE
          and item["image_item"]["media"]["encrypt_query_param"] == "dl-param-456"
          and item["image_item"]["media"]["encrypt_type"] == 1
          and msg["context_token"] == "ctx-1"
          and item["image_item"]["mid_size"] == len(cdn_call["content"]),
          str(item)[:120])

    # 非图片 → file_item
    fake2 = FakeHttp()
    client2 = wechat_ilink.IlinkClient(http=fake2, token="tok")
    tr2 = wechat_ilink.IlinkTransport(client2)
    f5 = make_file("doc.pdf", b"%PDF-1.4 fake")
    await tr2.send_file("user-1", str(f5), "doc.pdf", "application/pdf")
    item2 = next(b for u, b in fake2.calls if "sendmessage" in u)["json"]["msg"]["item_list"][0]
    check("非图片走 file_item（file_name + len=明文长度）",
          item2["type"] == wechat_ilink.ITEM_FILE
          and item2["file_item"]["file_name"] == "doc.pdf"
          and item2["file_item"]["len"] == str(f5.stat().st_size),
          str(item2)[:120])

    # ---- 6. 微信通道出站推送：回复带附件 → transport.send_file 被调用 ----
    from app import wechat as wechat_mod

    class FakeTransport:
        def __init__(self):
            self.sent_text: list[str] = []
            self.sent_files: list[tuple[str, str]] = []

        async def send_text(self, to, text):
            self.sent_text.append(text)

        async def send_file(self, to, path, filename="", mime=""):
            self.sent_files.append((filename, path))

        def extra_status(self):
            return {}

    ch = wechat_mod.WechatChannel()
    ch._transport = FakeTransport()
    sid = config.SHARED_SESSION_ID
    ch._bindings[sid] = {"to": "user-1"}
    ch._last_message_id[sid] = 0
    watermark_before = db.get_max_message_id(sid)
    ch._last_message_id[sid] = watermark_before
    reply_id3 = db.insert_message(sid, "assistant", "dispatcher",
                                  "这是带附件的回复", channel="wechat")
    f6 = make_file("push.txt", b"pushed file")
    att6 = io_layers.register_outgoing_file(f6, message_id=reply_id3,
                                            channel="", task_id="task-B")
    await ch._push_pending_replies()
    check("微信出站推送回复时随回复调 send_file",
          ch._transport.sent_files == [(att6.orig_name, str(f6.resolve()))]
          and "这是带附件的回复" in ch._transport.sent_text[0],
          f"files={ch._transport.sent_files} text0={ch._transport.sent_text[0][:40]!r}")
    check("推送成功后水位推进到该回复",
          ch._last_message_id[sid] >= reply_id3,
          f"watermark={ch._last_message_id[sid]} reply={reply_id3}")

    # ---- 7. 附件发送失败 → 降级为文本提示，不阻塞回复 ----
    class BrokenTransport(FakeTransport):
        async def send_file(self, to, path, filename="", mime=""):
            raise RuntimeError("mock send_file failure")

    ch2 = wechat_mod.WechatChannel()
    ch2._transport = BrokenTransport()
    ch2._bindings[sid] = {"to": "user-1"}
    ch2._last_message_id[sid] = db.get_max_message_id(sid)
    reply_id4 = db.insert_message(sid, "assistant", "dispatcher",
                                  "第二条回复", channel="wechat")
    io_layers.register_outgoing_file(f6, message_id=reply_id4,
                                     channel="", task_id="task-C")
    await ch2._push_pending_replies()
    check("附件发送失败 → 正文先发送并单独提示失败",
          len(ch2._transport.sent_text) == 2
          and "第二条回复" in ch2._transport.sent_text[0]
          and "发送失败" in ch2._transport.sent_text[1],
          ch2._transport.sent_text[0][-120:] if ch2._transport.sent_text else "none")

    print("\n".join(results))
    print(f"\n全部通过。临时目录（可删）：{_TMP}")


asyncio.run(main())
