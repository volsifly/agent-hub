# -*- coding: utf-8 -*-
"""微信 ilink 协议（Python 直连）模拟自测：fake HTTP，不真连微信、不触真实数据。

运行：.venv/bin/python tests/test_wechat_ilink.py

依据 @tencent-weixin/openclaw-weixin@2.4.10（MIT）协议源码：
鉴权头 / 扫码状态机 / getUpdates 长轮询 / sendMessage 带 context_token /
CDN 媒体 AES-128-ECB 解密 / 归一化入站 / 端到端接入现有 WechatChannel。
"""
import asyncio
import base64
import json
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))

import app.config as config  # noqa: E402

_TMP = Path(tempfile.mkdtemp(prefix="agent_hub_ilink_"))
config.DB_PATH = _TMP / "test.sqlite3"
config.DATA_DIR = _TMP
config.UPLOAD_DIR = _TMP / "uploads"
config.MEDIA_DIR = _TMP / "media"
config.WECHAT_MEDIA_DIR = _TMP / "media" / "wechat"
config.WECHAT_ILINK_STATE_DIR = _TMP / "wechat"
config.WECHAT_ENABLED = True
config.WECHAT_TRANSPORT = "ilink"
config.WECHAT_CALLBACK_TOKEN = ""

from app import db, task_queue, wechat  # noqa: E402
import app.wechat_ilink as wi  # noqa: E402

from cryptography.hazmat.primitives import padding as _pad  # noqa: E402
from cryptography.hazmat.primitives.ciphers import Cipher, algorithms, modes  # noqa: E402

db.init_db()
results = {}

PNG = b"\x89PNG\r\n\x1a\n" + b"ilink-image-bytes" * 4
AES_KEY = bytes(range(16))


def aes_encrypt(plain: bytes, key: bytes) -> bytes:
    p = _pad.PKCS7(128).padder()
    padded = p.update(plain) + p.finalize()
    e = Cipher(algorithms.AES(key), modes.ECB()).encryptor()
    return e.update(padded) + e.finalize()


class FakeResp:
    def __init__(self, data=None, content=b"", status_code=200):
        self._data = data if data is not None else {}
        self.content = content
        self.status_code = status_code
        self.headers = {"content-type": "application/octet-stream"}
        self.text = json.dumps(self._data, ensure_ascii=False)

    def json(self):
        return self._data


class FakeHttp:
    """按 (method, url) 路由的假 HTTP；记录全部请求供断言。"""
    def __init__(self, handler):
        self.handler = handler
        self.calls = []

    async def post(self, url, json=None, headers=None, **kw):
        self.calls.append({"method": "POST", "url": url, "body": json,
                           "headers": headers or {}})
        return self.handler("POST", url, json)

    async def get(self, url, headers=None, **kw):
        self.calls.append({"method": "GET", "url": url, "body": None,
                           "headers": headers or {}})
        return self.handler("GET", url, None)


def client(handler):
    return wi.IlinkClient(http=FakeHttp(handler))


# 1. 常量 / 鉴权头 / base_info
def case1():
    ok = True
    detail = []
    if wi.client_version("2.4.10") != 132106:
        ok = False; detail.append("client_version 计算错误")
    if wi.client_version("1.0.11") != 65547:
        ok = False; detail.append("client_version 1.0.11 错误")
    bi = wi.base_info()
    if bi.get("channel_version") != "2.4.10" or not bi.get("bot_agent"):
        ok = False; detail.append(f"base_info 错误: {bi}")
    c = client(lambda m, u, b: FakeResp({}))
    h = c._post_headers("TOKEN123")
    for k, v in (("Content-Type", "application/json"),
                 ("AuthorizationType", "ilink_bot_token"),
                 ("iLink-App-Id", "bot"),
                 ("iLink-App-ClientVersion", "132106"),
                 ("Authorization", "Bearer TOKEN123")):
        if h.get(k) != v:
            ok = False; detail.append(f"header {k}={h.get(k)!r} 应为 {v!r}")
    try:
        int(base64.b64decode(h["X-WECHAT-UIN"]).decode())
    except Exception:
        ok = False; detail.append("X-WECHAT-UIN 不是 uint32 十进制的 base64")
    if "Authorization" in c._post_headers(""):
        ok = False; detail.append("无 token 时不应带 Authorization")
    return ok, detail


