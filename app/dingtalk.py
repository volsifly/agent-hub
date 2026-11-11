# -*- coding: utf-8 -*-
"""钉钉机器人适配层（入站 + 出站）。

接入方式参考本机项目：
- /home/volsifly/work/hongling/dingtalk-file-sync-robot（NestJS，内置 Stream 协议客户端
  src/client.ts：gettoken → gateway/connections/open 订阅 → WebSocket 长连接，
  回调 topic /v1.0/im/bot/messages/get，出站 /v1.0/robot/groupMessages|oToMessages/send）
- /home/volsifly/work/hongling/dingtalk-stream-sdk-nodejs（同一协议的独立 SDK 实现）
- /home/volsifly/AI-WORK-SPACE/dingtalk-notify（出站 sampleMarkdown 消息体构造）

入站：钉钉机器人消息（Stream 回调 / 可选 HTTP 回调）→ 归入**共享会话**
`config.SHARED_SESSION_ID`（小满的设计：所有渠道、所有对话共享同一上下文，
不按渠道/用户隔离），调用 task_queue.create_task(..., channel="dingtalk")
投进现有任务队列；每一条 user/assistant 消息都带 `messages.channel='dingtalk'`
标识来源，完全复用既有调度链路，不改调度核心。

出站：出站推送器按 session 增量轮询 messages 表（与前端轮询同思路），
推送共享会话里的**全部 assistant 回复**（小满的设计：所有渠道完全共享，
web/微信/系统事件/任务完成汇报都推，不按 channel 过滤）；每条消息自带
channel 标识供区分来源。支持单聊 oToMessages / 群聊 groupMessages 的
markdown 与纯文本；回复以 `[静默]` 开头的不推送（管线本来就既不落库，这里再兜一道）。

配置缺失（DINGTALK_APP_KEY / APP_SECRET / ROBOT_CODE 任一为空）时通道自动禁用，
本地聊天与任务钩子链路完全不受影响。
"""
import asyncio
import base64
import hashlib
import hmac
import json
import mimetypes
import os
import re
import struct
import time
from pathlib import Path
from typing import Any

import httpx
from websockets.asyncio.client import ClientConnection, connect

from . import config, db, io_layers, task_queue

SILENT_MARK = "[静默]"
TOPIC_ROBOT = "/v1.0/im/bot/messages/get"
DEFAULT_TOKEN_TTL = 7000  # 官方 7200s，提前 200s 刷新
_MSG_TITLE_FALLBACK = config.DINGTALK_REPLY_TITLE
# 会话绑定持久化：服务/通道重启后仍能出站推送（sessionWebhook 过期时降级 API 发送）
BINDINGS_PATH = config.DATA_DIR / "dingtalk_bindings.json"


def _save_bindings(data: dict[str, dict[str, Any]]) -> None:
    try:
        BINDINGS_PATH.write_text(
            json.dumps(data, ensure_ascii=False), encoding="utf-8")
    except Exception as exc:  # noqa: BLE001  持久化失败不影响入站主链路
        _log(f"会话绑定持久化失败（忽略）: {exc}")


def _load_bindings() -> dict[str, dict[str, Any]]:
    try:
        data = json.loads(BINDINGS_PATH.read_text(encoding="utf-8"))
        return data if isinstance(data, dict) else {}
    except Exception:  # noqa: BLE001
        return {}


def _log(msg: str) -> None:
    print(f"[dingtalk] {msg}", flush=True)


# ---------- 消息体工具 ----------

def sanitize_media_error(exc: BaseException) -> str:
    """附件下载异常转安全提示：去 URL/凭据、限长，避免泄露 token 或超长刷屏。"""
    import re as _re
    msg = f"{type(exc).__name__}: {exc}"
    msg = _re.sub(r"(https?://\S+)", "<url>", msg)
    msg = _re.sub(r"((?:access[_-]?token|x-acs[^\s=:]*)[=: ]+)(\S+)",
                  r"\1<masked>", msg, flags=_re.IGNORECASE)
    return msg[:200]


def is_silent(text: str | None) -> bool:
    return not text or text.strip().startswith(SILENT_MARK)


# ---------- 真实钉钉媒体 payload 解析工具 ----------
# 官方《机器人接收消息》：纯图片消息形如
#   {"msgtype":"picture","content":{"downloadCode":"..."}}
# —— content 只有 downloadCode，既没有 type，也没有 picPath/url；下载接口见
# https://open.dingtalk.com/document/orgapp/download-the-file-content-of-the-robot-receiving-message
# 旧版 _extract_files 要求候选「有 type 或有 url」才算媒体，导致这种 payload 被跳过。
_DOWNLOAD_CODE_KEYS = (
    "downloadCode", "download_code", "pictureDownloadCode",
    "picDownloadCode", "mediaDownloadCode", "fileDownloadCode",
)
_URL_KEYS = (
    "picPath", "picture", "imageUrl", "mediaUrl", "downloadUrl",
    "url", "picUrl", "picURL", "photoUrl",
)
_MIME_EXT = {
    "image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif",
    "image/webp": ".webp", "image/bmp": ".bmp", "image/tiff": ".tiff",
    "image/svg+xml": ".svg", "audio/amr": ".amr", "audio/mpeg": ".mp3",
    "video/mp4": ".mp4", "application/pdf": ".pdf",
}


def _as_content_dict(value: Any) -> dict:
    """content 可能是 dict，也可能是 JSON 字符串（HTTP 回调/部分 SDK）。统一成 dict。"""
    if isinstance(value, dict):
        return value
    if isinstance(value, str) and value.lstrip().startswith(("{", "[")):
        try:
            parsed = json.loads(value)
            return parsed if isinstance(parsed, dict) else {}
        except ValueError:
            return {}
    return {}


def _ensure_ext(name: str, mime: str) -> str:
    """下载回来后按 Content-Type 补扩展名（官方：临时链接不含可信扩展名）。"""
    if Path(name).suffix:
        return name
    base = (mime or "").split(";")[0].strip().lower()
    ext = _MIME_EXT.get(base)
    if not ext and "/" in base:
        sub = base.split("/", 1)[1].split("+")[0]
        ext = "." + sub[:5] if sub.isalnum() else ""
    return name + (ext or ".bin")


def _received_media_note(received: list[dict]) -> str:
    """把「收到图片 + 本地路径 + downloadCode」整理成给调度员看的消息内容。"""
    lines = ["[收到图片/附件]（已下载到本地，可直接读取下列路径）"]
    for r in received:
        lines.append(f"- 本地路径：{r['local_path']}")
        lines.append(f"- 文件名：{r['name']}（{r['mime']}，{r['size']} 字节）")
        if r.get("download_code"):
            lines.append(f"- downloadCode：{r['download_code']}")
    return "\n".join(lines)


def _looks_like_markdown(text: str) -> bool:
    marks = ("```", "**", "###", "\n- ", "\n* ", "](", "\n> ")
    return text.lstrip().startswith(">") or any(m in text for m in marks)  # 首行 blockquote（引用回复）


