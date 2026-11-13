# -*- coding: utf-8 -*-
"""微信 ilink / ClawBot 协议直连（Python 实现）—— 不需要 openclaw 宿主、不需要 Node。

来源与依据
----------
`@tencent-weixin/openclaw-weixin@2.4.10`（Tencent，MIT）的协议层源码：
  - DEFAULT_BASE_URL      = https://ilinkai.weixin.qq.com
  - CDN_BASE_URL          = https://novac2c.cdn.weixin.qq.com/c2c
  - ilink_appid           = "bot"；DEFAULT_ILINK_BOT_TYPE = "3"
  - 接口：ilink/bot/get_bot_qrcode(POST) / get_qrcode_status(GET 长轮询) /
          getupdates(POST 长轮询) / sendmessage(POST) / getuploadurl /
          getconfig / sendtyping / msg/notifystart|notifystop
  - 鉴权：AuthorizationType: ilink_bot_token，Authorization: Bearer <bot_token>
  - 每个请求带 base_info{channel_version, bot_agent}；getUpdates 用
    get_updates_buf 游标续传；每条入站消息带 context_token，出站必须原样回传
  - 图片/文件等媒体在 CDN 上是 AES-128-ECB(PKCS7) 加密，密钥来自
    image_item.aeskey(hex) 或 media.aes_key(base64)，下载后解密落盘
  - errcode/ret == -14 表示 bot_token 失效，需暂停并重新扫码

本模块只实现「微信侧收发」，不含 openclaw 的账号/渠道路由/插件胶水。
入站消息经 IlinkTransport 归一化后交给 app.wechat.WechatChannel.ingest_message
→ task_queue.create_task（调度员既有事件/任务入口）；出站由 WechatChannel 的
增量轮询调 IlinkTransport.send_text 发回微信。

许可证：协议逻辑参照 MIT 许可的上述插件实现，版权声明保留于本文件头。
        Tencent 2026, MIT.
"""
import asyncio
import base64
import hashlib
import json
import mimetypes
import os
import random
import re
import time
import uuid
from pathlib import Path
from typing import Any, Callable, Awaitable

import httpx
from cryptography.hazmat.primitives import padding as _sym_padding
from cryptography.hazmat.primitives.ciphers import Cipher, algorithms, modes

from . import config, io_layers
from .wechat import WechatTransport


# ---------- 协议常量（与官方插件源码一致） ----------

MESSAGE_TYPE_USER = 1
MESSAGE_TYPE_BOT = 2
MESSAGE_STATE_FINISH = 2
ITEM_TEXT = 1
ITEM_IMAGE = 2
ITEM_VOICE = 3
ITEM_FILE = 4
ITEM_VIDEO = 5
STALE_TOKEN_ERRCODE = -14
# sendmessage ret=-2（errmsg=prepare failed）：context_token 缺失/配额耗尽/超出
# 会话窗口 —— 平台侧拒收，不是连接或凭证问题，重连无效。应停止立即重试，退避
# 等待下一条入站消息签发新 context_token（见 wechat.py 出站退避逻辑）。
QUOTA_ERRCODE = -2

_MAGIC_MIME = [
    (b"\x89PNG\r\n\x1a\n", "image/png", ".png"),
    (b"\xff\xd8\xff", "image/jpeg", ".jpg"),
    (b"GIF87a", "image/gif", ".gif"),
    (b"GIF89a", "image/gif", ".gif"),
    (b"RIFF", "image/webp", ".webp"),   # RIFF....WEBP，粗判即可
    (b"%PDF", "application/pdf", ".pdf"),
]


def client_version(version: str) -> int:
    """iLink-App-ClientVersion: uint32 = major<<16 | minor<<8 | patch。"""
    parts = (version.split("-")[0].split(".") + ["0", "0", "0"])[:3]
    try:
        major, minor, patch = (int(p) & 0xFF for p in parts)
    except ValueError:
        return 0
    return (major << 16) | (minor << 8) | patch


def base_info(version: str | None = None, bot_agent: str | None = None) -> dict:
    """每个 CGI 请求都带的 base_info（协议层身份声明，仅用于观测/日志）。"""
    return {
        "channel_version": version or config.WECHAT_ILINK_APP_VERSION,
        "bot_agent": bot_agent or config.WECHAT_ILINK_BOT_AGENT or "OpenClaw",
    }


def _wechat_uin() -> str:
    """X-WECHAT-UIN：随机 uint32 的十进制字符串再 base64。"""
    return base64.b64encode(str(random.getrandbits(32)).encode()).decode()


def _aes_ecb_decrypt(data: bytes, key: bytes) -> bytes:
    """CDN 媒体 AES-128-ECB + PKCS7 解密（对应插件 cdn/aes-ecb.ts）。"""
    if len(key) != 16:
        raise ValueError(f"AES key 必须是 16 字节，实际 {len(key)}")
    dec = Cipher(algorithms.AES(key), modes.ECB()).decryptor()
    raw = dec.update(data) + dec.finalize()
    unpad = _sym_padding.PKCS7(128).unpadder()
    return unpad.update(raw) + unpad.finalize()