results[1], d1 = case1()
print(("PASS" if results[1] else "FAIL") + " 协议常量/鉴权头/base_info")
for d in d1: print("   -", d)

# 2. 扫码：get_bot_qrcode(POST) + get_qrcode_status(GET 长轮询)
async def case2():
    def handler(method, url, body):
        if "get_bot_qrcode" in url:
            return FakeResp({"qrcode": "QRCODE_ABC",
                             "qrcode_img_content": "https://liteapp.weixin.qq.com/q/abc"})
        if "get_qrcode_status" in url:
            return FakeResp({"status": "wait"})
        return FakeResp({})
    c = client(handler)
    qr = await c.fetch_qr_code()
    st = await c.poll_qr_status("QRCODE_ABC")
    posts = [x for x in c._http.calls if x["method"] == "POST"]
    gets = [x for x in c._http.calls if x["method"] == "GET"]
    ok = (qr.get("qrcode") == "QRCODE_ABC"
          and qr.get("qrcode_img_content", "").startswith("https://")
          and st.get("status") == "wait"
          and len(posts) == 1 and "bot_type=3" in posts[0]["url"]
          and posts[0]["body"] == {"local_token_list": []}
          and len(gets) == 1 and "qrcode=QRCODE_ABC" in gets[0]["url"])
    return ok, ([] if ok else [f"扫码接口异常: posts={posts}, gets={gets}, qr={qr}"])


results[2], d2 = asyncio.run(case2())
print(("PASS" if results[2] else "FAIL") + " 扫码接口（POST 取码 / GET 长轮询状态）")
for d in d2: print("   -", d)

# 3. getUpdates / sendMessage 协议体
async def case3():
    def handler(method, url, body):
        if "getupdates" in url:
            return FakeResp({"ret": 0, "msgs": [], "get_updates_buf": "BUF2",
                             "longpolling_timeout_ms": 30000})
        if "sendmessage" in url:
            return FakeResp({"ret": 0, "message_id": "srv1"})
        return FakeResp({})
    c = client(handler)
    c.token = "TOK"
    await c.get_updates("BUF1")
    await c.send_message("wxid_A", "你好", context_token="CT_FROM_INBOUND")
    gu = next(x for x in c._http.calls if "getupdates" in x["url"])
    sm = next(x for x in c._http.calls if "sendmessage" in x["url"])
    ok = True; detail = []
    if gu["body"].get("get_updates_buf") != "BUF1" or "base_info" not in gu["body"]:
        ok = False; detail.append(f"getUpdates body 错误: {gu['body']}")
    msg = sm["body"].get("msg", {})
    for k, v in (("to_user_id", "wxid_A"), ("message_type", 2),
                 ("message_state", 2), ("context_token", "CT_FROM_INBOUND")):
        if msg.get(k) != v:
            ok = False; detail.append(f"sendMessage msg.{k}={msg.get(k)!r} 应为 {v!r}")
    if not msg.get("client_id") or not msg.get("item_list"):
        ok = False; detail.append("sendMessage 缺 client_id/item_list")
    if msg["item_list"][0] != {"type": 1, "text_item": {"text": "你好"}}:
        ok = False; detail.append(f"item_list 错误: {msg['item_list']}")
    if "base_info" not in sm["body"]:
        ok = False; detail.append("sendMessage 缺 base_info")
    if sm["headers"].get("Authorization") != "Bearer TOK":
        ok = False; detail.append("sendMessage 缺 Bearer token")
    return ok, detail


results[3], d3 = asyncio.run(case3())
print(("PASS" if results[3] else "FAIL") + " getUpdates/sendMessage 协议体 + contextToken 回传")
for d in d3: print("   -", d)