def _title_of(text: str) -> str:
    """消息卡片标题 = 正文一句话总结。
    取首个有效内容行：剥掉 markdown 标记（标题/引用/列表/链接/加粗/行内代码），
    截取第一句（中英文句末标点），无句读取前 40 字；超长加省略号；
    空文本兜底回退「小满消息」，保证标题非空且不超过钉钉标题长度上限。
    """
    if not text or not text.strip():
        return _MSG_TITLE_FALLBACK
    for raw in text.strip().splitlines():
        if raw.lstrip().startswith(">"):
            continue  # 引用回复行（blockquote）不参与标题
        line = raw.strip()
        line = re.sub(r"^[\#>*\-\+\s]+", "", line)            # 标题/引用/列表符号
        line = re.sub(r"!\[[^\]]*\]\([^)]*\)", "", line)      # 图片
        line = re.sub(r"\[([^\]]*)\]\([^)]*\)", r"\1", line)  # 链接保留文字
        line = re.sub(r"`+", "", line)                        # 行内代码标记
        line = re.sub(r"\*\*?", "", line)                     # 加粗/斜体标记
        line = line.strip()
        if not line:
            continue
        m = re.match(r"^(.{1,40}?[。！？!?；;）)])(\s|$)", line)  # 第一句（≤40 字）
        title = (m.group(1) if m else line[:40]).strip()
        if len(title) < len(line):
            title += "…"
        return title or _MSG_TITLE_FALLBACK
    return _MSG_TITLE_FALLBACK


def _quote_for_reply(session_id: str, reply_message_id: int) -> str | None:
    """钉钉引用回复：取被回复的用户消息原文，返回引用块（markdown blockquote）。

    引用逻辑位置说明：只在"本次输出确实是回复某条用户消息"时加——取该条回复
    之前最近的一条消息，若 role=user 才引用其原文（截断到
    DINGTALK_QUOTE_MAX_CHARS 加省略号，不篡改原文）；完成钩子/系统事件产出
    （前面不是用户消息）或来源渠道判断不了（无绑定/查不到）时返回 None 不加，
    宁可少加不要错加。开关 DINGTALK_QUOTE_REPLY，超长截断 DINGTALK_QUOTE_MAX_CHARS。
    """
    if not config.DINGTALK_QUOTE_REPLY:
        return None
    try:
        # 完全共享：引用共享会话里最近的一条用户消息，不按渠道过滤
        prev = db.get_prev_user_message(session_id, reply_message_id)
    except Exception:  # noqa: BLE001  查询失败不加引用，不影响推送
        return None
    if not prev:
        return None
    content = (prev.get("content") or "").strip()
    if not content:
        return None
    # 引用块内不保留换行（钉钉 blockquote 逐行渲染，压成一行防止断引）
    flat = " ".join(content.split())
    limit = max(10, config.DINGTALK_QUOTE_MAX_CHARS)
    if len(flat) > limit:
        flat = flat[:limit] + "…"
    return flat


# ---------- 标题 LLM 一句话总结（失败降级 _title_of 截断） ----------

# 同正文复用已生成的标题，避免出站重试/多渠道重复调用 LLM（不影响去重等逻辑）
_TITLE_LLM_CACHE: dict[str, str] = {}
_TITLE_LLM_CACHE_MAX = 128

# 各 provider 的 OpenAI 兼容 chat/completions 端点兜底（base_url 未配置时）
_TITLE_LLM_DEFAULT_BASES = {
    "deepseek": "https://api.deepseek.com",
    "dashscope": "https://dashscope.aliyuncs.com/compatible-mode/v1",
}


def _chat_completions_url() -> str:
    base = config.LLM_BASE_URL.rstrip("/")
    if not base:
        base = _TITLE_LLM_DEFAULT_BASES.get(config.LLM_PROVIDER, "")
    if not base:
        raise RuntimeError("LLM_BASE_URL 未配置且 provider 无默认端点")
    if base.endswith("/chat/completions"):
        return base
    return base + "/chat/completions"


def _clean_llm_title(raw: str | None) -> str:
    """清洗 LLM 输出：去引号/前后缀说明/markdown 标记，截到标题上限。"""
    if not raw:
        return ""
    line = raw.strip().splitlines()[0].strip()
    line = line.strip("\"'“”「」『』《》*_#` ")
    line = re.sub(r"^(标题|总结|title)\s*[:：]\s*", "", line)
    line = line.strip().rstrip("。！？!?；;,，…")
    limit = max(4, config.DINGTALK_TITLE_MAX_CHARS)
    return line[:limit].strip()


async def summarize_title(text: str) -> str:
    """钉钉卡片标题：优先 LLM 一句话总结（≤30 字），任何异常降级首句截断。

    保证返回非空标题且绝不影响发送链路：LLM 未开启/未配置/超时/报错/空结果
    一律回退 _title_of 截断；正文为空直接用「小满消息」。
    """
    fallback = _title_of(text)
    if not text or not text.strip():
        return _MSG_TITLE_FALLBACK
    # 本身足够短就不浪费一次 LLM 调用
    if len(text.strip()) <= config.DINGTALK_TITLE_MAX_CHARS:
        return fallback
    if not config.DINGTALK_TITLE_LLM or not config.llm_configured():
        return fallback
    cache_key = hashlib.sha1(text[:2000].encode("utf-8")).hexdigest()
    cached = _TITLE_LLM_CACHE.get(cache_key)
    if cached:
        return cached
    prompt = (
        f"请为下面这条消息生成一个不超过{config.DINGTALK_TITLE_MAX_CHARS}个字的中文标题，"
        "概括核心事件，只输出标题本身：不要引号、不要句末标点、不要任何解释。\n\n"
        f"消息内容：\n{text[:2000]}"
    )
    t0 = time.monotonic()
    try:
        async with httpx.AsyncClient(
                timeout=config.DINGTALK_TITLE_LLM_TIMEOUT) as http:
            resp = await http.post(
                _chat_completions_url(),
                headers={"Authorization": f"Bearer {config.LLM_API_KEY}"},
                json={
                    "model": config.LLM_MODEL,
                    "temperature": 0.2,
                    # 推理模型的思考也计入 token，给足余量避免 finish_reason=length 截空
                    "max_tokens": 512,
                    "messages": [{"role": "user", "content": prompt}],
                })
        resp.raise_for_status()
        msg = resp.json()["choices"][0]["message"]
        # 推理模型（如 deepseek-*）正文可能落在 reasoning_content，
        # content 为空时从思考尾部提取最后一段候选标题
        content = msg.get("content") or ""
        if not content.strip():
            content = (msg.get("reasoning_content") or "").strip().splitlines()[-1] \
                if (msg.get("reasoning_content") or "").strip() else ""
        title = _clean_llm_title(content)
        if not title:
            raise ValueError("LLM 返回空标题")
        _TITLE_LLM_CACHE[cache_key] = title
        if len(_TITLE_LLM_CACHE) > _TITLE_LLM_CACHE_MAX:
            _TITLE_LLM_CACHE.pop(next(iter(_TITLE_LLM_CACHE)))
        _log(f"标题 LLM 总结 ok 耗时={time.monotonic() - t0:.1f}s title={title!r}")
        return title
    except Exception as exc:  # noqa: BLE001  降级截断，绝不阻断发送
        _log(f"标题 LLM 总结降级(截断兜底) 耗时={time.monotonic() - t0:.1f}s "
             f"原因={type(exc).__name__}: {str(exc)[:120]}")
        return fallback