def _aes_ecb_encrypt(data: bytes, key: bytes) -> bytes:
    """CDN 媒体 AES-128-ECB + PKCS7 加密（出站上传用，对应插件 encryptAesEcb）。"""
    if len(key) != 16:
        raise ValueError(f"AES key 必须是 16 字节，实际 {len(key)}")
    padder = _sym_padding.PKCS7(128).padder()
    padded = padder.update(data) + padder.finalize()
    enc = Cipher(algorithms.AES(key), modes.ECB()).encryptor()
    return enc.update(padded) + enc.finalize()


def _pkcs7_padded_size(plaintext_size: int) -> int:
    """AES-128-ECB PKCS7 密文长度（对应插件 aesEcbPaddedSize）。"""
    return ((plaintext_size + 1) + 15) // 16 * 16


def parse_aes_key(item: dict) -> bytes | None:
    """从 image_item.aeskey(hex) 或 media.aes_key(base64/hex-in-base64) 取 16 字节密钥。"""
    hex_key = item.get("aeskey")
    if isinstance(hex_key, str) and hex_key:
        try:
            key = bytes.fromhex(hex_key)
            if len(key) == 16:
                return key
        except ValueError:
            pass
    media = item.get("media") or {}
    b64 = media.get("aes_key")
    if isinstance(b64, str) and b64:
        try:
            decoded = base64.b64decode(b64)
            if len(decoded) == 16:
                return decoded
            # 插件兼容形态：base64 里装的是 32 字符 hex 字符串
            if len(decoded) == 32:
                try:
                    return bytes.fromhex(decoded.decode("ascii"))
                except (ValueError, UnicodeDecodeError):
                    pass
        except Exception:  # noqa: BLE001  非法 base64 视为无密钥
            pass
    return None


def cdn_url(media: dict, cdn_base_url: str) -> str:
    """优先用服务端下发的 full_url，否则按 encrypt_query_param 拼接。"""
    full = media.get("full_url")
    if isinstance(full, str) and full.startswith(("http://", "https://")):
        return full
    param = media.get("encrypt_query_param") or ""
    from urllib.parse import quote
    return f"{cdn_base_url.rstrip('/')}/download?encrypted_query_param={quote(param, safe='')}"


def guess_mime(data: bytes, fallback: str = "application/octet-stream") -> tuple[str, str]:
    for magic, mime, ext in _MAGIC_MIME:
        if data.startswith(magic):
            return mime, ext
    return fallback, ""


class IlinkApiError(RuntimeError):
    """ilink 接口返回非 0 的 ret/errcode，或 HTTP 层失败。

    ret：协议错误码（可解析时携带，例如 sendmessage ret=-2 → ret=-2；
    HTTP 层/解析类失败为 None）。通道层用 wechat_ilink.quota_exhausted(exc)
    识别「配额耗尽」以决定退避暂停，而不是盲目重试。
    """

    def __init__(self, msg: str, ret: int | None = None):
        super().__init__(msg)
        self.ret = ret


def quota_exhausted(exc: BaseException) -> bool:
    """异常是否为 sendmessage ret=-2（context_token 配额耗尽/上下文不可用）。

    优先读 IlinkApiError.ret；兼容只有消息文本的形态（正则解析 ret=-2）。
    """
    ret = getattr(exc, "ret", None)
    if isinstance(ret, bool):
        return False
    if isinstance(ret, int):
        return ret == QUOTA_ERRCODE
    m = re.search(r"ret=(-?\d+)", str(exc))
    return bool(m) and int(m.group(1)) == QUOTA_ERRCODE