# 4. 入站消息归一化
def case4():
    msg = {"message_id": "m123", "from_user_id": "wxid_A", "to_user_id": "bot",
           "create_time_ms": 1700000000000, "context_token": "CT_A",
           "item_list": [
               {"type": 1, "text_item": {"text": "看看这张图"}},
               {"type": 2, "image_item": {"aeskey": AES_KEY.hex(),
                                          "media": {"full_url": "https://cdn/x"}}},
           ]}
    p = wi.normalize_message(msg)
    ok = (p["msg_id"] == "m123" and p["from"] == "wxid_A"
          and p["content"] == "看看这张图" and len(p["media"]) == 1
          and p["media"][0]["type"] == "image"
          and p["context_token"] == "CT_A"
          and p["session_id"] == config.SHARED_SESSION_ID)
    return ok, ([] if ok else [f"归一化错误: {p}"])


results[4], d4 = case4()
print(("PASS" if results[4] else "FAIL") + " 入站消息归一化（文本+图片+contextToken+分用户 session）")
for d in d4: print("   -", d)

# 5. AES-128-ECB 解密 + 密钥解析 + CDN URL
async def case5():
    ok = True; detail = []
    # 三种密钥形态
    if wi.parse_aes_key({"aeskey": AES_KEY.hex()}) != AES_KEY:
        ok = False; detail.append("hex aeskey 解析失败")
    b64 = base64.b64encode(AES_KEY).decode()
    if wi.parse_aes_key({"media": {"aes_key": b64}}) != AES_KEY:
        ok = False; detail.append("base64 aes_key 解析失败")
    hex_in_b64 = base64.b64encode(AES_KEY.hex().encode()).decode()
    if wi.parse_aes_key({"media": {"aes_key": hex_in_b64}}) != AES_KEY:
        ok = False; detail.append("hex-in-base64 aes_key 解析失败")
    # CDN url
    if wi.cdn_url({"full_url": "https://cdn/full"}, "https://cdn/base") != "https://cdn/full":
        ok = False; detail.append("full_url 优先失效")
    if "encrypted_query_param=abc" not in wi.cdn_url(
            {"encrypt_query_param": "abc"}, "https://cdn/base"):
        ok = False; detail.append("CDN 拼接 URL 错误")
    # 真实加解密往返
    encrypted = aes_encrypt(PNG, AES_KEY)
    def handler(method, url, body):
        return FakeResp(content=encrypted)
    c = client(handler)
    plain, name, mime = await c.download_media(
        {"aeskey": AES_KEY.hex(), "media": {"full_url": "https://cdn/x"}},
        wi.ITEM_IMAGE)
    if plain != PNG:
        ok = False; detail.append("AES-ECB 解密结果与原文不一致")
    if mime != "image/png" or not name.endswith(".png"):
        ok = False; detail.append(f"图片 mime/文件名识别错误: {mime} {name}")
    # 解密后应是 CDN GET
    if not any(x["method"] == "GET" for x in c._http.calls):
        ok = False; detail.append("未发起 CDN GET")
    return ok, detail


results[5], d5 = asyncio.run(case5())
print(("PASS" if results[5] else "FAIL") + " CDN 媒体 AES-128-ECB 解密 / 密钥解析 / URL")
for d in d5: print("   -", d)