def markdown_msg_param(title: str, text: str) -> tuple[str, str]:
    """sampleMarkdown 消息体（参考 dingtalk-notify 的 payload 构造）。"""
    return "sampleMarkdown", json.dumps({"title": title, "text": text}, ensure_ascii=False)


def text_msg_param(content: str, at_user_ids: list[str] | None = None) -> tuple[str, str]:
    param: dict[str, Any] = {"content": content}
    if at_user_ids:
        # 官方字段名即 atUerIds（历史拼写），群文本消息用它实现真 @
        param["atUerIds"] = at_user_ids
        param["atDingtalkIds"] = at_user_ids
    return "sampleText", json.dumps(param, ensure_ascii=False)


# ---------- 会话映射 ----------

class SessionBinding:
    """钉钉会话 ↔ 调度器 session_id 的映射（内存态，重新收消息即重建）。"""

    def __init__(self) -> None:
        self._by_session: dict[str, dict[str, Any]] = {}

    def session_id_for(self, msg: dict[str, Any]) -> str | None:
        # 小满的设计：所有渠道共享同一会话（SHARED_SESSION_ID），不按渠道/用户隔离。
        # 钉钉单聊/群聊统一归入共享线程；来源由 messages.channel='dingtalk' 标识。
        return config.SHARED_SESSION_ID

    def bind(self, session_id: str, msg: dict[str, Any]) -> None:
        conv_type = str(msg.get("conversationType") or msg.get("ConversationType") or "")
        self._by_session[session_id] = {
            "conversation_type": conv_type,
            "staff_id": (msg.get("senderStaffId") or msg.get("SenderStaffId")
                         or msg.get("senderId") or msg.get("SenderId") or ""),
            "sender_nick": msg.get("senderNick") or msg.get("SenderNick") or "",
            "open_conversation_id": (msg.get("openConversationId")
                                     or msg.get("OpenConversationId")
                                     or msg.get("conversationId")
                                     or msg.get("ConversationId") or ""),
            "session_webhook": (msg.get("sessionWebhook")
                                or msg.get("SessionWebhook") or ""),
        }
        _save_bindings(self._by_session)

    def get(self, session_id: str) -> dict[str, Any] | None:
        return self._by_session.get(session_id)

    def sessions(self) -> list[str]:
        return list(self._by_session)


# ---------- 回调加解密（HTTP 回调模式，aesKey 加解密） ----------

def _aes_key_bytes() -> bytes:
    raw = base64.b64decode(config.DINGTALK_CALLBACK_AES_KEY + "=")
    return raw[:32]


def callback_signature(timestamp: str, token: str) -> str:
    digest = hmac.new(token.encode(), timestamp.encode(), hashlib.sha256).digest()
    return base64.b64encode(digest).decode()


def callback_encrypt(plain: str) -> str:
    key = _aes_key_bytes()
    from cryptography.hazmat.primitives.ciphers import Cipher, algorithms, modes
    from cryptography.hazmat.primitives.padding import PKCS7

    msg = plain.encode()
    data = struct.pack("!I", len(msg)) + msg + config.DINGTALK_ROBOT_CODE.encode()
    data = secrets_bytes(16) + data
    padder = PKCS7(128).padder()
    data = padder.update(data) + padder.finalize()
    encryptor = Cipher(algorithms.AES(key), modes.CBC(key[:16])).encryptor()
    return base64.b64encode(encryptor.update(data) + encryptor.finalize()).decode()


def callback_decrypt(encrypt_b64: str) -> str:
    key = _aes_key_bytes()
    from cryptography.hazmat.primitives.ciphers import Cipher, algorithms, modes
    from cryptography.hazmat.primitives.padding import PKCS7

    decryptor = Cipher(algorithms.AES(key), modes.CBC(key[:16])).decryptor()
    data = decryptor.update(base64.b64decode(encrypt_b64)) + decryptor.finalize()
    unpadder = PKCS7(128).unpadder()
    data = unpadder.update(data) + unpadder.finalize()
    data = data[16:]  # 去掉前 16 字节随机串
    msg_len = struct.unpack("!I", data[:4])[0]
    return data[4:4 + msg_len].decode()


def secrets_bytes(n: int) -> bytes:
    import os as _os
    return _os.urandom(n)


# ---------- 钉钉通道 ----------

