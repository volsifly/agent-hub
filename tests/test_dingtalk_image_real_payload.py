# -*- coding: utf-8 -*-
"""真实形态钉钉图片消息模拟验证（临时 DB/目录，不触真实数据）。

运行：.venv/bin/python tests/test_dingtalk_image_real_payload.py

与 test_dingtalk_media_besteffort.py 的区别：那条测的是历史里"自造"的
content.content=[{type:image,downloadCode}] 形态；本用例按钉钉官方《机器人接收消息》
真实形态构造：
  {"msgtype":"picture","content":{"downloadCode":"..."}}   ← 只有 downloadCode，无 type/URL
验证整条链路：解析 → POST messageFiles/download 换 downloadUrl → GET 下载字节 →
落盘 data/media/ → 任务正文含「收到图片+本地路径+downloadCode」→ 附件 token 交给识图链路。

同时验证：
- 文本消息链路不受影响（正文原样、不产生媒体回执、不落盘）；
- 官方 richText 形态（文字段无 type、图片段带 downloadCode）文字保留 + 图片落盘；
- 下载接口报错时降级为清晰文本提示，不崩、不静默；
- POST 契约（方法/json body/header）符合官方接口。
"""
import asyncio
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))

import app.config as config  # noqa: E402

_TMP = Path(tempfile.mkdtemp(prefix="agent_hub_dd_realimg_"))
config.DATA_DIR = _TMP              # SessionBindings 缓存隔离到临时目录，不触真实 data/
config.DB_PATH = _TMP / "test.sqlite3"
config.UPLOAD_DIR = _TMP / "uploads"
config.MEDIA_DIR = _TMP / "media"
config.DINGTALK_ROBOT_CODE = "ding_test_robot_code"  # 模拟已在 settings.json 配好

from app import db, task_queue  # noqa: E402
from app.dingtalk import DingTalkChannel  # noqa: E402

db.init_db()

PNG = b"\x89PNG\r\n\x1a\n" + b"fake-png-bytes" * 4
DOWNLOAD_CODE = "mIofN681TEST+/=realDownloadCode0001"
results = {}


class FakeResp:
    def __init__(self, status_code=200, json_data=None, content=b"",
                 headers=None, text=""):
        self.status_code = status_code
        self._json = json_data or {}
        self.content = content
        self.headers = headers or {}
        self.text = text

    def json(self):
        return self._json


class FakeHttp:
    """记录每次请求，供断言 POST 契约；downloadUrl 的 GET 返回图片字节。"""
    def __init__(self, post_resp=None, fail_download=False):
        self.calls = []
        self.post_resp = post_resp or FakeResp(
            json_data={"downloadUrl": "https://dl.example.com/p.png"})
        self.fail_download = fail_download

    async def post(self, url, json=None, headers=None, **kw):
        self.calls.append(("POST", url, json, headers))
        if self.fail_download:
            return FakeResp(status_code=400, text="invalidParameter.robotCode.downloadCode",
                            json_data={"errcode": "invalidParameter.robotCode.downloadCode"})
        return self.post_resp

    async def get(self, url, **kw):
        self.calls.append(("GET", url, None, kw))
        return FakeResp(content=PNG, headers={"content-type": "image/png"})


def make_channel(http):
    ch = DingTalkChannel()
    ch._http = http

    async def fake_token(force=False):
        return "TEST_ACCESS_TOKEN"
    ch._access_token = fake_token
    return ch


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


def base_msg(**over):
    msg = {
        "senderPlatform": "Android",
        "conversationId": "cidTEST000000000000000000000000000000",
        "chatbotCorpId": "dingd0b3ac2608de1a3c4ac5d6980864d335",
        "chatbotUserId": "$:LWCP_v1:$TESTUSER",
        "openThreadId": "cidTEST000000000000000000000000000000",
        "msgId": "msgTESTREALIMG0001",
        "senderNick": "测试",
        "senderStaffId": "staff1",
        "conversationType": "1",
        "sessionWebhook": "https://oapi.dingtalk.com/robot/sendBySession?token=xxx",
    }
    msg.update(over)
    return msg