# 6. 扫码状态机：wait → confirmed，凭证落盘 0600
async def case6():
    state = {"n": 0}
    def handler(method, url, body):
        if "get_bot_qrcode" in url:
            return FakeResp({"qrcode": "QR", "qrcode_img_content": "https://qr/xyz"})
        if "get_qrcode_status" in url:
            state["n"] += 1
            if state["n"] == 1:
                return FakeResp({"status": "wait"})
            return FakeResp({"status": "confirmed", "bot_token": "BOT_TOKEN_1",
                             "ilink_bot_id": "bot_id_1",
                             "baseurl": "https://ilinkai.weixin.qq.com",
                             "ilink_user_id": "wxid_me"})
        if "getupdates" in url:
            return FakeResp({"ret": 0, "msgs": [], "get_updates_buf": "B"})
        return FakeResp({})
    c = client(handler)
    tr = wi.IlinkTransport(client=c)
    delivered = []
    await tr.start(on_message=lambda p: _noop(delivered, p))
    # 等状态机跑完（wait 分支里有 1s 轮询间隔，留足窗口）
    for _ in range(80):
        if tr.login_status == "connected":
            break
        await asyncio.sleep(0.05)
    ok = True; detail = []
    if tr.login_status != "connected" or not tr.connected:
        ok = False; detail.append(f"登录态错误: {tr.login_status}")
    if c.token != "BOT_TOKEN_1":
        ok = False; detail.append("token 未写入 client")
    acc = json.loads(tr._account_path.read_text(encoding="utf-8"))
    if acc.get("bot_token") != "BOT_TOKEN_1" or acc.get("bot_id") != "bot_id_1":
        ok = False; detail.append(f"凭证未落盘: {acc}")
    mode = oct(tr._account_path.stat().st_mode & 0o777)
    if mode != "0o600":
        ok = False; detail.append(f"凭证文件权限应为 0600，实际 {mode}")
    await tr.stop()
    return ok, detail


async def _noop(sink, p):
    sink.append(p)


results[6], d6 = asyncio.run(case6())
print(("PASS" if results[6] else "FAIL") + " 扫码状态机（wait→confirmed）+ token 0600 落盘")
for d in d6: print("   -", d)

# 7. 端到端：ilink 入站图片 → 落盘 → 任务入队（本地路径回执）→ 出站带 contextToken
async def case7():
    encrypted = aes_encrypt(PNG, AES_KEY)
    def handler(method, url, body):
        if method == "GET" and "cdn" in url:
            return FakeResp(content=encrypted)
        if "sendmessage" in url:
            return FakeResp({"ret": 0, "message_id": "srv2"})
        return FakeResp({})
    c = client(handler)
    c.token = "TOK_E2E"
    tr = wi.IlinkTransport(client=c)
    ch = wechat.WechatChannel(transport=tr)
    # 正常链路由 WechatChannel.start() 注入回调；此处绕过 start，手动绑定
    tr._on_message = ch.ingest_message
    submitted, orig = capture_tasks()
    try:
        msg = {"message_id": "m_e2e", "from_user_id": "wxid_A",
               "context_token": "CT_E2E_A", "create_time_ms": 1700000000000,
               "item_list": [
                   {"type": 1, "text_item": {"text": "看看这张图"}},
                   {"type": 2, "image_item": {
                       "aeskey": AES_KEY.hex(),
                       "media": {"full_url": "https://cdn.example.com/pic"}}},
               ]}
        await tr._deliver(msg)   # 归一化 → CDN 解密落盘 → channel.ingest_message
        session = config.SHARED_SESSION_ID
        ok = True; detail = []
        if len(submitted) != 1:
            ok = False; detail.append(f"未入队: {submitted}")
        else:
            c1 = submitted[0]
            if c1["session_id"] != session:
                ok = False; detail.append(f"session 错误: {c1['session_id']}")
            if c1["channel"] != "wechat":
                ok = False; detail.append(f"渠道标识错误: {c1['channel']!r}")
            if "看看这张图" not in c1["content"] or "[收到微信图片/附件]" not in c1["content"]:
                ok = False; detail.append(f"正文缺文本/收到图片回执: {c1['content'][:160]!r}")
            files = list(Path(config.WECHAT_MEDIA_DIR).glob("*.png"))
            if not files:
                ok = False; detail.append("图片未落盘")
            elif not any(str(p) in c1["content"] for p in files):
                ok = False; detail.append("正文里的本地路径与落盘文件不一致")
            elif files[0].read_bytes() != PNG:
                ok = False; detail.append("落盘字节与解密结果不一致")
            if not c1["tokens"]:
                ok = False; detail.append("附件 token 未传给识图/任务链路")
        if ch._bindings.get(session, {}).get("context_token") != "CT_E2E_A":
            ok = False; detail.append("binding 未保存 context_token")
        if tr._context_tokens.get("wxid_A") != "CT_E2E_A":
            ok = False; detail.append("transport 未记录 context_token")
        # 出站：assistant 回复 → sendmessage 必须带回同一个 context_token
        db.insert_message(session, "assistant", "dispatcher", "这是小满的回复",
                          channel="wechat")
        ch._last_message_id[session] = 0
        await ch._push_pending_replies()
        sends = [x for x in c._http.calls if "sendmessage" in x["url"]]
        if not sends:
            ok = False; detail.append("出站未调用 sendmessage")
        else:
            out = sends[-1]["body"]["msg"]
            if out.get("context_token") != "CT_E2E_A":
                ok = False; detail.append(f"出站未回传 context_token: {out.get('context_token')!r}")
            if out.get("to_user_id") != "wxid_A" or "这是小满的回复" not in str(out.get("item_list")):
                ok = False; detail.append(f"出站目标/内容错误: {out}")
        return ok, detail
    finally:
        restore(orig)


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