class IlinkClient:
    """微信 ilink HTTP 协议客户端（可注入 http，便于离线模拟测试）。

    只做协议收发，不持有状态；token / 游标由 IlinkTransport 持久化。
    """

    def __init__(self, http: Any | None = None, *, token: str = "",
                 base_url: str | None = None, cdn_base_url: str | None = None,
                 app_id: str | None = None, app_version: str | None = None,
                 bot_agent: str | None = None):
        self._http = http or httpx.AsyncClient(
            timeout=httpx.Timeout(45.0), trust_env=False)
        self._owns_http = http is None
        self.token = token
        self.base_url = (base_url or config.WECHAT_ILINK_BASE_URL).rstrip("/")
        self.cdn_base_url = (cdn_base_url or config.WECHAT_ILINK_CDN_BASE_URL).rstrip("/")
        self.app_id = app_id or config.WECHAT_ILINK_APP_ID
        self.app_version = app_version or config.WECHAT_ILINK_APP_VERSION
        self.bot_agent = bot_agent or config.WECHAT_ILINK_BOT_AGENT

    # ---- 请求头 / 底层请求 ----

    def _common_headers(self) -> dict:
        return {
            "iLink-App-Id": self.app_id,
            "iLink-App-ClientVersion": str(client_version(self.app_version)),
        }

    def _post_headers(self, token: str | None = None) -> dict:
        headers = {
            "Content-Type": "application/json",
            "AuthorizationType": "ilink_bot_token",
            "X-WECHAT-UIN": _wechat_uin(),
            **self._common_headers(),
        }
        tok = token if token is not None else self.token
        if tok and tok.strip():
            headers["Authorization"] = f"Bearer {tok.strip()}"
        return headers

    def _url(self, endpoint: str) -> str:
        return f"{self.base_url}/{endpoint.lstrip('/')}"

    async def _post(self, endpoint: str, body: dict, *, token: str | None = None,
                    timeout_s: float | None = None) -> dict:
        resp = await self._http.post(
            self._url(endpoint), json=body, headers=self._post_headers(token),
            timeout=timeout_s)
        if getattr(resp, "status_code", 200) >= 400:
            raise IlinkApiError(f"POST {endpoint} HTTP {resp.status_code}: "
                                f"{getattr(resp, 'text', '')[:200]}")
        try:
            return resp.json()
        except Exception as exc:  # noqa: BLE001
            raise IlinkApiError(f"POST {endpoint} 返回非 JSON: {exc}") from exc

    async def _get(self, endpoint: str, *, timeout_s: float | None = None) -> dict:
        resp = await self._http.get(
            self._url(endpoint), headers=self._common_headers(), timeout=timeout_s)
        if getattr(resp, "status_code", 200) >= 400:
            raise IlinkApiError(f"GET {endpoint} HTTP {resp.status_code}: "
                                f"{getattr(resp, 'text', '')[:200]}")
        try:
            return resp.json()
        except Exception as exc:  # noqa: BLE001
            raise IlinkApiError(f"GET {endpoint} 返回非 JSON: {exc}") from exc

    # ---- 扫码登录 ----

    async def fetch_qr_code(self, bot_type: str | None = None,
                            local_token_list: list[str] | None = None) -> dict:
        """POST ilink/bot/get_bot_qrcode → {qrcode, qrcode_img_content}。"""
        bt = bot_type or config.WECHAT_ILINK_BOT_TYPE
        return await self._post(
            f"ilink/bot/get_bot_qrcode?bot_type={bt}",
            {"local_token_list": local_token_list or []}, token="",
            timeout_s=config.WECHAT_ILINK_API_TIMEOUT_MS / 1000)

    async def poll_qr_status(self, qrcode: str, *, verify_code: str = "",
                             base_url: str | None = None) -> dict:
        """GET ilink/bot/get_qrcode_status（长轮询）→ 登录状态机。"""
        from urllib.parse import quote
        endpoint = f"ilink/bot/get_qrcode_status?qrcode={quote(qrcode, safe='')}"
        if verify_code:
            endpoint += f"&verify_code={quote(verify_code, safe='')}"
        url = (base_url or self.base_url).rstrip("/") + "/" + endpoint
        resp = await self._http.get(
            url, headers=self._common_headers(),
            timeout=config.WECHAT_ILINK_QR_TIMEOUT_MS / 1000 + 5)
        if getattr(resp, "status_code", 200) >= 400:
            raise IlinkApiError(f"get_qrcode_status HTTP {resp.status_code}")
        try:
            return resp.json()
        except Exception:  # noqa: BLE001  网络/网关超时按 wait 处理
            return {"status": "wait"}

    # ---- 消息收发 ----

    async def get_updates(self, buf: str = "", *, timeout_ms: int | None = None) -> dict:
        """POST ilink/bot/getupdates（长轮询）→ {msgs, get_updates_buf, ...}。"""
        body = {"get_updates_buf": buf or "", "base_info": base_info(
            self.app_version, self.bot_agent)}
        return await self._post(
            "ilink/bot/getupdates", body,
            timeout_s=(timeout_ms or config.WECHAT_ILINK_LONG_POLL_MS) / 1000 + 5)

    async def send_message(self, to: str, text: str, context_token: str = "",
                           *, client_id: str | None = None) -> dict:
        """POST ilink/bot/sendmessage；context_token 必须原样回传入站消息的值。"""
        text_item = {"type": ITEM_TEXT, "text_item": {"text": text}}
        return await self.send_media_item(to, text_item, context_token,
                                          client_id=client_id)

    async def send_media_item(self, to: str, item: dict, context_token: str = "",
                              *, client_id: str | None = None) -> dict:
        """发送单个结构化消息项（text/image/file/video，item_list 只放一项）。"""
        body = {
            "msg": {
                "from_user_id": "",
                "to_user_id": to,
                "client_id": client_id or f"agent-hub-{uuid.uuid4().hex}",
                "message_type": MESSAGE_TYPE_BOT,
                "message_state": MESSAGE_STATE_FINISH,
                "item_list": [item],
                "context_token": context_token or None,
            },
            "base_info": base_info(self.app_version, self.bot_agent),
        }
        resp = await self._post(
            "ilink/bot/sendmessage", body,
            timeout_s=config.WECHAT_ILINK_API_TIMEOUT_MS / 1000)
        ret = resp.get("ret")
        if ret not in (None, 0):
            try:
                ret_code: int | None = int(ret)
            except (TypeError, ValueError):
                ret_code = None
            raise IlinkApiError(f"sendmessage ret={ret} errmsg={resp.get('errmsg')}",
                                ret=ret_code)
        return resp

    async def get_upload_url(self, *, filekey: str, media_type: int,
                             to_user_id: str, rawsize: int, rawfilemd5: str,
                             filesize: int, aeskey_hex: str) -> dict:
        """POST ilink/bot/getuploadurl → CDN 预签名上传地址。

        媒体类型（与官方插件 UploadMediaType 一致）：1=image 2=video 3=file 4=voice。
        返回 {upload_full_url | upload_param, ...}；二选一拼 CDN 上传地址。
        """
        body = {
            "filekey": filekey,
            "media_type": media_type,
            "to_user_id": to_user_id,
            "rawsize": rawsize,
            "rawfilemd5": rawfilemd5,
            "filesize": filesize,
            "no_need_thumb": True,
            "aeskey": aeskey_hex,
            "base_info": base_info(self.app_version, self.bot_agent),
        }
        return await self._post(
            "ilink/bot/getuploadurl", body,
            timeout_s=config.WECHAT_ILINK_API_TIMEOUT_MS / 1000)

    async def notify(self, start: bool = True) -> None:
        """best-effort：通知服务端通道启动/停止（官方 monitor 会调）。"""
        try:
            await self._post(
                f"ilink/bot/msg/notify{'start' if start else 'stop'}",
                {"base_info": base_info(self.app_version, self.bot_agent)},
                timeout_s=config.WECHAT_ILINK_API_TIMEOUT_MS / 1000)
        except Exception:  # noqa: BLE001  通知失败不影响收发
            pass

    # ---- 媒体（CDN 下载 + AES-128-ECB 解密） ----

    async def download_media(self, item: dict, kind: int) -> tuple[bytes, str, str]:
        """返回 (明文字节, 建议文件名, mime)。失败抛 IlinkApiError。"""
        media = item.get("media") or {}
        key = parse_aes_key(item)
        if not key:
            raise IlinkApiError("媒体缺少可用的 AES 密钥（aeskey / media.aes_key）")
        url = cdn_url(media, self.cdn_base_url)
        resp = await self._http.get(url, timeout=config.WECHAT_ILINK_API_TIMEOUT_MS / 1000)
        if getattr(resp, "status_code", 200) >= 400:
            raise IlinkApiError(f"CDN 下载 HTTP {resp.status_code}")
        encrypted = resp.content
        try:
            plain = _aes_ecb_decrypt(encrypted, key)
        except Exception as exc:  # noqa: BLE001
            # 有些媒体未加密（encrypt_type=0 只加密 fileid），按明文回落
            plain = encrypted
            _ = exc
        mime, ext = guess_mime(plain)
        if kind == ITEM_FILE:
            name = (item.get("file_name") or f"wechat_file{ext or '.bin'}")
            mime = mimetypes.guess_type(name)[0] or mime
        elif kind == ITEM_VOICE:
            name = f"wechat_voice_{int(time.time()*1000)}.silk"
            mime = "audio/silk"
        elif kind == ITEM_VIDEO:
            name = f"wechat_video_{int(time.time()*1000)}.mp4"
            mime = "video/mp4"
        else:
            name = f"wechat_image_{int(time.time()*1000)}{ext or '.jpg'}"
        return plain, name, mime

    async def aclose(self) -> None:
        if self._owns_http and self._http:
            await self._http.aclose()
            self._http = None