# 1. 真实纯图片 payload：整条链路落盘 + 回执 + POST 契约
async def case1():
    http = FakeHttp()
    ch = make_channel(http)
    submitted, orig = capture_tasks()
    try:
        msg = base_msg(msgtype="picture", content={"downloadCode": DOWNLOAD_CODE})
        await ch.ingest_message(msg, source="test")
    finally:
        restore(orig)
    ok = True
    detail = []
    if not submitted:
        detail.append("图片消息被整条静默（未入队）")
        return False, detail, (None, None, [])
    c = submitted[0]
    for needle in ("[收到图片", "本地路径", "downloadCode", DOWNLOAD_CODE):
        if needle not in c["content"]:
            ok = False
            detail.append(f"正文缺少 {needle!r}: {c['content'][:120]!r}")
    # 共享会话 + 渠道标识（钉钉不再被错标成 web）
    if c["session_id"] != config.SHARED_SESSION_ID:
        ok = False
        detail.append(f"未使用共享会话: {c['session_id']!r}")
    if c["channel"] != "dingtalk":
        ok = False
        detail.append(f"渠道标识错误: {c['channel']!r}")
    # POST 契约：方法/路径/json body/header
    posts = [x for x in http.calls if x[0] == "POST"]
    if not posts:
        ok = False
        detail.append("没有发起 messageFiles/download 的 POST")
    else:
        _, url, body, headers = posts[0]
        if not url.endswith("/v1.0/robot/messageFiles/download"):
            ok = False
            detail.append(f"下载 URL 不对: {url}")
        if body != {"downloadCode": DOWNLOAD_CODE,
                    "robotCode": "ding_test_robot_code"}:
            ok = False
            detail.append(f"POST body 不对: {body}")
        if (headers or {}).get("x-acs-dingtalk-access-token") != "TEST_ACCESS_TOKEN":
            ok = False
            detail.append(f"缺少 access-token header: {headers}")
    # 落盘文件真实存在、内容正确、在 MEDIA_DIR 下、带 .png 扩展名
    files = list(Path(config.MEDIA_DIR).glob("*")) if Path(config.MEDIA_DIR).exists() else []
    pngs = [p for p in files if p.suffix.lower() in (".png", ".jpg", ".jpeg")]
    if not pngs:
        ok = False
        detail.append(f"data/media/ 下没有图片文件: {files}")
    else:
        p = pngs[0]
        if p.read_bytes() != PNG:
            ok = False
            detail.append("落盘字节与下载内容不一致")
        if str(p) not in c["content"]:
            ok = False
            detail.append("正文里的本地路径与真实落盘路径不一致")
    if not c["tokens"]:
        ok = False
        detail.append("没有把附件 token 交给识图/任务链路")
    return ok, detail, (c, pngs[0].name if pngs else None, posts)


results[1], detail1, extra1 = asyncio.run(case1())
print(("PASS" if results[1] else "FAIL") + " 真实 picture 消息落盘+POST 契约+回执"
      + (f" 文件={extra1[1]}" if extra1[2] else ""))
for d in detail1:
    print("   -", d)

# 2. 文本消息不受影响
async def case2():
    http = FakeHttp()
    ch = make_channel(http)
    submitted, orig = capture_tasks()
    media_before = len(list(Path(config.MEDIA_DIR).glob("*"))) if Path(config.MEDIA_DIR).exists() else 0
    try:
        # 清空本用例媒体目录，避免与 case1 混淆
        await ch.ingest_message(base_msg(msgtype="text",
                                          text={"content": "你好，帮我看段代码"}),
                                source="test")
    finally:
        restore(orig)
    media_after = len(list(Path(config.MEDIA_DIR).glob("*"))) if Path(config.MEDIA_DIR).exists() else 0
    if not submitted:
        return False, ["文本消息未入队"]
    c = submitted[0]["content"]
    ok = (c == "你好，帮我看段代码" and "[收到图片" not in c
          and "未能接收" not in c and submitted[0]["tokens"] == []
          and media_after == media_before and not http.calls)
    return ok, ([] if ok else [f"文本链路被污染: content={c!r}, tokens={submitted[0]['tokens']}, "
                               f"http_calls={http.calls}"])

results[2], detail2 = asyncio.run(case2())
print(("PASS" if results[2] else "FAIL") + " 文本消息链路不受影响")
for d in detail2:
    print("   -", d)

# 3. 官方 richText 形态：文字段无 type 也保留 + 图片段落盘
async def case3():
    http = FakeHttp()
    ch = make_channel(http)
    submitted, orig = capture_tasks()
    try:
        msg = base_msg(msgtype="richText", content={"richText": [
            {"text": "看看这张"},
            {"type": "picture", "downloadCode": "RICHTEXT_CODE_2"},
        ]})
        await ch.ingest_message(msg, source="test")
    finally:
        restore(orig)
    if not submitted:
        return False, ["richText 未入队"]
    c = submitted[0]["content"]
    ok = ("看看这张" in c and "[收到图片" in c and "RICHTEXT_CODE_2" in c
          and submitted[0]["tokens"])
    return ok, ([] if ok else [f"richText 解析异常: {c[:160]!r}"])

results[3], detail3 = asyncio.run(case3())
print(("PASS" if results[3] else "FAIL") + " 官方 richText 图文混排")
for d in detail3:
    print("   -", d)

# 4. 下载接口失败 → 清晰文本提示，不崩、不静默、不含"解析失败"
async def case4():
    http = FakeHttp(fail_download=True)
    ch = make_channel(http)
    submitted, orig = capture_tasks()
    crashed = False
    try:
        await ch.ingest_message(base_msg(msgtype="picture",
                                          content={"downloadCode": "BADCODE"}),
                                source="test")
    except Exception as exc:  # noqa: BLE001
        crashed = True
        return False, [f"下载失败导致抛异常: {type(exc).__name__}: {exc}"]
    finally:
        restore(orig)
    if not submitted:
        return False, ["下载失败后整条静默"]
    c = submitted[0]["content"]
    ok = (not crashed and "未能接收" in c and "解析失败" not in c
          and submitted[0]["tokens"] == [])
    return ok, ([] if ok else [f"降级提示不清晰: {c[:160]!r}"])

results[4], detail4 = asyncio.run(case4())
print(("PASS" if results[4] else "FAIL") + " 下载失败降级为清晰文本（不崩/不静默）")
for d in detail4:
    print("   -", d)

print()
fails = [k for k, v in results.items() if not v]
print("全部通过" if not fails else f"失败用例: {fails}")
sys.exit(1 if fails else 0)