results[7], d7 = asyncio.run(case7())
print(("PASS" if results[7] else "FAIL") + " 端到端：入站图片解密落盘→任务入队→出站回传 contextToken")
for d in d7: print("   -", d)

# 8. 未启用时二维码接口明确返回不支持，且不会真连微信
def case8():
    config.WECHAT_TRANSPORT = "none"
    wechat._channel = None
    r = wechat.qrcode_status()
    ok = (r.get("supported") is False and r.get("qr_url") is None)
    config.WECHAT_TRANSPORT = "ilink"
    return ok, ([] if ok else [f"禁用态二维码接口异常: {r}"])


results[8], d8 = case8()
print(("PASS" if results[8] else "FAIL") + " 未启用 ilink 时二维码接口明确不支持")
for d in d8: print("   -", d)

# 9. 零环境变量默认启用：全新进程、剥掉所有 WECHAT_* 环境变量
def case9():
    import os
    import subprocess
    env = {k: v for k, v in os.environ.items()
           if not k.startswith("WECHAT_") and not k.startswith("AGENT_HUB_WECHAT")}
    env["AGENT_HUB_DATA_DIR"] = str(_TMP / "default_on")
    code = (
        "import app.config as c, app.wechat as w\n"
        "assert c.WECHAT_ENABLED is True, c.WECHAT_ENABLED\n"
        "assert c.WECHAT_TRANSPORT == 'ilink', c.WECHAT_TRANSPORT\n"
        "assert c.wechat_channel_enabled() is True\n"
        "assert w.get_channel().enabled is True\n"
        "s = w.status()\n"
        "assert s['enabled'] is True and s['transport'] == 'ilink', s\n"
        "assert s['connected'] is False, '未扫码不应误报在线'\n"
        "assert w.qrcode_status()['supported'] is True\n"
        "print('OK')\n"
    )
    try:
        r = subprocess.run([sys.executable, "-c", code], cwd=str(ROOT), env=env,
                           capture_output=True, text=True, timeout=60)
    except Exception as exc:  # noqa: BLE001
        return False, [f"子进程执行失败: {exc}"]
    ok = r.returncode == 0 and "OK" in r.stdout
    return ok, ([] if ok else [f"默认启用断言失败: rc={r.returncode} "
                               f"out={r.stdout!r} err={r.stderr[-400:]!r}"])


results[9], d9 = case9()
print(("PASS" if results[9] else "FAIL") + " 零环境变量默认启用（独立干净进程）")
for d in d9: print("   -", d)

print()
fails = [k for k, v in results.items() if not v]
print("全部通过" if not fails else f"失败用例: {fails}")
sys.exit(1 if fails else 0)