class DingTalkChannel:
    def __init__(self) -> None:
        self._bindings = SessionBinding()
        self._seen_msg_ids: list[str] = []  # 环形去重（Stream 服务端 60s 内会重推）
        self._seen_msg_id_set: set[str] = set()
        self._last_message_id: dict[str, int] = {}   # session -> 已推送的最大消息 id
        self._tasks: list[asyncio.Task] = []
        self._http: httpx.AsyncClient | None = None
        self._token: str = ""
        self._token_expire_at: float = 0.0
        self._stop = asyncio.Event()
        self.enabled = config.dingtalk_channel_enabled()
        self.connected = False
        self.last_error: str = ""

    # ---- 生命周期 ----

    async def start(self) -> None:
        if not self.enabled:
            _log("凭据未配置（DINGTALK_APP_KEY/APP_SECRET/ROBOT_CODE），通道已禁用")
            return
        # trust_env=False：忽略代理环境变量（钉钉 API 需直连）
        self._http = httpx.AsyncClient(timeout=15, trust_env=False)
        # 恢复上次持久化的会话绑定，重启后仍能向钉钉推送回复；
        # 水位直接推到当前最新消息，避免重启后把历史回复全部重推
        for sid, binding in _load_bindings().items():
            self._bindings._by_session[sid] = binding
            self._last_message_id[sid] = db.get_max_message_id(sid)
        # 入站消息直接进任务队列；确保队列已启动（幂等，正常时 lifespan 已先启动）
        await task_queue.start()
        self._tasks.append(asyncio.create_task(self._stream_loop(), name="dingtalk-stream"))
        self._tasks.append(asyncio.create_task(self._outbound_loop(), name="dingtalk-outbound"))
        _log(f"通道已启动（robotCode={config.DINGTALK_ROBOT_CODE}）")

    async def stop(self) -> None:
        self._stop.set()
        for t in self._tasks:
            t.cancel()
        if self._tasks:
            await asyncio.gather(*self._tasks, return_exceptions=True)
        self._tasks.clear()
        if self._http:
            await self._http.aclose()
            self._http = None
        self.connected = False
        _log("通道已停止")

    def status(self) -> dict[str, Any]:
        return {
            "enabled": self.enabled,
            "configured": config.dingtalk_configured(),
            "callback_configured": config.dingtalk_callback_configured(),
            "connected": self.connected,
            "robot_code": config.DINGTALK_ROBOT_CODE or None,
            "sessions": self._bindings.sessions(),
            "last_error": self.last_error or None,
        }

    # ---- API 凭据 ----

    async def _access_token(self, force: bool = False) -> str:
        if not force and self._token and time.time() < self._token_expire_at:
            return self._token
        resp = await self._http.get(
            f"{config.DINGTALK_OAPI_BASE}/gettoken",
            params={"appkey": config.DINGTALK_APP_KEY,
                    "appsecret": config.DINGTALK_APP_SECRET},
        )
        data = resp.json()
        token = data.get("access_token")
        if resp.status_code != 200 or not token:
            raise RuntimeError(f"gettoken 失败: {resp.status_code} {resp.text[:200]}")
        self._token = token
        self._token_expire_at = time.time() + int(data.get("expires_in") or DEFAULT_TOKEN_TTL) - 200
        return self._token

    # ---- 入站：Stream 长连接 ----

    async def _stream_loop(self) -> None:
        """参考本地 client.ts 的协议实现：gettoken → gateway 订阅 → WebSocket。"""
        backoff = 1.0
        while not self._stop.is_set():
            try:
                await self._access_token(force=True)
                sub = [{"type": "CALLBACK", "topic": TOPIC_ROBOT},
                       {"type": "EVENT", "topic": "*"}]
                resp = await self._http.post(
                    f"{config.DINGTALK_API_BASE}/v1.0/gateway/connections/open",
                    json={"clientId": config.DINGTALK_APP_KEY,
                          "clientSecret": config.DINGTALK_APP_SECRET,
                          "ua": "agent-hub", "subscriptions": sub},
                    headers={"Accept": "application/json"},
                )
                data = resp.json()
                endpoint, ticket = data.get("endpoint"), data.get("ticket")
                if not endpoint or not ticket:
                    raise RuntimeError(f"gateway 订阅失败: {resp.text[:200]}")
                async with connect(f"{endpoint}?ticket={ticket}") as ws:
                    self.connected = True
                    backoff = 1.0
                    _log("Stream 连接已建立，等待机器人消息…")
                    async for raw in ws:
                        await self._on_downstream(ws, raw)
            except asyncio.CancelledError:
                raise
            except Exception as exc:  # noqa: BLE001  断线自动重连
                self.connected = False
                self.last_error = f"{type(exc).__name__}: {exc}"
                _log(f"连接异常，{backoff:.1f}s 后重连：{self.last_error}")
                try:
                    await asyncio.wait_for(self._stop.wait(), timeout=backoff)
                    return
                except asyncio.TimeoutError:
                    pass
                backoff = min(backoff * 2, 60.0)

    async def _on_downstream(self, ws: ClientConnection, raw: str | bytes) -> None:
        try:
            msg = json.loads(raw)
        except (ValueError, TypeError):
            return
        mtype = msg.get("type")
        headers = msg.get("headers") or {}
        topic = headers.get("topic")
        if mtype == "SYSTEM":
            if topic == "ping":  # 心跳应答（参考 client.ts onSystem）
                await ws.send(json.dumps({"code": 200, "headers": headers,
                                          "message": "OK", "data": msg.get("data", "")}))
            elif topic in ("CONNECTED", "REGISTERED", "KEEPALIVE"):
                _log(f"Stream {topic}")
            elif topic == "disconnect":
                self.connected = False
            return
        if mtype == "CALLBACK" and topic == TOPIC_ROBOT:
            await self._on_robot_message(headers, msg.get("data"))
            await self._ack(ws, headers.get("messageId"), {"status": "SUCCESS"})
        elif mtype == "EVENT":
            await self._ack(ws, headers.get("messageId"))

    async def _ack(self, ws: ClientConnection, message_id: str | None,
                   data: Any = None) -> None:
        if not message_id:
            return
        await ws.send(json.dumps({
            "code": 200,
            "headers": {"contentType": "application/json", "messageId": message_id},
            "message": "OK",
            "data": json.dumps(data if data is not None else {"status": "SUCCESS"},
                               ensure_ascii=False),
        }))

    # ---- 入站：消息 → 任务队列 ----

    async def _on_robot_message(self, headers: dict, data: str | None) -> None:
        try:
            msg = json.loads(data or "{}")
        except ValueError:
            _log(f"回调 data 非 JSON，丢弃：{str(data)[:120]}")
            return
        msg_id = str(msg.get("msgId") or msg.get("MsgId") or headers.get("messageId") or "")
        if msg_id:
            if msg_id in self._seen_msg_id_set:
                return  # 服务端重推去重
            self._seen_msg_id_set.add(msg_id)
            self._seen_msg_ids.append(msg_id)
            if len(self._seen_msg_ids) > 500:
                for old in self._seen_msg_ids[:100]:
                    self._seen_msg_id_set.discard(old)
                del self._seen_msg_ids[:100]
        await self.ingest_message(msg, source="stream")

    async def ingest_message(self, msg: dict[str, Any], source: str) -> None:
        """把一条钉钉机器人消息转成调度器用户消息，投进现有任务队列。

        输入层：图片/文件经 download_robot_file（POST 换 downloadUrl）落盘到
        data/media/，并把「收到图片 + 本地路径 + downloadCode」写进任务正文，
        同时登记 io_layers 附件供识图链路使用；文本消息链路完全不变。
        """
        text = self._extract_text(msg)
        attachments: list[str] = []
        failures: list[str] = []
        received: list[dict] = []
        try:
            ok_atts, failures, received = await self._download_inbound_files(msg)
            attachments = [a.token for a in ok_atts]
        except Exception as exc:  # noqa: BLE001  整体兜底：绝不因附件链路静默
            failures = [sanitize_media_error(exc)]
            _log(f"入站附件处理整体异常（降级为纯文本）: {failures[0]}")
        # 成功落盘：把「收到图片 + 本地路径 + downloadCode」作为消息内容交给调度员
        if received:
            text = (text.rstrip() + "\n\n" + _received_media_note(received)).strip()
        # 下载失败提示：追加进任务文本，保证用户一定收到清晰回执，不崩、不静默
        if failures:
            note = "（提示：有 {} 个图片/附件未能接收：{}）".format(
                len(failures), "；".join(failures))
            text = (text.rstrip() + "\n\n" + note).strip()
        if not text.strip() and not attachments:
            # 绝不整条静默。媒体类消息即使文字/附件全部提取失败，也降级为清晰的
            # 文本提示继续入队；真正的空消息才忽略（记录脱敏 payload 结构便于定位）。
            if self._looks_like_media(msg):
                _log(f"媒体消息但未提取到文字/附件，降级为提示文本继续处理。"
                     f"payload结构: {self._payload_shape(msg)}")
                text = ("（提示：收到一条图片/媒体消息，但未能下载到本地——"
                        "可能是下载码已过期、robotCode 未配置或文件下载接口报错。"
                        "请重新发送图片，或改用文字描述内容）")
            else:
                _log(f"无可处理内容的消息，忽略（非媒体类型）。"
                     f"payload结构: {self._payload_shape(msg)}")
                return
        session_id = self._bindings.session_id_for(msg)
        if not session_id:
            _log(f"无法识别会话（conversationType 缺失），丢弃：{str(msg)[:160]}")
            return
        sender = (msg.get("senderStaffId") or msg.get("SenderStaffId")
                  or msg.get("senderId") or msg.get("SenderId") or "")
        nick = msg.get("senderNick") or msg.get("SenderNick") or ""
        if config.DINGTALK_ALLOWED_SENDERS and sender not in config.DINGTALK_ALLOWED_SENDERS:
            _log(f"发送者不在白名单，忽略 sender={sender}")
            return

        self._bindings.bind(session_id, msg)
        # 推送水位：从当前最新消息开始，只推之后新产生的回复
        self._last_message_id.setdefault(session_id, db.get_max_message_id(session_id))

        # 钉钉群里 @机器人 的文本形如 "@机器人 帮我…"，去掉 @ 前缀
        task_content = strip_at_prefix(text)
        print(f"[dingtalk] 入站消息 source={source} session={session_id} "
              f"from={nick or sender}: {task_content[:120]}", flush=True)

        # 复用现有任务队列：入队即返回，worker 走既有 pipeline 调度链路。
        # 显式带渠道标识，让 user/assistant 消息都标为 dingtalk（共享会话下不再靠前缀派生）
        task_queue.create_task(session_id, task_content,
                               attachment_tokens=attachments or None,
                               channel="dingtalk")

    @staticmethod
    def _extract_files(msg: dict[str, Any]) -> list[dict]:
        """提取消息中的文件/媒体附件描述（downloadCode 或直链 URL + 文件名）。

        关键修正（真实图片"解析失败"根因）：官方纯图片消息是
        {"msgtype":"picture","content":{"downloadCode":"..."}} —— content 里
        **只有 downloadCode，没有 type，也没有 picPath/url**。旧实现要求候选
        「type 命中媒体集合 或 有 url」才算媒体，于是这种 payload 被 `continue`
        跳过、downloadCode 根本没被取出、下载接口从未被调用。现在只要拿到
        downloadCode 就认定为可下载媒体，不再要求 type/url。

        兼容形态：content 为 dict 或 JSON 字符串；content.content 为 list/dict；
        content.richText / msg.richText / msg.media 数组；直链字段（picPath 等）。
        """
        content = _as_content_dict(msg.get("content"))
        candidates: list[Any] = []
        if content:
            inner = content.get("content")
            if isinstance(inner, list):
                candidates.extend(inner)
            elif isinstance(inner, dict):
                candidates.append(inner)
            elif isinstance(inner, str):
                obj = _as_content_dict(inner)
                if obj:
                    candidates.append(obj)
            rt = content.get("richText")
            if isinstance(rt, list):
                candidates.extend(rt)
            elif isinstance(rt, str):
                try:
                    parsed = json.loads(rt)
                    if isinstance(parsed, list):
                        candidates.extend(parsed)
                except ValueError:
                    pass
            candidates.append(content)
        for key in ("media", "richText"):
            v = msg.get(key)
            if isinstance(v, list):
                candidates.extend(v)
        files: list[dict] = []
        seen_codes: set[str] = set()
        for c in candidates:
            if not isinstance(c, dict):
                continue
            mtype = str(c.get("type") or "").lower()
            code = ""
            for dk in _DOWNLOAD_CODE_KEYS:
                val = c.get(dk)
                if isinstance(val, str) and val.strip():
                    code = val.strip()
                    break
            name = (c.get("fileName") or c.get("name") or c.get("filename") or "")
            url = ""
            for key in _URL_KEYS:
                val = c.get(key)
                if isinstance(val, str) and val.startswith(("http://", "https://")):
                    url = val
                    break
            if code:
                if code in seen_codes:
                    continue  # 同一媒体在多个候选里重复出现
                seen_codes.add(code)
                files.append({
                    "download_code": code,
                    "filename": str(name or f"dingtalk_{mtype or 'image'}"),
                    "type": mtype or "image",
                })
            elif url:
                ext = url.rsplit(".", 1)[-1].split("?")[0][:8]
                files.append({
                    "url": url,
                    "filename": str(name or f"dingtalk_media.{ext or 'bin'}"),
                    "type": mtype or "image",
                })
        return files

    @staticmethod
    def _looks_like_media(msg: dict[str, Any]) -> bool:
        """判断消息是否媒体类（即使字段未被识别，也不能整条静默丢弃）。"""
        msgtype = str(msg.get("msgtype") or msg.get("type") or "").lower()
        if msgtype in ("picture", "image", "file", "audio", "video", "media",
                       "richText", "photo"):
            return True
        content = _as_content_dict(msg.get("content"))
        if content:
            ctype = str(content.get("type") or "").lower()
            if ctype in ("picture", "image", "file", "audio", "video",
                         "media", "pic", "richText"):
                return True
            for key in ("picPath", "picture", "imageUrl", "mediaUrl",
                        "richText", *_DOWNLOAD_CODE_KEYS):
                if key in content:
                    return True
        if msg.get("media") or msg.get("richText"):
            return True
        return bool(DingTalkChannel._extract_files(msg))

    @staticmethod
    def _payload_shape(msg: dict[str, Any]) -> str:
        """脱敏的 payload 结构串：只保留字段名/类型/长度，值截断并去 URL/token。

        历史教训：旧版只取前 12 个 key、整串截到 400 字，导致真实图片消息里
        关键的 msgtype / content / downloadCode 字段全被截掉，排查时看不到。
        现在媒体相关字段优先展示、放宽数量与长度（值仍脱敏、仍截断）。
        """
        media_keys = ("msgtype", "content", "text", "media", "richText",
                      "picture", "picPath", *_DOWNLOAD_CODE_KEYS)

        def shape(v, depth=0):
            if depth > 4:
                return "…"
            if isinstance(v, dict):
                items = list(v.items())
                items.sort(key=lambda kv: (0 if kv[0] in media_keys else 1,))
                return "{" + ",".join(f"{k}:{shape(x, depth+1)}"
                                      for k, x in items[:30]) + "}"
            if isinstance(v, list):
                return f"list[{len(v)}]" + (f"[{shape(v[0], depth+1)}]" if v else "")
            if isinstance(v, str):
                s = sanitize_media_error(ValueError(v))  # 复用 URL/token 脱敏
                return f"str({len(v)})={s[:60]!r}"
            return type(v).__name__
        try:
            return shape(msg)[:1200]
        except Exception:  # noqa: BLE001
            return "<shape-error>"

    async def _download_inbound_files(self, msg: dict[str, Any]) -> tuple[list, list[str], list[dict]]:
        """把消息里的钉钉附件逐个下载落盘到 data/media/（best-effort）。

        返回 (成功 Attachment 列表, 失败原因列表, 已落盘附件明细列表)。
        明细含 本地路径 / 文件名 / downloadCode，供消息正文回执给调度员。
        单个附件失败只记日志并保留原因给用户提示，绝不影响其它附件与文本主链路。
        """
        from . import io_layers
        out: list = []
        failures: list[str] = []
        received: list[dict] = []
        for f in self._extract_files(msg):
            name = f.get("filename") or "未命名附件"
            code = f.get("download_code", "")
            try:
                if code:
                    data, mime = await self.download_robot_file(code)
                else:
                    # 直链形态（picPath 等）：直接 GET（URL 已脱敏后才可能进日志）
                    resp = await self._http.get(f["url"])
                    if resp.status_code >= 400:
                        raise RuntimeError(f"直链下载 HTTP {resp.status_code}")
                    mime = resp.headers.get("content-type", "application/octet-stream")
                    data = resp.content
                # 临时下载链接不带可信扩展名，按 Content-Type 补齐（图片才能被识图识别）
                final_name = _ensure_ext(name, mime)
                att = io_layers.save_upload(data, final_name, channel="dingtalk",
                                            mime=mime, directory=config.MEDIA_DIR)
                out.append(att)
                received.append({
                    "name": att.orig_name,
                    "local_path": att.local_path,
                    "download_code": code,
                    "mime": mime,
                    "size": att.size,
                })
                _log(f"入站附件已落盘 {att.local_path}（{att.size} 字节）")
            except Exception as exc:  # noqa: BLE001  单个失败不影响其它附件
                reason = sanitize_media_error(exc)
                failures.append(f"{name}: {reason}")
                # 旧版此处用 f['download_code']，直链附件无该键会在兜底里再抛 KeyError
                _log(f"入站附件下载失败 name={name} code={code[:16]}… 原因: {reason}")
        return out, failures, received

    async def download_robot_file(self, download_code: str) -> tuple[bytes, str]:
        """下载机器人收到的文件：先换下载链接，再拉取字节。

        官方接口（见 open.dingtalk.com）：
          POST /v1.0/robot/messageFiles/download
          header: x-acs-dingtalk-access-token
          body(JSON): {"downloadCode": "...", "robotCode": "..."}
          → {"downloadUrl": "临时链接"}；再 GET 该链接取字节。
        旧实现用 GET + query 参数，方法与参数位置都不对，真实调用会失败。
        未配置 robotCode 或接口失败时抛错（由调用方降级为清晰文本提示）。
        """
        if not config.DINGTALK_ROBOT_CODE:
            raise RuntimeError("DINGTALK_ROBOT_CODE 未配置，无法下载入站附件")
        token = await self._access_token()
        resp = await self._http.post(
            f"{config.DINGTALK_API_BASE}/v1.0/robot/messageFiles/download",
            json={"downloadCode": download_code,
                  "robotCode": config.DINGTALK_ROBOT_CODE},
            headers={"x-acs-dingtalk-access-token": token,
                     "Content-Type": "application/json"},
        )
        if resp.status_code >= 400:
            raise RuntimeError(f"messageFiles/download HTTP {resp.status_code}: {resp.text[:200]}")
        try:
            data = resp.json()
        except ValueError:
            raise RuntimeError(f"messageFiles/download 返回非 JSON: {resp.text[:200]}")
        if (data.get("errcode") not in (None, 0, "0")
                or not data.get("downloadUrl")):
            raise RuntimeError(f"messageFiles/download 未返回 downloadUrl: {str(data)[:200]}")
        file_resp = await self._http.get(data["downloadUrl"])
        if file_resp.status_code >= 400:
            raise RuntimeError(f"附件下载 HTTP {file_resp.status_code}")
        ctype = file_resp.headers.get("content-type", "application/octet-stream")
        return file_resp.content, ctype.split(";")[0]

    @staticmethod
    def _extract_text(msg: dict[str, Any]) -> str:
        # Stream 模式：content.text / text.content；HTTP 回调模式：text / content
        content = msg.get("content") or {}
        # content 为 JSON 字符串时先解析（部分 SDK/HTTP 回调形态）；纯文本字符串原样返回
        if isinstance(content, str):
            if content.lstrip().startswith(("{", "[")):
                content = _as_content_dict(content) or {}
            else:
                return content
        if isinstance(content, dict):
            inner = content.get("text")
            if isinstance(inner, dict) and inner.get("content"):
                return str(inner["content"])
            if isinstance(content.get("content"), str):
                return content["content"]
            rt = content.get("richText")
            if isinstance(rt, list):
                # 官方 richText 文字段形如 {"text":"..."}（无 type），图片段带 downloadCode；
                # 旧版只认 type=="text"，会把官方文字段丢掉。
                parts = [str(i.get("text") or "") for i in rt
                         if isinstance(i, dict) and i.get("text")
                         and not any(k in i for k in _DOWNLOAD_CODE_KEYS)]
                if parts:
                    return "".join(parts)
        text = msg.get("text")
        if isinstance(text, dict) and text.get("content"):
            return str(text["content"])
        if isinstance(text, str):
            return text
        return ""

    # ---- 出站：增量轮询 assistant 回复 → 推回钉钉 ----

    async def _outbound_loop(self) -> None:
        while not self._stop.is_set():
            try:
                await asyncio.wait_for(self._stop.wait(),
                                       timeout=config.DINGTALK_POLL_INTERVAL)
                return
            except asyncio.TimeoutError:
                pass
            try:
                await self._push_pending_replies()
            except asyncio.CancelledError:
                raise
            except Exception as exc:  # noqa: BLE001  推送失败不影响主链路
                self.last_error = f"推送失败: {exc}"
                _log(self.last_error)

    async def _push_pending_replies(self) -> None:
        for session_id in self._bindings.sessions():
            watermark = self._last_message_id.get(session_id, 0)
            # 小满的设计：所有渠道完全共享 —— 推送共享会话里的**全部** assistant
            # 回复（web/微信/系统事件/任务完成汇报都推），不按 channel 过滤。
            # 每条消息自带 channel 标识，供接收方/调度员区分来源。
            rows = db.get_messages_after(watermark, session_id, limit=50)
            # 只挑出要推送的 assistant 回复；水位推进放在发送成功之后，
            # 推送失败下轮重试，不丢回复
            pending = []
            for row in rows:
                if row.get("role") == "assistant":
                    text = row.get("content") or ""
                    if not is_silent(text):
                        # 输出层：该回复若登记了附件，一并下发
                        # （db.attachments_for_message 返回 dict 行，_send_file_to_session 按 key 取）
                        atts = db.attachments_for_message(row["id"])
                        # 引用回复：仅当该回复确实在回某条用户消息时取到引用内容
                        pending.append((row["id"], text, atts,
                                        _quote_for_reply(session_id, row["id"])))
            sent_id = watermark  # 最后一条推送成功的回复 id
            try:
                for row_id, text, atts, quote in pending:
                    await self._push_reply(session_id, text, attachments=atts,
                                           quote=quote)
                    sent_id = max(sent_id, row_id)
            finally:
                # 已成功项的水位先落账（中途失败不重推已发出的回复）；
                # 失败项本身及其后内容下轮重试，不会丢
                if sent_id > watermark:
                    self._last_message_id[session_id] = sent_id

    async def _push_reply(self, session_id: str, text: str,
                          attachments: list[dict] | None = None,
                          quote: str | None = None) -> None:
        binding = self._bindings.get(session_id) or {}
        conv_type = binding.get("conversation_type")
        # 引用回复：正文前前置 markdown blockquote（钉钉 markdown 原生支持「>」），
        # 只在调用方判定"回复某条钉钉用户消息"时传入 quote，其余保持原样
        if quote:
            text = f"> 回复：{quote}\n\n{text}"
        # 输出层：先发文本，再逐个发文件（失败降级：文本追加提示，不抛错阻断水位）
        if attachments:
            ok = []
            for att in attachments:
                try:
                    await self._send_file_to_session(session_id, binding, att)
                    ok.append(att["orig_name"])
                except Exception as exc:  # noqa: BLE001
                    reason = sanitize_media_error(exc)
                    _log(f"附件下发失败: {att.get('orig_name')}: {type(exc).__name__}: {reason}")
                    text = text.rstrip() + (
                        f"\n\n（附件 {att.get('orig_name')} 发送失败：{reason}；"
                        f"请在 Web 页面下载）")
            if ok:
                text = text.rstrip() + f"\n\n📎 文件发送请求已受理：{', '.join(ok)}"
        try:
            webhook = binding.get("session_webhook")
            if webhook:
                # 最可靠路径：直接回复入站事件自带的 sessionWebhook，
                # 不依赖 robotCode/staffId/openConversationId 等配置正确性；
                # webhook 失效/过期时降级走 oToMessages/groupMessages
                try:
                    await self.send_via_webhook(webhook, text)
                    _log(f"回复已推送(sessionWebhook) session={session_id} {len(text)} 字符")
                    return
                except Exception as exc:  # noqa: BLE001
                    _log(f"sessionWebhook 推送失败，降级走发送接口: {exc}")
            if conv_type == "1":  # 单聊
                await self.send_to_user(binding.get("staff_id"), text)
            elif conv_type == "2":  # 群聊
                at = [binding["staff_id"]] if (config.DINGTALK_AT_SENDER and binding.get("staff_id")) else None
                await self.send_to_group(binding.get("open_conversation_id"), text,
                                         at_user_ids=at, sender_nick=binding.get("sender_nick"))
            else:
                return
            _log(f"回复已推送 session={session_id} {len(text)} 字符")
        except Exception as exc:  # noqa: BLE001
            _log(f"推送失败 session={session_id}: {exc}")
            raise

    # ---- 出站：发送 API ----

    async def _robot_send(self, path: str, body: dict[str, Any]) -> dict:
        token = await self._access_token()
        resp = await self._http.post(
            f"{config.DINGTALK_API_BASE}{path}",
            json=body,
            headers={"x-acs-dingtalk-access-token": token,
                     "Content-Type": "application/json"},
        )
        # 打印 HTTP 状态与返回体（截断，不含请求体以免泄露凭据相关字段）
        _log(f"send {path} -> HTTP {resp.status_code} body={resp.text[:200]!r}")
        try:
            data = resp.json()
        except ValueError:
            raise RuntimeError(f"send {path} 返回非 JSON（HTTP {resp.status_code}）: {resp.text[:300]}")
        if (resp.status_code >= 400 or data.get("errcode") not in (None, 0, "0")
                or data.get("code") not in (None, 0, "0", "ok", "OK")
                or data.get("invalidStaffIdList") or data.get("filteredStaffIdList")):
            raise RuntimeError(f"send {path} 失败 HTTP {resp.status_code}: {str(data)[:300]}")
        return data

    async def upload_media(self, path: str, mime: str = "application/octet-stream") -> str:
        """上传本地文件为钉钉媒体（/media/upload，type=file），返回 mediaId。"""
        token = await self._access_token()
        with open(path, "rb") as fh:
            resp = await self._http.post(
                f"{config.DINGTALK_OAPI_BASE}/media/upload",
                params={"access_token": token, "type": "file"},
                files={"media": (os.path.basename(path), fh, mime)},
            )
        if resp.status_code >= 400:
            raise RuntimeError(f"media/upload HTTP {resp.status_code}: {resp.text[:200]}")
        data = resp.json()
        if data.get("errcode") not in (0, "0", None) or not data.get("media_id"):
            raise RuntimeError(f"media/upload 失败: {str(data)[:200]}")
        return str(data["media_id"])

    async def _send_file_to_session(self, session_id: str,
                                    binding: dict[str, Any], att: dict) -> None:
        """按会话类型给用户发文件：sessionWebhook → 单聊 → 群聊，逐级降级。"""
        media_id = await self.upload_media(att["local_path"], att.get("mime") or "")
        # sessionWebhook 不保证支持 file；使用机器人主动发送 API。
        conv_type = binding.get("conversation_type")
        name = att.get("orig_name") or Path(att["local_path"]).name
        suffix = Path(name).suffix.lstrip(".").lower() or "file"
        param = json.dumps({"mediaId": media_id, "fileName": name, "fileType": suffix}, ensure_ascii=False)
        if conv_type == "1":
            await self._robot_send("/v1.0/robot/oToMessages/batchSend", {
                "robotCode": config.DINGTALK_ROBOT_CODE,
                "userIds": [binding.get("staff_id")],
                "msgKey": "sampleFile", "msgParam": param,
            })
        elif conv_type == "2":
            await self._robot_send("/v1.0/robot/groupMessages/send", {
                "robotCode": config.DINGTALK_ROBOT_CODE,
                "openConversationId": binding.get("open_conversation_id"),
                "msgKey": "sampleFile", "msgParam": param,
            })
        else:
            raise RuntimeError(f"未知会话类型 {conv_type}，无法发文件")
        _log(f"附件发送请求已受理 session={session_id} {att.get('orig_name')}")

    async def send_file(self, session_id: str, path: str,
                        filename: str | None = None) -> dict:
        """调度员工具入口：把本机文件作为附件发给该会话的钉钉用户。

        复用现有媒体链路：upload_media（/media/upload → mediaId）→ file 类型消息
        （sessionWebhook → 单聊 → 群聊，逐级降级）。凭据全部来自现有钉钉配置。
        失败抛 RuntimeError，错误信息说明具体原因（未配置/未绑定/文件问题/API 报错）。
        """
        if not config.dingtalk_configured():
            raise RuntimeError(
                "钉钉未配置：需要在 .env / 设置页配置 DINGTALK_APP_KEY、"
                "DINGTALK_APP_SECRET、DINGTALK_ROBOT_CODE 后才能发文件")
        if not config.dingtalk_channel_enabled():
            raise RuntimeError(
                "钉钉通道已关闭（dingtalk.enabled=false），无法发送文件")
        p = Path(path).expanduser()
        if not p.is_file():
            raise RuntimeError(f"文件不存在：{p}")
        size = p.stat().st_size
        if size <= 0:
            raise RuntimeError(f"文件为空，钉钉拒绝发送：{p}")
        if size > 20 * 1024 * 1024:
            raise RuntimeError(f"文件超过钉钉媒体上传上限 20MB（{size} 字节）：{p}")
        binding = self._bindings.get(session_id)
        if not binding:
            raise RuntimeError(
                f"会话 {session_id} 没有钉钉绑定信息（用户可能来自 Web 页面或"
                "该会话从未在钉钉发过消息），无法确定发送目标；请告知用户文件路径："
                f"{p}")
        att = {"local_path": str(p.resolve()),
               "orig_name": filename or p.name,
               "mime": mimetypes.guess_type(p.name)[0] or "application/octet-stream"}
        try:
            await self._send_file_to_session(session_id, binding, att)
        except Exception as exc:
            _log(f"文件发送失败 session={session_id} {att['orig_name']}: {sanitize_media_error(exc)}")
            raise
        _log(f"文件发送请求已受理 session={session_id} {att['orig_name']}（{size} 字节）")
        return {"filename": att["orig_name"], "size": size, "path": str(p)}

    async def send_via_webhook(self, webhook: str, text: str) -> dict:
        """通过入站事件携带的 sessionWebhook 直接回复（无需额外凭据）。

        新版接口用 msgKey/msgParam；旧版会话 webhook 只认 msgtype/markdown，
        失败时降级重试一次。日志对 webhook URL 脱敏。
        """
        def _masked(u: str) -> str:
            return u.split("?")[0] + "?***"

        # 标题：LLM 一句话总结（失败/关闭降级 _title_of 截断，兜底「小满消息」）
        title, body = await summarize_title(text), text
        payloads = [
            # 新版：与机器人发送接口同构
            {"msgKey": "sampleMarkdown", "msgParam": json.dumps(
                {"title": title, "text": body}, ensure_ascii=False)},
            {"msgKey": "sampleText", "msgParam": json.dumps(
                {"content": text}, ensure_ascii=False)},
            # 旧版：msgtype 结构
            {"msgtype": "markdown", "markdown": {"title": title, "text": body}},
            {"msgtype": "text", "text": {"content": text}},
        ]
        last = ""
        for payload in payloads:
            resp = await self._http.post(webhook, json=payload)
            _log(f"webhook -> HTTP {resp.status_code} body={resp.text[:160]!r} "
                 f"url={_masked(webhook)}")
            if resp.status_code < 400:
                try:
                    data = resp.json()
                except ValueError:
                    data = {}
                if data.get("errcode") in (None, 0, "0"):
                    return data
            last = f"HTTP {resp.status_code}: {resp.text[:200]}"
        raise RuntimeError(f"sessionWebhook 回复失败: {last}")

    async def send_to_user(self, staff_id: str, text: str) -> dict:
        """单聊推文本/markdown（oToMessages）。"""
        if not staff_id:
            raise RuntimeError("缺少 staffId，无法单聊推送")
        if _looks_like_markdown(text):
            msg_key, msg_param = markdown_msg_param(await summarize_title(text), text)
        else:
            msg_key, msg_param = text_msg_param(text)
        # 注意：单聊批量发送接口是 oToMessages/batchSend（oToMessages/send 不存在，
        # 会返回 404 InvalidAction.NotFound）
        return await self._robot_send("/v1.0/robot/oToMessages/batchSend", {
            "robotCode": config.DINGTALK_ROBOT_CODE,
            "userIds": [staff_id],
            "msgKey": msg_key,
            "msgParam": msg_param,
        })

    async def send_to_group(self, open_conversation_id: str, text: str,
                            at_user_ids: list[str] | None = None,
                            sender_nick: str = "") -> dict:
        """群聊推文本/markdown（groupMessages），可选 @ 用户。"""
        if not open_conversation_id:
            raise RuntimeError("缺少 openConversationId，无法群聊推送")
        if _looks_like_markdown(text):
            body = text
            if at_user_ids and sender_nick:
                body = f"@{sender_nick} {text}"  # markdown 消息以 @昵称前缀提示归属
            msg_key, msg_param = markdown_msg_param(await summarize_title(text), body)
        elif at_user_ids:
            msg_key, msg_param = text_msg_param(text, at_user_ids)
        else:
            msg_key, msg_param = text_msg_param(text)
        return await self._robot_send("/v1.0/robot/groupMessages/send", {
            "robotCode": config.DINGTALK_ROBOT_CODE,
            "openConversationId": open_conversation_id,
            "msgKey": msg_key,
            "msgParam": msg_param,
        })

    # ---- 入站（可选）：HTTP 回调模式 ----

    async def handle_http_callback(self, body: dict[str, Any]) -> dict[str, Any]:
        """处理 /api/dingtalk/callback 的加密回调；返回待加密应答。"""
        if not config.dingtalk_callback_configured():
            return {"error": "钉钉 HTTP 回调模式未配置（DINGTALK_CALLBACK_TOKEN/AES_KEY）"}
        encrypt = body.get("encrypt") or ""
        signature = body.get("msg_signature") or ""
        timestamp = str(body.get("timeStamp") or "")
        expect = callback_signature(timestamp, config.DINGTALK_CALLBACK_TOKEN)
        if signature != expect:
            return {"error": "签名校验失败"}
        if not encrypt:
            return {"error": "缺少 encrypt 字段"}
        try:
            plain = callback_decrypt(encrypt)
            msg = json.loads(plain)
        except Exception as exc:  # noqa: BLE001
            return {"error": f"解密失败: {exc}"}
        # 检测注册校验回包（钉钉会先发注册消息验证加解密）
        if isinstance(msg, dict) and msg.get("EventType") == "check_url":
            return {"encrypt": callback_encrypt("success")}
        # 机器人消息：转换后走统一入站
        await self.ingest_message(msg, source="http-callback")
        return {"encrypt": callback_encrypt("success")}