# ---------- 入站消息归一化 ----------

def normalize_message(msg: dict) -> dict:
    """getUpdates 的 WeixinMessage → app.wechat.parse_wechat_payload 契约的 payload。"""
    items = msg.get("item_list") or []
    texts: list[str] = []
    media_items: list[dict] = []
    for item in items:
        if not isinstance(item, dict):
            continue
        itype = item.get("type")
        if itype == ITEM_TEXT:
            t = (item.get("text_item") or {}).get("text")
            if t:
                texts.append(str(t))
        elif itype == ITEM_VOICE:
            t = (item.get("voice_item") or {}).get("text")
            texts.append(str(t) if t else "[微信语音消息（未转写）]")
        elif itype in (ITEM_IMAGE, ITEM_FILE, ITEM_VIDEO):
            sub = {ITEM_IMAGE: "image_item", ITEM_FILE: "file_item",
                   ITEM_VIDEO: "video_item"}[itype]
            detail = item.get(sub) or {}
            media_items.append({"item": detail, "kind": itype,
                                "type": {ITEM_IMAGE: "image", ITEM_FILE: "file",
                                         ITEM_VIDEO: "video"}[itype]})
        else:
            continue
    from_user = str(msg.get("from_user_id") or "")
    msg_id = (str(msg.get("message_id") or "")
              or next((str(i.get("msg_id")) for i in items
                       if isinstance(i, dict) and i.get("msg_id")), ""))
    return {
        "msg_id": msg_id or f"ilink-{uuid.uuid4().hex}",
        "from": from_user,
        "to": str(msg.get("to_user_id") or ""),
        "msg_type": "image" if any(m["kind"] == ITEM_IMAGE for m in media_items) else "text",
        "content": "".join(texts),
        "media": media_items,          # IlinkTransport 会在投递前替换成 local_path 形态
        "context_token": str(msg.get("context_token") or ""),
        "timestamp": msg.get("create_time_ms"),
        # 小满的设计：所有渠道共享同一会话，不再按 from_user_id 分 session。
        # 发送者身份保留在 from 字段（回复目标 / context_token 仍按它路由）。
        "session_id": config.SHARED_SESSION_ID,
    }


# ---------- 接入层 transport ----------

class IlinkTransport(WechatTransport):
    """把官方 ilink 协议接进现有 WechatChannel（入站 → 任务队列，出站 → sendmessage）。

    生命周期：start() 时若无 bot_token 则生成二维码并后台轮询扫码状态；
    confirmed 后把 token 落盘（0600）并启动 getUpdates 长轮询；收到消息调
    on_message（即 WechatChannel.ingest_message）。全程不需要 openclaw 宿主。
    """

    name = "ilink"

    def __init__(self, client: IlinkClient | None = None) -> None:
        self.client = client or IlinkClient()
        self._state_dir = Path(config.WECHAT_ILINK_STATE_DIR)
        self._account_path = self._state_dir / "account.json"
        self._sync_path = self._state_dir / "sync.json"
        self._qr_path = self._state_dir / "qrcode.json"
        self._on_message: Callable[[dict], Awaitable[None]] | None = None
        self._context_tokens: dict[str, str] = {}
        self._tasks: list[asyncio.Task] = []
        self._stop = asyncio.Event()
        self._qrcode = ""
        self.qr_url = ""
        self.login_status = "idle"      # idle/waiting/scanned/connected/expired/error
        self.connected = False
        self.last_error = ""
        self.account: dict = {}
        self._login_retry_at = 0.0
        self._login_retry_count = 0

    # ---- 状态持久化 ----

    @staticmethod
    def _read_json(path: Path) -> dict:
        try:
            return json.loads(path.read_text(encoding="utf-8"))
        except Exception:  # noqa: BLE001
            return {}

    def _write_secret(self, path: Path, data: dict) -> None:
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(json.dumps(data, ensure_ascii=False, indent=2), encoding="utf-8")
        try:
            os.chmod(path, 0o600)
        except OSError:
            pass

    def _load_account(self) -> None:
        acc = self._read_json(self._account_path)
        token = str(acc.get("bot_token") or "")
        if token:
            self.account = acc
            self.client.token = token
            if acc.get("base_url"):
                self.client.base_url = str(acc["base_url"]).rstrip("/")

    def _save_account(self, data: dict) -> None:
        self._write_secret(self._account_path, data)
        self.account = data

    def _load_sync(self) -> str:
        return str(self._read_json(self._sync_path).get("get_updates_buf") or "")

    def _save_sync(self, buf: str) -> None:
        if not buf:
            return
        self._state_dir.mkdir(parents=True, exist_ok=True)
        self._sync_path.write_text(json.dumps({"get_updates_buf": buf}), encoding="utf-8")

    # ---- WechatTransport 接口 ----

    def available(self) -> tuple[bool, str]:
        # 协议直连无需宿主；缺 token 时会自动进入扫码流程，不算"不可用"
        return True, ""

    async def start(self, on_message: Callable[[dict], Awaitable[None]] | None = None) -> None:
        self._on_message = on_message
        self._stop.clear()
        self._load_account()
        if self.client.token:
            self.login_status = "connecting"
            self.connected = False
            if not any(t.get_name() == "ilink-poll" and not t.done() for t in self._tasks):
                self._tasks.append(asyncio.create_task(self._poll_loop(), name="ilink-poll"))
            await self.client.notify(start=True)
        else:
            await self._start_login()

    async def stop(self) -> None:
        self._stop.set()
        for t in self._tasks:
            t.cancel()
        if self._tasks:
            await asyncio.gather(*self._tasks, return_exceptions=True)
        self._tasks.clear()
        if self.client.token:
            await self.client.notify(start=False)
        await self.client.aclose()
        self.connected = False

    async def ensure_connected(self) -> bool:
        """恢复意外结束的长轮询；登录失效必须重新扫码。"""
        if self._stop.is_set():
            return False
        if not self.client.token or self.login_status == "expired":
            # 没有有效凭证时可重试获取二维码，但登录仍需用户扫码。
            now = asyncio.get_running_loop().time()
            active_login = any(t.get_name() == "ilink-login" and not t.done() for t in self._tasks)
            if not active_login and now >= self._login_retry_at:
                print("[wechat] channel=wechat 尝试恢复登录二维码", flush=True)
                if self.client.token and self.login_status == "expired":
                    await self.refresh_qr()
                else:
                    await self._start_login()
                if self.login_status == "waiting":
                    self._login_retry_count = 0
                else:
                    delay = (1, 2, 5, 10, 30, 60)[min(self._login_retry_count, 5)]
                    self._login_retry_count += 1
                    self._login_retry_at = now + delay
                    print(f"[wechat] channel=wechat 登录恢复失败，{delay}s 后重试", flush=True)
            return False
        if not any(t.get_name() == "ilink-poll" and not t.done() for t in self._tasks):
            print("[wechat] channel=wechat 长轮询已停止，尝试重连", flush=True)
            self.connected = False
            self._tasks.append(asyncio.create_task(self._poll_loop(), name="ilink-poll"))
        return self.connected

    def mark_disconnected(self) -> None:
        if self.connected:
            print("[wechat] channel=wechat 发送失败，等待长轮询恢复连接", flush=True)
        self.connected = False

    def on_inbound(self, payload: dict) -> None:
        """记录 from_user_id → context_token，供出站 send_text 回传。"""
        to = str(payload.get("from") or "")
        token = str(payload.get("context_token") or "")
        if to and token:
            self._context_tokens[to] = token

    async def send_text(self, to: str, text: str) -> None:
        if not self.client.token:
            raise IlinkApiError("尚未扫码登录（无 bot_token），无法发送")
        await self.client.send_message(to=to, text=text,
                                       context_token=self._context_tokens.get(to, ""))

    async def send_image(self, to: str, path: str, filename: str = "") -> None:
        await self.send_file(to, path, filename)

    async def send_file(self, to: str, path: str, filename: str = "",
                        mime: str = "") -> None:
        """出站附件直发微信：getuploadurl → CDN AES-ECB 加密上传 → sendmessage。

        协议与官方插件 @tencent-weixin/openclaw-weixin 的
        cdn/upload.ts + messaging/send-media.ts 一致：
        - getuploadurl 携带明文大小/MD5/PKCS7 密文大小/随机 filekey/aeskey(hex)；
        - CDN POST 密文（Content-Type: application/octet-stream），成功响应头
          x-encrypted-param 即下载参数 encrypt_query_param；
        - image → image_item{media, mid_size=密文长度}；
          file → file_item{media, file_name, len=明文长度}；
          video → video_item{media, video_size=密文长度}；
          media.aes_key = 原始 16 字节密钥的 base64，encrypt_type=1。
        服务器 5xx/网络错误重试最多 3 次，4xx 立即失败。
        """
        if not self.client.token:
            raise IlinkApiError("尚未扫码登录（无 bot_token），无法发送")
        p = Path(path)
        plaintext = p.read_bytes()
        rawsize = len(plaintext)
        if rawsize <= 0:
            raise IlinkApiError(f"文件为空，无法发送：{p}")
        mime = (mime or mimetypes.guess_type(p.name)[0]
                or "application/octet-stream")
        if mime.startswith("image/"):
            media_type = 1
        elif mime.startswith("video/"):
            media_type = 2
        else:
            media_type = 3
        filekey = os.urandom(16).hex()
        aeskey = os.urandom(16)
        rawfilemd5 = hashlib.md5(plaintext).hexdigest()
        resp = await self.client.get_upload_url(
            filekey=filekey, media_type=media_type, to_user_id=to,
            rawsize=rawsize, rawfilemd5=rawfilemd5,
            filesize=_pkcs7_padded_size(rawsize), aeskey_hex=aeskey.hex())
        upload_full_url = str(resp.get("upload_full_url") or "").strip()
        upload_param = str(resp.get("upload_param") or "").strip()
        if not upload_full_url and not upload_param:
            raise IlinkApiError(
                f"getuploadurl 未返回上传地址（响应: {str(resp)[:200]}）")
        if upload_full_url:
            cdn_upload_url = upload_full_url
        else:
            from urllib.parse import quote
            cdn_upload_url = (
                f"{self.client.cdn_base_url}/upload"
                f"?encrypted_query_param={quote(upload_param, safe='')}"
                f"&filekey={quote(filekey, safe='')}")
        ciphertext = _aes_ecb_encrypt(plaintext, aeskey)
        download_param = await self._upload_to_cdn(cdn_upload_url, ciphertext)
        media = {"encrypt_query_param": download_param,
                 "aes_key": base64.b64encode(aeskey).decode("ascii"),
                 "encrypt_type": 1}
        if media_type == 1:
            item = {"type": ITEM_IMAGE,
                    "image_item": {"media": media, "mid_size": len(ciphertext)}}
        elif media_type == 2:
            item = {"type": ITEM_VIDEO,
                    "video_item": {"media": media, "video_size": len(ciphertext)}}
        else:
            item = {"type": ITEM_FILE,
                    "file_item": {"media": media,
                                  "file_name": filename or p.name,
                                  "len": str(rawsize)}}
        await self.client.send_media_item(
            to=to, item=item, context_token=self._context_tokens.get(to, ""))

    async def _upload_to_cdn(self, url: str, ciphertext: bytes,
                             max_attempts: int = 3) -> str:
        """POST 密文到微信 CDN，返回响应头 x-encrypted-param（下载参数）。

        4xx 客户端错误立即失败；5xx/网络错误重试至 max_attempts 次。
        """
        last_exc: Exception | None = None
        for attempt in range(1, max_attempts + 1):
            try:
                r = await self.client._http.post(
                    url, content=ciphertext,
                    headers={"Content-Type": "application/octet-stream"},
                    timeout=config.WECHAT_ILINK_API_TIMEOUT_MS / 1000 + 10)
                status = getattr(r, "status_code", 200)
                err_hint = ""
                try:
                    err_hint = r.headers.get("x-error-message") or ""
                except Exception:  # noqa: BLE001
                    pass
                if 400 <= status < 500:
                    raise IlinkApiError(
                        f"CDN 上传客户端错误 {status}: {err_hint or '（无详细信息）'}")
                if status != 200:
                    raise IlinkApiError(f"CDN 上传服务端错误 {status}: {err_hint}")
                download_param = r.headers.get("x-encrypted-param")
                if not download_param:
                    raise IlinkApiError("CDN 上传响应缺少 x-encrypted-param 头")
                return download_param
            except IlinkApiError as exc:
                if "客户端错误" in str(exc):
                    raise  # 4xx 不重试
                last_exc = exc
                if attempt < max_attempts:
                    await asyncio.sleep(min(2 ** (attempt - 1), 5))
        raise last_exc or IlinkApiError("CDN 上传失败（未知原因）")

    def extra_status(self) -> dict:
        return {
            "qr_url": self.qr_url or None,
            "login_status": self.login_status,
            "ilink_connected": self.connected,
            "bot_id": self.account.get("bot_id") or None,
            "state_dir": str(self._state_dir),
            # 是否已有可用的出站 context_token（收到过入站/恢复过绑定）
            "context_token_ready": bool(self._context_tokens),
            "note": self.last_error or None,
        }

    # ---- 扫码登录 ----

    async def _start_login(self) -> None:
        try:
            r = await self.client.fetch_qr_code()
        except Exception as exc:  # noqa: BLE001
            self.login_status = "error"
            self.last_error = f"获取二维码失败: {exc}"
            return
        self._qrcode = str(r.get("qrcode") or "")
        self.qr_url = str(r.get("qrcode_img_content") or "")
        self.login_status = "waiting"
        self._write_secret(self._qr_path, {
            "qrcode": self._qrcode, "qrcode_img_content": self.qr_url,
            "started_at": time.time(),
        })
        self._tasks.append(asyncio.create_task(self._wait_login_loop(), name="ilink-login"))

    async def _wait_login_loop(self) -> None:
        deadline = time.time() + max(config.WECHAT_ILINK_LOGIN_TTL_S, 60)
        poll_base = self.client.base_url
        while not self._stop.is_set() and time.time() < deadline:
            try:
                r = await self.client.poll_qr_status(self._qrcode, base_url=poll_base)
            except asyncio.CancelledError:
                raise
            except Exception as exc:  # noqa: BLE001  网络错误按 wait 继续
                self.last_error = f"扫码状态轮询异常: {exc}"
                await asyncio.sleep(2)
                continue
            status = r.get("status") or "wait"
            if status == "scaned":
                self.login_status = "scanned"
            elif status == "scaned_but_redirect":
                host = r.get("redirect_host")
                if host:
                    poll_base = f"https://{host}"
            elif status == "confirmed":
                token = str(r.get("bot_token") or "")
                bot_id = str(r.get("ilink_bot_id") or "")
                if not token:
                    self.login_status = "error"
                    self.last_error = "登录已确认但服务器未返回 bot_token"
                    return
                base_url = str(r.get("baseurl") or self.client.base_url)
                self._save_account({
                    "bot_token": token, "bot_id": bot_id, "base_url": base_url,
                    "user_id": r.get("ilink_user_id") or "",
                    "connected_at": time.time(),
                })
                self.client.token = token
                self.client.base_url = base_url.rstrip("/")
                self.login_status = "connected"
                self.connected = True
                self.qr_url = ""
                self._tasks.append(asyncio.create_task(self._poll_loop(), name="ilink-poll"))
                await self.client.notify(start=True)
                return
            elif status == "expired":
                self.login_status = "expired"
                # 重新生成二维码（插件行为）
                try:
                    nr = await self.client.fetch_qr_code()
                    self._qrcode = str(nr.get("qrcode") or "")
                    self.qr_url = str(nr.get("qrcode_img_content") or "")
                    self.login_status = "waiting"
                    deadline = time.time() + max(config.WECHAT_ILINK_LOGIN_TTL_S, 60)
                except Exception as exc:  # noqa: BLE001
                    self.last_error = f"刷新二维码失败: {exc}"
            elif status in ("need_verifycode", "verify_code_blocked", "binded_redirect"):
                self.last_error = f"扫码状态 {status}：{r.get('message') or '需人工处理'}"
                self.login_status = "error"
            await asyncio.sleep(1)
        if self.login_status not in ("connected", "error"):
            self.login_status = "expired"
            self.last_error = "二维码已过期，请调用刷新接口重新生成"

    async def refresh_qr(self) -> dict:
        """手动刷新二维码（管理页/接口调用）。"""
        for t in list(self._tasks):
            if t.get_name() == "ilink-login":
                t.cancel()
        self._tasks = [t for t in self._tasks if t.get_name() != "ilink-login"]
        if self.client.token and self.login_status != "expired":
            return {"ok": False, "message": "已登录，无需二维码"}
        if self.login_status == "expired":
            # 失效凭证不可用于发送；停止旧轮询，等待用户重新扫码。
            for task in list(self._tasks):
                if task.get_name() == "ilink-poll":
                    task.cancel()
            self._tasks = [task for task in self._tasks if task.get_name() != "ilink-poll"]
            self.client.token = ""
            self.connected = False
        await self._start_login()
        return {"ok": True, "qr_url": self.qr_url, "status": self.login_status}

    # ---- getUpdates 长轮询 ----

    async def _poll_loop(self) -> None:
        buf = self._load_sync()
        failures = 0
        while not self._stop.is_set():
            # 让出一次事件循环：真实长轮询会阻塞数十秒，但若服务端异常地
            # 立即返回空响应，本循环会 tight-loop 打满 CPU 并饿死 stop()/其它协程。
            await asyncio.sleep(0)
            try:
                resp = await self.client.get_updates(buf)
                code = resp.get("errcode")
                ret = resp.get("ret")
                if code not in (None, 0) or ret not in (None, 0):
                    if code == STALE_TOKEN_ERRCODE or ret == STALE_TOKEN_ERRCODE:
                        self.last_error = "bot_token 已失效（-14），需重新扫码"
                        self.login_status = "expired"
                        self.connected = False
                        print("[wechat] channel=wechat 登录已失效，需要重新扫码", flush=True)
                        await asyncio.sleep(config.WECHAT_ILINK_STALE_PAUSE_S)
                    else:
                        failures += 1
                        self.last_error = (f"getUpdates 失败 ret={ret} errcode={code} "
                                           f"errmsg={resp.get('errmsg')}")
                        self.mark_disconnected()
                        delay = (1, 2, 5, 10, 30, 60)[min(failures - 1, 5)]
                        print(f"[wechat] channel=wechat 长轮询失败，{delay}s 后重连: {self.last_error}", flush=True)
                        await asyncio.sleep(delay)
                    continue
                failures = 0
                if not self.connected:
                    print("[wechat] channel=wechat 连接建立/重连成功", flush=True)
                self.connected = True
                self.login_status = "connected"
                self.last_error = ""
                new_buf = resp.get("get_updates_buf")
                if isinstance(new_buf, str) and new_buf:
                    buf = new_buf
                    self._save_sync(buf)
                for msg in resp.get("msgs") or []:
                    if not isinstance(msg, dict):
                        continue
                    try:
                        await self._deliver(msg)
                    except Exception as exc:  # noqa: BLE001  单条失败不影响长轮询
                        self.last_error = f"入站消息处理失败: {exc}"
            except asyncio.CancelledError:
                raise
            except Exception as exc:  # noqa: BLE001
                failures += 1
                self.last_error = f"getUpdates 异常: {exc}"
                self.mark_disconnected()
                delay = (1, 2, 5, 10, 30, 60)[min(failures - 1, 5)]
                print(f"[wechat] channel=wechat 长轮询异常，{delay}s 后重连: {type(exc).__name__}: {exc}", flush=True)
                await asyncio.sleep(delay)

    async def _deliver(self, msg: dict) -> None:
        payload = normalize_message(msg)
        # 媒体：CDN 下载 + AES 解密 → 落盘 → 转成 local_path 形态交给通用通道层
        resolved = []
        notes = []
        for m in payload.get("media", []):
            try:
                data, name, mime = await self.client.download_media(m["item"], m["kind"])
                att = io_layers.save_upload(data, name, channel="wechat", mime=mime,
                                            directory=config.WECHAT_MEDIA_DIR)
                resolved.append({"local_path": att.local_path, "name": att.orig_name,
                                 "type": m["type"], "mime": mime})
            except Exception as exc:  # noqa: BLE001  单个媒体失败降级为文本提示
                notes.append(f"[{m['type']}未能接收：{type(exc).__name__}: {exc}]")
        payload["media"] = resolved
        if notes:
            payload["content"] = (payload.get("content", "") + "\n" + "；".join(notes)).strip()
        if self._on_message:
            await self._on_message(payload)