def strip_at_prefix(text: str) -> str:
    """去掉钉钉 @机器人 的前缀（"@机器人 xx" / "@xxx　xx"）。"""
    t = text.lstrip()
    if t.startswith("@"):
        parts = t.split(None, 1)
        t = parts[1] if len(parts) > 1 else ""
    return t.strip()


# ---------- 模块级单例（server lifespan / 独立进程共用） ----------

_channel: DingTalkChannel | None = None


def get_channel() -> DingTalkChannel:
    global _channel
    if _channel is None:
        _channel = DingTalkChannel()
    return _channel


async def send_file_to_session(session_id: str, path: str,
                               filename: str | None = None) -> dict:
    """给某会话绑定的钉钉用户发送本地文件（调度员 send_file 工具入口）。

    失败抛 RuntimeError，错误信息说明具体原因（未配置/通道关闭/未绑定/文件问题）。
    """
    return await get_channel().send_file(session_id, path, filename)


async def start() -> None:
    await get_channel().start()


async def stop() -> None:
    global _channel
    if _channel is not None:
        await _channel.stop()
        _channel = None


def status() -> dict[str, Any]:
    if _channel is None:
        return {"enabled": False, "configured": config.dingtalk_configured(),
                "callback_configured": config.dingtalk_callback_configured(),
                "connected": False, "robot_code": config.DINGTALK_ROBOT_CODE or None,
                "sessions": [], "last_error": None}
    return _channel.status()


async def handle_http_callback(body: dict[str, Any]) -> dict[str, Any]:
    return await get_channel().handle_http_callback(body)
