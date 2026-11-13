# -*- coding: utf-8 -*-
"""微信渠道适配层（入站 + 出站）—— 可插拔接入层骨架。

模板：照 app/dingtalk.py 的 DingTalkChannel 实现（会话绑定、msgId 去重、
出站按 session 增量轮询 messages 表、start/stop/status、模块级单例）。
入站统一进现有任务队列 task_queue.create_task(..., channel="wechat") →
pipeline.handle_user_message（即调度员的事件/任务入口），出站由
transport.send_text 发回微信。

小满的设计：所有渠道共享同一会话 `config.SHARED_SESSION_ID`，不按渠道/用户
隔离；每条 user/assistant 消息带 `messages.channel` 标识来源。出站投递策略
（2026-11-12，依据 wechat_delivery_diagnosis.md）：
- 微信**只推「用户刚在微信说话后的即时回复」**（channel='wechat' 的 assistant
  回复）；任务完成钩子/外部事件/系统通知等推送类消息不再挤占微信出站队列，
  由钉钉/Web 的全渠道推送承载（config.WECHAT_IMMEDIATE_REPLY_ONLY）。
- sendmessage ret=-2（context_token 配额耗尽，平台限制）不再按轮询间隔无限
  重试：按退避序列暂停出站（1m→5m→15m→1h 封顶），收到新的微信入站消息
  （新 context_token）立即复位恢复（config.WECHAT_SEND_BACKOFF_SCHEDULE_S）。
- 待发即时回复超保鲜期直接放弃并记录（WECHAT_REPLY_MAX_AGE_S）；积压达到
  阈值合并为一条发送（WECHAT_BACKLOG_MERGE_THRESHOLD）。计数与退避状态落盘
  data/wechat/outbound-policy.json，并在 /api/wechat/status 暴露。

接入层（可替换，WECHAT_TRANSPORT 选择）：
- **ilink（推荐，Python 直连）**：app/wechat_ilink.py，按微信官方 ClawBot/ilink
  协议用 httpx 实现（源码依据 @tencent-weixin/openclaw-weixin@2.4.10，MIT）。
  **不需要 openclaw 宿主、不需要 Node、不需要网关重启**；扫码登录二维码由后端
  生成（GET /api/wechat/qrcode），唯一需本人操作的是手机微信扫一次码。
- webhook（通用 HTTP 桥接）：入站走 POST /api/wechat/callback，出站 POST 到
  WECHAT_WEBHOOK_URL，由自建桥接/wechaty/企业微信应用消费。
- openclaw（骨架，仅保留兼容）：需宿主 openclaw + 扫码 + 网关重启，当前
  available()=False；有 ilink 后不再推荐。

为什么不是"装 openclaw 宿主"：`@tencent-weixin/openclaw-weixin-cli` 只是
OpenClaw 网关的插件安装器；而插件**本体**自带完整 MIT 协议源码，协议核心
（api/login-qr/inbound/cdn）只依赖 node 内置模块。因此直接用 Python 复刻
协议更干净：同进程、零 Node 依赖、二维码可后端生成。详见项目报告。

默认 WECHAT_ENABLED=1、WECHAT_TRANSPORT=ilink —— **服务启动即自动拉起，
无需任何环境变量**。未扫码时只跑二维码状态轮询，不收发消息；不影响现有
钉钉/文本/事件任何链路。显式设 WECHAT_ENABLED=0 或 WECHAT_TRANSPORT=none
可关闭。独立进程配置 ecosystem.wechat.config.cjs 仍显式关闭，避免与主服务
重复消费（主服务已默认启用，二选一）。
"""
import asyncio
import json
import mimetypes
import os
import tempfile
import shutil
import time
from datetime import datetime
from pathlib import Path
from typing import Any, Callable, Awaitable

import httpx

from . import config, db, io_layers, task_queue

SILENT_MARK = "[静默]"
# 微信统一用独立 session 命名空间，避免与钉钉 default 线程互相推送对方回复
# 小满的设计：所有渠道共享同一会话，不按渠道/用户隔离；
# 来源由 messages.channel='wechat' 显式标识。
SESSION_ID = config.SHARED_SESSION_ID
# 即时回复的渠道标识：仅 messages.channel 等于该值的 assistant 回复才推微信
# （推送类事件抑制，见 config.WECHAT_IMMEDIATE_REPLY_ONLY）。
IMMEDIATE_REPLY_CHANNEL = "wechat"


def _log(msg: str) -> None:
    print(f"[wechat] {msg}", flush=True)


# ---------- 可插拔接入层接口 ----------

class WechatTransport:
    """微信接入层接口（Strategy）。新增一种接入方式 = 实现本接口并注册到 TRANSPORTS。

    on_message：async def(payload: dict) -> None，连接型 transport 收到消息时回调。
    """

    name = "base"

    def available(self) -> tuple[bool, str]:
        """返回 (是否可用, 不可用原因)。start() 前由通道检查。"""
        return True, ""

    async def start(self, on_message: Callable[[dict], Awaitable[None]] | None = None) -> None:
        """建立连接（webhook 型无需连接，空实现）。"""

    async def stop(self) -> None:
        """断开连接。"""

    async def send_text(self, to: str, text: str) -> None:
        raise NotImplementedError

    async def send_image(self, to: str, path: str, filename: str = "") -> None:
        raise NotImplementedError

    async def send_file(self, to: str, path: str, filename: str = "",
                        mime: str = "") -> None:
        """未实现文件发送的接入层应显式报错，避免把文本当作文件送达。"""
        raise NotImplementedError("当前微信接入层不支持文件发送")

    def on_inbound(self, payload: dict) -> None:
        """入站消息钩子：连接型 transport 可在此记录 context_token 等协议态。"""
        return None

    def extra_status(self) -> dict:
        """附加状态（二维码 / 登录态等），由 status() 合并输出。"""
        return {}

    async def refresh_qr(self) -> dict:
        """可选：刷新登录二维码。"""
        return {"ok": False, "message": "当前接入层不支持二维码刷新"}


class WebhookTransport(WechatTransport):
    """通用 HTTP 桥接接入层（默认可插拔实现）。

    入站：外部桥接（自建 HTTP 服务 / wechaty / 企业微信应用 / OpenClaw 转发）
          POST 归一化消息到 /api/wechat/callback，由通道 ingest_message 处理。
    出站：把回复 POST 到 WECHAT_WEBHOOK_URL，消息体为通用信封；桥接服务负责
          转成真实微信消息。图片回执携带 local_path（同机可读）或换 CDN 后下发。
    """

    name = "webhook"

    def __init__(self) -> None:
        self._http: httpx.AsyncClient | None = None

    def available(self) -> tuple[bool, str]:
        if not config.WECHAT_WEBHOOK_URL:
            return False, "WECHAT_WEBHOOK_URL 未配置（webhook 接入层没有出站目标）"
        return True, ""

    async def start(self, on_message=None) -> None:
        # trust_env=False：与钉钉一致，避免代理环境变量拦截本地/内网桥接地址
        self._http = httpx.AsyncClient(timeout=15, trust_env=False)
        _log(f"WebhookTransport 就绪，出站目标已配置（入站走 /api/wechat/callback）")

    async def stop(self) -> None:
        if self._http:
            await self._http.aclose()
            self._http = None

    async def _post(self, envelope: dict) -> None:
        if not self._http:
            raise RuntimeError("WebhookTransport 未 start")
        resp = await self._http.post(config.WECHAT_WEBHOOK_URL, json=envelope)
        if resp.status_code >= 400:
            raise RuntimeError(f"webhook 出站 HTTP {resp.status_code}: {resp.text[:200]}")

    async def send_text(self, to: str, text: str) -> None:
        await self._post({"to": to, "msgtype": "text",
                          "text": {"content": text}})

    async def send_image(self, to: str, path: str, filename: str = "") -> None:
        await self._post({"to": to, "msgtype": "image",
                          "image": {"path": path, "filename": filename or Path(path).name}})

    async def send_file(self, to: str, path: str, filename: str = "",
                        mime: str = "") -> None:
        await self._post({"to": to, "msgtype": "file",
                          "file": {"path": path,
                                   "filename": filename or Path(path).name,
                                   "mime": mime}})


class OpenclawCliTransport(WechatTransport):
    """OpenClaw 网关微信插件接入层（骨架，当前不可用）。

    真实契约（来自已安装的 @tencent-weixin/openclaw-weixin-cli README/cli.mjs）：
      npx -y @tencent-weixin/openclaw-weixin-cli install
        → 检测宿主 openclaw --version
        → openclaw plugins install @tencent-weixin/openclaw-weixin@<dist-tag>
        → openclaw channels login --channel openclaw-weixin   （交互式扫码）
        → openclaw gateway restart                            （重启网关）
    桥接方式：让 OpenClaw Gateway 把收到的微信消息 HTTP 转发到
      POST /api/wechat/callback，并把本通道出站回复 POST 回 Gateway 的入站端点。
    由于扫码登录/重启 Gateway 属无人值守做不了的步骤，这里不自动执行，
    available() 明确返回 False，由用户按报告「需要手动做的事」完成后再启用。
    """

    name = "openclaw"
    CLI_PKG = "@tencent-weixin/openclaw-weixin-cli"

    def available(self) -> tuple[bool, str]:
        if not shutil.which("openclaw"):
            return False, (
                "未找到 openclaw 宿主。该 CLI 只是 OpenClaw 网关的微信插件安装器，"
                "需先 `npm i -g openclaw`，再扫码 `openclaw channels login "
                "--channel openclaw-weixin` 并 `openclaw gateway restart`。"
                "扫码/重启无法无人值守完成，故本接入层默认禁用。")
        return True, ""

    async def send_text(self, to: str, text: str) -> None:
        # 骨架：真正落地需配置 Gateway 的入站 HTTP 地址并做鉴权（见报告）
        raise RuntimeError(
            "OpenclawCliTransport 未接线：需先完成宿主安装/扫码/网关重启，"
            "并把 Gateway 入站 HTTP 地址配到桥接，再由 send_text 转发")


TRANSPORTS: dict[str, type[WechatTransport]] = {
    "webhook": WebhookTransport,
    "openclaw": OpenclawCliTransport,
}


def build_transport(name: str) -> WechatTransport:
    key = (name or "").strip().lower()
    if key == "ilink":
        # 延迟导入：协议模块 import 本模块的 WechatTransport，避免顶层循环依赖。
        # 只有真正启用 ilink 时才加载（含 cryptography），默认禁用时零影响。
        from .wechat_ilink import IlinkTransport
        return IlinkTransport()
    cls = TRANSPORTS.get(key)
    if cls is None:
        raise RuntimeError(
            f"未知微信接入层 WECHAT_TRANSPORT={name!r}（可选 webhook/ilink/openclaw）")
    return cls()


# ---------- 入站消息解析 ----------

def parse_wechat_payload(payload: dict[str, Any]) -> tuple[str, list[dict]]:
    """归一化外部桥接 POST 的消息 → (文本, 媒体列表)。

    约定字段（桥接服务可按需扩展，见 docs 与报告）：
      msg_id, from, to, msg_type, content / text,
      image_url / pic_url（单图直链）, media:[{url,type,name}]（多图）
    返回 media 元素：{"url", "name", "type"}。
    """
    text = ""
    content = payload.get("content")
    if isinstance(content, str):
        text = content
    elif isinstance(content, dict):
        text = str(content.get("text") or content.get("content") or "")
    if not text:
        t = payload.get("text")
        if isinstance(t, str):
            text = t
        elif isinstance(t, dict):
            text = str(t.get("content") or "")

    media: list[dict] = []
    for key in ("image_url", "pic_url", "imageUrl", "media_url", "url"):
        v = payload.get(key)
        if isinstance(v, str) and v.startswith(("http://", "https://")):
            media.append({"url": v,
                          "name": payload.get("image_name") or "wechat_image",
                          "type": "image"})
            break
    arr = payload.get("media") or payload.get("images") or []
    if isinstance(arr, list):
        for m in arr:
            if isinstance(m, dict):
                # ilink 接入层已在协议侧完成 CDN 下载 + AES 解密并落盘
                lp = m.get("local_path")
                if isinstance(lp, str) and lp:
                    media.append({"local_path": lp,
                                  "name": m.get("name") or "wechat_media",
                                  "type": str(m.get("type") or "image"),
                                  "mime": m.get("mime") or ""})
                    continue
                u = m.get("url") or m.get("image_url") or m.get("picUrl")
                if isinstance(u, str) and u.startswith(("http://", "https://")):
                    media.append({"url": u,
                                  "name": m.get("name") or m.get("fileName") or "wechat_media",
                                  "type": str(m.get("type") or "image")})
            elif isinstance(m, str) and m.startswith(("http://", "https://")):
                media.append({"url": m, "name": "wechat_media", "type": "image"})
    return (text or "").strip(), media


def _received_note(received: list[dict]) -> str:
    lines = ["[收到微信图片/附件]（已下载到本地，可直接读取下列路径）"]
    for r in received:
        lines.append(f"- 本地路径：{r['local_path']}")
        lines.append(f"- 文件名：{r['name']}（{r['mime']}，{r['size']} 字节）")
        if r.get("url"):
            lines.append(f"- 来源URL：{r['url']}")
    return "\n".join(lines)


# ---------- 微信通道 ----------

class WechatChannel:
    """微信通道（结构对齐 DingTalkChannel）。默认禁用，不影响任何现有链路。"""

    def __init__(self, transport: WechatTransport | None = None) -> None:
        self._transport = transport
        self._bindings: dict[str, dict[str, Any]] = {}   # session -> {to, from, ...}
        self._seen_ids: list[str] = []
        self._seen_set: set[str] = set()
        self._last_message_id: dict[str, int] = {}
        self._tasks: list[asyncio.Task] = []
        self._http: httpx.AsyncClient | None = None
        self._stop = asyncio.Event()
        self.enabled = config.wechat_channel_enabled()
        self.connected = False
        self.last_error = ""
        self._connect_lock = asyncio.Lock()
        self._started = False
        self._retry_at = 0.0
        self._retry_count = 0
        # ret=-2（context_token 配额耗尽）退避状态：暂停截止时刻（monotonic）、
        # 当前退避级别、最近一次触发时间；以及抑制/丢弃/合并/发送累计计数
        # （持久化到 outbound-policy.json，跨重启保留，仅观测用）。
        self._quota_paused_until = 0.0
        self._quota_backoff_level = 0
        self._quota_last_at = ""
        self._stats = self._load_outbound_policy_state()
        self._pending_immediate = 0   # 最近一次分诊后的待发即时回复条数
        self._pause_log_at = 0.0      # 暂停期间限频日志

    def _save_reply_binding(self, binding: dict) -> None:
        """仅保存 ilink 最近入站的接收方和上下文，文件权限 0600。"""
        if config.WECHAT_TRANSPORT != "ilink" or not binding.get("to") or not binding.get("context_token"):
            return
        try:
            last_id = self._last_message_id.get(SESSION_ID)
            if last_id is None:
                last_id = db.get_max_message_id(SESSION_ID)
            base = Path(config.WECHAT_ILINK_STATE_DIR)
            base.mkdir(parents=True, exist_ok=True)
            fd, tmp = tempfile.mkstemp(prefix=".reply-binding-", dir=base)
            try:
                with os.fdopen(fd, "w", encoding="utf-8") as f:
                    json.dump({"to": binding["to"], "context_token": binding["context_token"],
                               "last_message_id": last_id}, f)
                os.replace(tmp, base / "reply-binding.json")
            finally:
                if os.path.exists(tmp):
                    os.unlink(tmp)
        except OSError as exc:
            _log(f"回复目标保存失败：{type(exc).__name__}: {exc}")

    def _restore_reply_binding(self) -> None:
        if config.WECHAT_TRANSPORT != "ilink" or not self._transport:
            return
        try:
            data = json.loads((Path(config.WECHAT_ILINK_STATE_DIR) / "reply-binding.json").read_text(encoding="utf-8"))
            if not isinstance(data, dict) or not isinstance(data.get("to"), str) or not isinstance(data.get("context_token"), str) or not data["to"] or not data["context_token"]:
                raise ValueError("回复目标不完整")
            self._bindings[SESSION_ID] = data
            saved_id = data.get("last_message_id")
            if isinstance(saved_id, int) and not isinstance(saved_id, bool) and saved_id >= 0:
                self._last_message_id[SESSION_ID] = saved_id
            else:
                self._last_message_id[SESSION_ID] = db.get_max_message_id(SESSION_ID)
                _log("旧绑定缺少发送水位，以当前消息为起点；历史消息无法安全补发")
            self._transport.on_inbound({"from": data["to"], "context_token": data["context_token"]})
            _log("channel=wechat 已恢复回复目标和发送水位")
        except FileNotFoundError:
            _log("尚无微信回复目标；请从微信发送一条消息建立绑定")
        except (ValueError, OSError, TypeError) as exc:
            _log(f"微信回复目标恢复失败：{type(exc).__name__}；请从微信重新发消息")

    # ---- 出站投递策略状态（ret=-2 退避 + 抑制/丢弃/合并计数） ----

    def _policy_state_path(self) -> Path:
        return Path(config.WECHAT_ILINK_STATE_DIR) / "outbound-policy.json"

    def _load_outbound_policy_state(self) -> dict:
        """加载累计计数（跨重启保留；只做观测，不影响投递语义）。"""
        try:
            data = json.loads(self._policy_state_path().read_text(encoding="utf-8"))
            if isinstance(data, dict):
                return data
        except (OSError, ValueError):
            pass
        return {"suppressed_total": 0, "dropped_stale_total": 0,
                "merged_flushes": 0, "merged_messages_total": 0,
                "sent_total": 0, "quota_backoffs_total": 0, "updated_at": ""}

    def _save_outbound_policy_state(self) -> None:
        try:
            path = self._policy_state_path()
            path.parent.mkdir(parents=True, exist_ok=True)
            self._stats["updated_at"] = datetime.now().isoformat(timespec="seconds")
            path.write_text(json.dumps(self._stats, ensure_ascii=False, indent=2),
                            encoding="utf-8")
        except OSError as exc:
            _log(f"出站策略状态写入失败（忽略）: {exc}")

    def _quota_paused_remaining(self) -> float:
        """ret=-2 退避暂停剩余秒数（0 = 未暂停）。"""
        return max(0.0, self._quota_paused_until - time.monotonic())

    def _enter_quota_backoff(self, message_id: int, exc: Exception) -> None:
        """sendmessage ret=-2：配额耗尽/上下文不可用 —— 停止立即重试。

        按指数退避暂停出站（1m→5m→15m→1h 封顶）；收到新的微信入站消息
        （新 context_token）时 _reset_quota_backoff 立即恢复。不再调用
        mark_disconnected()：此时长轮询与登录都是健康的，重连纯属无效动作，
        且高频重试可能延长平台侧惩罚（见诊断报告 cc-connect#1640）。
        """
        schedule = config.WECHAT_SEND_BACKOFF_SCHEDULE_S or [3600]
        level = min(self._quota_backoff_level, len(schedule) - 1)
        delay = max(1, int(schedule[level]))
        self._quota_backoff_level = min(self._quota_backoff_level + 1, len(schedule))
        self._quota_paused_until = time.monotonic() + delay
        self._quota_last_at = datetime.now().isoformat(timespec="seconds")
        self._stats["quota_backoffs_total"] = int(
            self._stats.get("quota_backoffs_total") or 0) + 1
        self._save_outbound_policy_state()
        self.last_error = (f"微信出站配额不可用（ret=-2）：已暂停出站 {delay}s"
                           f"（退避第 {level + 1}/{len(schedule)} 级）；"
                           "收到新的微信入站消息后自动恢复，无需重连")
        _log(f"channel=wechat 出站配额不可用（{exc}）id={message_id}："
             f"暂停出站 {delay}s（退避第 {level + 1} 级），不再按轮询间隔重试；"
             f"待发即时回复 {self._pending_immediate} 条，等待新的微信入站消息恢复")

    def _reset_quota_backoff(self, reason: str) -> None:
        if self._quota_paused_remaining() <= 0 and self._quota_backoff_level <= 0:
            return
        _log(f"channel=wechat 出站退避复位（{reason}），恢复投递尝试")
        self._quota_backoff_level = 0
        self._quota_paused_until = 0.0

    @staticmethod
    def _reply_age_s(row: dict) -> float:
        """待发回复的年龄（秒）。created_at 缺失/无法解析按新鲜处理（返回 0）：
        时间元数据异常时宁可照常投递，也不静默丢弃全部回复；正文异常另有
        静默/空文本过滤兜底。"""
        raw = str(row.get("created_at") or "")
        try:
            created = datetime.fromisoformat(raw)
        except ValueError:
            if raw:
                _log(f"created_at 无法解析（按新鲜处理继续投递）id={row.get('id')} "
                     f"created_at={raw!r}")
            return 0.0
        return max(0.0, (datetime.now() - created).total_seconds())

    # ---- 生命周期 ----

    async def start(self) -> None:
        if not self.enabled:
            _log("未启用（WECHAT_ENABLED=0 或 WECHAT_TRANSPORT=none），通道保持关闭")
            return
        self._stop.clear()
        if self._transport is None:
            try:
                self._transport = build_transport(config.WECHAT_TRANSPORT)
            except RuntimeError as exc:
                self.last_error = str(exc)
                _log(f"接入层构建失败，保持禁用: {exc}")
                return
        await task_queue.start()  # 幂等
        self._restore_reply_binding()
        self._http = httpx.AsyncClient(timeout=15, trust_env=False)
        self._tasks.append(asyncio.create_task(self._outbound_loop(), name="wechat-outbound"))
        await self._ensure_connected()

    async def _ensure_connected(self) -> bool:
        """启动失败时退避重试；ilink 的长轮询由接入层自行重连。"""
        if not self._transport:
            return False
        async with self._connect_lock:
            now = asyncio.get_running_loop().time()
            if now < self._retry_at:
                return False
            if not self._started:
                try:
                    ok, reason = self._transport.available()
                    if not ok:
                        raise RuntimeError(reason or "接入层不可用")
                    _log("channel=wechat 连接/重连尝试")
                    await self._transport.start(on_message=self.ingest_message)
                    self._started = True
                    self._retry_count = 0
                    _log("channel=wechat 接入层已启动")
                except asyncio.CancelledError:
                    raise
                except Exception as exc:
                    self.connected = False
                    self.last_error = f"连接失败: {type(exc).__name__}: {exc}"
                    delays = (1, 2, 5, 10, 30, 60)
                    delay = delays[min(self._retry_count, len(delays) - 1)]
                    self._retry_count += 1
                    self._retry_at = now + delay
                    _log(f"channel=wechat {self.last_error}，{delay}s 后重试")
                    return False
            ensure = getattr(self._transport, "ensure_connected", None)
            if ensure:
                self.connected = await ensure()
            else:
                self.connected = bool(getattr(self._transport, "connected", True))
            return self.connected

    async def stop(self) -> None:
        self._stop.set()
        for t in self._tasks:
            t.cancel()
        if self._tasks:
            await asyncio.gather(*self._tasks, return_exceptions=True)
        self._tasks.clear()
        if self._transport:
            await self._transport.stop()
        if self._http:
            await self._http.aclose()
            self._http = None
        self.connected = False
        self._started = False
        _log("channel=wechat 通道已停止")

    def status(self) -> dict[str, Any]:
        # 不在这里 build 临时 transport：ilink 会创建 HTTP 客户端，status() 被
        # 管理页高频调用，不能每次都新建连接。未启动时按配置给静态可用性。
        if self._transport is not None:
            avail = self._transport.available()
        else:
            avail = (config.WECHAT_TRANSPORT in {"webhook", "openclaw", "ilink"},
                     "接入层待启动（服务启动时自动拉起）" if self.enabled
                     else "通道已关闭")
        out = {
            "enabled": self.enabled,
            "transport": config.WECHAT_TRANSPORT,
            "transport_available": avail[0],
            "transport_note": avail[1] or None,
            "connected": self.connected,
            "sessions": list(self._bindings),
            "last_error": self.last_error or None,
        }
        # 出站投递策略状态：ret=-2 退避暂停 + 抑制/丢弃/合并/发送计数
        paused = self._quota_paused_remaining()
        out["outbound_policy"] = {
            "mode": ("immediate_reply_only" if config.WECHAT_IMMEDIATE_REPLY_ONLY
                     else "all_channels"),
            "reply_max_age_s": config.WECHAT_REPLY_MAX_AGE_S,
            "backlog_merge_threshold": config.WECHAT_BACKLOG_MERGE_THRESHOLD,
            "quota_backoff": {
                "paused": paused > 0,
                "resume_in_s": round(paused) if paused > 0 else 0,
                "level": self._quota_backoff_level,
                "schedule_s": list(config.WECHAT_SEND_BACKOFF_SCHEDULE_S),
                "trigger_count": int(self._stats.get("quota_backoffs_total") or 0),
                "last_trigger_at": self._quota_last_at or None,
                "note": ("出站暂停中（ret=-2 配额耗尽）：等你在微信里再说一句话，"
                         "收到新消息后自动恢复" if paused > 0 else None),
            },
            "pending_immediate_replies": self._pending_immediate,
            "counters": dict(self._stats),
        }
        if self._transport is not None:
            try:
                extra = self._transport.extra_status()
                out.update(extra)
                # 扫码后 transport.connected 会变 True，但 WechatChannel.connected
                # 只在 start() 时取过一次；每次 status() 以接入层真实登录态为准。
                if "ilink_connected" in extra:
                    out["connected"] = bool(extra["ilink_connected"])
            except Exception:  # noqa: BLE001  附加状态失败不影响主状态
                pass
        return out

    # ---- 入站：消息 → 任务队列 ----

    def _is_dup(self, msg_id: str) -> bool:
        if not msg_id:
            return False
        if msg_id in self._seen_set:
            return True
        self._seen_set.add(msg_id)
        self._seen_ids.append(msg_id)
        if len(self._seen_ids) > 500:
            for old in self._seen_ids[:100]:
                self._seen_set.discard(old)
            del self._seen_ids[:100]
        return False

    async def _download_media(self, media: list[dict]) -> tuple[list[str], list[str], list[dict]]:
        """下载入站图片到 data/media/wechat/，返回 (附件 tokens, 失败原因, 已落盘明细)。"""
        tokens: list[str] = []
        failures: list[str] = []
        received: list[dict] = []
        for m in media:
            name = m.get("name") or "wechat_media"
            try:
                if m.get("local_path"):
                    # 接入层（ilink）已完成下载/解密，只需登记进统一附件表
                    src = Path(m["local_path"])
                    if not src.is_file():
                        raise RuntimeError(f"接入层落盘文件不存在：{src}")
                    mime = m.get("mime") or mimetypes.guess_type(name)[0] \
                        or "application/octet-stream"
                    data = src.read_bytes()
                else:
                    if self._http is None:
                        raise RuntimeError("通道未启动（无 HTTP 客户端）")
                    resp = await self._http.get(m["url"])
                    if resp.status_code >= 400:
                        raise RuntimeError(f"图片下载 HTTP {resp.status_code}")
                    mime = resp.headers.get("content-type", "application/octet-stream").split(";")[0]
                    ext = mimetypes.guess_extension(mime) or ".bin"
                    name = name if Path(name).suffix else f"{name}{ext}"
                    data = resp.content
                final_name = name if Path(name).suffix else f"{name}.bin"
                att = io_layers.save_upload(data, final_name,
                                            channel="wechat", mime=mime,
                                            directory=config.WECHAT_MEDIA_DIR)
                tokens.append(att.token)
                received.append({"name": att.orig_name, "local_path": att.local_path,
                                 "url": m.get("url", ""), "mime": mime, "size": att.size})
                _log(f"入站图片已落盘 {att.local_path}（{att.size} 字节）")
            except Exception as exc:  # noqa: BLE001  单个失败不影响其它媒体/文本
                reason = f"{type(exc).__name__}: {exc}"[:200]
                failures.append(f"{name}: {reason}")
                _log(f"入站图片下载失败 name={name} 原因: {reason}")
        return tokens, failures, received

    async def ingest_message(self, payload: dict[str, Any],
                             source: str = "transport") -> None:
        """把一条归一化微信消息转成调度器任务，投进现有任务队列。

        source 有默认值：连接型 transport 把本方法作为单参数 on_message 回调。
        """
        if self._is_dup(str(payload.get("msg_id") or "")):
            return
        text, media = parse_wechat_payload(payload)
        tokens, failures, received = await self._download_media(media)
        if received:
            text = (text.rstrip() + "\n\n" + _received_note(received)).strip()
        if failures:
            note = "（提示：有 {} 个图片/附件未能接收：{}）".format(
                len(failures), "；".join(failures))
            text = (text.rstrip() + "\n\n" + note).strip()
        if not text.strip() and not tokens:
            msg_type = str(payload.get("msg_type") or "").lower()
            if media or msg_type in ("image", "picture", "file", "video", "voice"):
                text = ("（提示：收到一条微信图片/媒体消息，但未能下载到本地——"
                        "可能是图片链接已过期或桥接服务未落盘。"
                        "请重新发送，或改用文字描述内容）")
            else:
                _log("空消息且非媒体类型，忽略")
                return
        # 小满的设计：所有渠道共享同一会话，忽略外部传入的 session_id。
        # 渠道来源由 channel='wechat' 标识；回复目标(to)/context_token 仍按入站消息记录，
        # 用于把回复发回微信（多用户并发时指向最后发言者，见报告说明）。
        session_id = SESSION_ID
        self._bindings[session_id] = {
            "to": payload.get("from") or payload.get("to") or "",
            "from": payload.get("from") or "",
            "msg_type": payload.get("msg_type") or "",
            "context_token": payload.get("context_token") or "",
        }
        self._last_message_id.setdefault(session_id, db.get_max_message_id(session_id))
        self._save_reply_binding(self._bindings[session_id])
        # 新的微信入站消息 = 平台签发了新 context_token：立即复位 ret=-2 退避，
        # 下一轮出站循环（≤1s）恢复投递尝试（诊断报告修复方案 1 的恢复路径）。
        self._reset_quota_backoff("收到新的微信入站消息（新 context_token）")
        if self._transport is not None:
            self._transport.on_inbound(payload)
        _log(f"入站消息 source={source} session={session_id} "
             f"to={self._bindings[session_id]['to']}: {text[:120]}")
        task_queue.create_task(session_id, text, attachment_tokens=tokens or None,
                               channel="wechat")

    # ---- 出站：增量轮询 assistant 回复 → transport 发回微信 ----

    async def _outbound_loop(self) -> None:
        while not self._stop.is_set():
            try:
                await asyncio.wait_for(self._stop.wait(),
                                       timeout=config.WECHAT_POLL_INTERVAL)
                return
            except asyncio.TimeoutError:
                pass
            try:
                # 连接健康才进入出站；ret=-2 的退避暂停在 _push_pending_replies
                # 内部处理（此时连接是健康的，仅发送被平台拒收）。
                if await self._ensure_connected():
                    await self._push_pending_replies()
            except asyncio.CancelledError:
                raise
            except Exception as exc:  # noqa: BLE001  推送失败不挂通道
                self.last_error = f"推送失败: {exc}"
                _log(self.last_error)

    def _merge_groups(self, candidates: list[dict]) -> list[list[dict]]:
        """把待发即时回复分组：达到合并阈值时并为一组（一条消息发出，节省
        context_token 配额）；未达阈值逐条发送，保持既有单条体验。"""
        threshold = config.WECHAT_BACKLOG_MERGE_THRESHOLD
        if threshold >= 2 and len(candidates) >= threshold:
            return [candidates]
        return [[row] for row in candidates]

    @staticmethod
    def _merge_text(group: list[dict]) -> str:
        """多条待发回复合并为一条：完整保留原文，仅加序号/时间/分隔线，不截断。"""
        parts = []
        for i, row in enumerate(group, 1):
            hhmm = str(row.get("created_at") or "")[11:16]
            head = f"〔{i}〕{hhmm}" if hhmm else f"〔{i}〕"
            parts.append(f"{head}\n{(row.get('content') or '').strip()}")
        header = f"（微信通道积压 {len(group)} 条回复，已合并为一条）"
        return header + "\n\n" + "\n\n――――――――――\n\n".join(parts)

    async def _send_group(self, session_id: str, binding: dict,
                          group: list[dict]) -> None:
        """发送一组待发回复（单条，或合并后的多条）：先正文后附件，正文发送
        成功即算送达并推进水位（附件失败仅降级提示，与既有行为一致）。"""
        to = binding.get("to", "")
        text = ((group[0].get("content") or "").strip() if len(group) == 1
                else self._merge_text(group))
        await self._transport.send_text(to, text)
        ids = [r["id"] for r in group]
        _log(f"channel=wechat 文本发送请求成功 session={session_id} ids={ids}"
             + (f"（{len(group)} 条合并为 1 条，省 {len(group) - 1} 条配额）"
                if len(group) > 1 else ""))
        atts = []
        for row in group:
            atts.extend(a for a in db.attachments_for_message(row["id"])
                        if a.get("direction") == "outbound")
        for att in atts:
            try:
                await self._transport.send_file(
                    to, att["local_path"],
                    att.get("orig_name") or "", att.get("mime") or "")
            except Exception as att_exc:
                _log(f"附件下发失败 session={session_id} {att.get('orig_name')}: {type(att_exc).__name__}: {att_exc}")
                notice = f"附件 {att.get('orig_name')} 发送失败，请在 Web 页面下载。"
                try:
                    await self._transport.send_text(to, notice)
                except Exception as notice_exc:
                    _log(f"附件失败提示发送失败 session={session_id}: {type(notice_exc).__name__}: {notice_exc}")
        # 正文已送达：推进水位、累计计数，并复位 ret=-2 退避（能发出去说明
        # 配额已恢复，退避没有继续升级的理由）。
        self._last_message_id[session_id] = max(
            self._last_message_id.get(session_id, 0), group[-1]["id"])
        self._save_reply_binding(binding)
        self._stats["sent_total"] = int(self._stats.get("sent_total") or 0) + len(group)
        if len(group) > 1:
            self._stats["merged_flushes"] = int(self._stats.get("merged_flushes") or 0) + 1
            self._stats["merged_messages_total"] = int(
                self._stats.get("merged_messages_total") or 0) + len(group)
        self._save_outbound_policy_state()
        if self._quota_paused_remaining() > 0 or self._quota_backoff_level > 0:
            _log("channel=wechat 发送恢复成功，ret=-2 退避已复位")
        self._quota_backoff_level = 0
        self._quota_paused_until = 0.0

    async def _push_pending_replies(self) -> None:
        """微信出站投递（策略依据 2026-11-12 诊断报告）：

        1. 队列分诊（无论发送是否可用都执行，保证积压不无限卡队头）：
           - 非即时回复（channel != 'wechat'：任务钩子/外部事件/系统通知等
             推送类）→ **抑制**：推进水位、计数并记录；钉钉/Web 的全渠道
             推送完全不受影响；
           - 即时回复超保鲜期（WECHAT_REPLY_MAX_AGE_S）→ **放弃**并记录；
           - 其余进入待发候选。
        2. 发送阶段：候选按阈值合并（省 context_token 配额）后逐组发送；
           遇 ret=-2（配额耗尽）→ 退避暂停，候选保留在队列，新的微信入站
           消息（新 context_token）立即复位恢复；其他错误保持原行为
           （标记断开、下一轮重试）。
        """
        if not self._transport:
            return
        if not self._bindings:
            return
        from .wechat_ilink import quota_exhausted  # 延迟导入避免顶层循环依赖
        self._pending_immediate = 0
        for session_id, binding in list(self._bindings.items()):
            watermark = self._last_message_id.get(session_id, 0)
            rows = db.get_messages_after(watermark, session_id, limit=200)
            if not rows:
                continue
            sent = watermark
            candidates: list[dict] = []
            suppressed: list[dict] = []
            dropped: list[dict] = []
            for row in rows:
                if row.get("role") != "assistant":
                    sent = max(sent, row["id"])
                    continue
                text = (row.get("content") or "").strip()
                if not text or text.startswith(SILENT_MARK):
                    sent = max(sent, row["id"])  # 静默回复不推送，但推进水位
                    continue
                if config.WECHAT_IMMEDIATE_REPLY_ONLY and \
                        (row.get("channel") or "").strip() != IMMEDIATE_REPLY_CHANNEL:
                    # 推送类事件：不再推微信（钉钉/Web 全渠道推送不受影响）。
                    # channel 为空/未知按推送类处理 —— 宁可少发微信。
                    suppressed.append(row)
                    sent = max(sent, row["id"])
                    continue
                if self._reply_age_s(row) > config.WECHAT_REPLY_MAX_AGE_S:
                    # 超过保鲜期的积压回复：放弃，避免几小时前的旧回复突兀送达。
                    dropped.append(row)
                    sent = max(sent, row["id"])
                    continue
                candidates.append(row)
            if suppressed:
                self._stats["suppressed_total"] = int(
                    self._stats.get("suppressed_total") or 0) + len(suppressed)
                self._save_outbound_policy_state()
                ids = [r["id"] for r in suppressed]
                shown = ids[:10]
                _log(f"channel=wechat 抑制推送类消息 {len(suppressed)} 条 "
                     f"session={session_id} ids={shown}"
                     f"{'…' if len(ids) > len(shown) else ''}"
                     f"（渠道: {sorted({str(r.get('channel')) for r in suppressed})}；"
                     "钉钉/Web 不受影响）")
            if dropped:
                self._stats["dropped_stale_total"] = int(
                    self._stats.get("dropped_stale_total") or 0) + len(dropped)
                self._save_outbound_policy_state()
                for r in dropped:
                    _log(f"channel=wechat 放弃过期即时回复 session={session_id} "
                         f"id={r['id']} 渠道={r.get('channel')} "
                         f"年龄={self._reply_age_s(r):.0f}s"
                         f"（超过保鲜期 {config.WECHAT_REPLY_MAX_AGE_S}s；"
                         "内容仍可在 Web/钉钉 查看）")
            if sent > watermark:
                self._last_message_id[session_id] = sent
                self._save_reply_binding(binding)
            self._pending_immediate += len(candidates)
            if not candidates:
                continue
            remaining = self._quota_paused_remaining()
            if remaining > 0:
                # ret=-2 退避暂停中：不发送、不做无效重试；候选保留在队列，
                # 新微信入站消息（新 context_token）会立即复位恢复。
                if time.monotonic() - self._pause_log_at >= 60:
                    self._pause_log_at = time.monotonic()
                    _log(f"channel=wechat 出站退避暂停中（剩余 {remaining:.0f}s），"
                         f"暂缓 {len(candidates)} 条待发即时回复 session={session_id}")
                continue
            # 单次 flush 最多 10 组（与单 token ~10 条配额对齐），其余留在
            # 队列等待下一轮/下一次入站；保鲜期策略会兜底回收超龄者。
            groups = self._merge_groups(candidates)[:10]
            flushed_msgs = 0
            for idx, group in enumerate(groups):
                if idx:
                    await asyncio.sleep(0.3)  # 组间限速，避免连发触发风控
                try:
                    await self._send_group(session_id, binding, group)
                    flushed_msgs += len(group)
                except Exception as exc:  # noqa: BLE001
                    if quota_exhausted(exc):
                        # ret=-2：平台配额耗尽 —— 退避暂停，不 mark_disconnected。
                        self._enter_quota_backoff(group[-1]["id"], exc)
                    else:
                        # 其他错误保持既有行为：记录 + 标记断开，下一轮重试。
                        self.last_error = f"回复推送失败: {type(exc).__name__}: {exc}"
                        _log(f"channel=wechat 回复推送失败 session={session_id} "
                             f"id={group[-1]['id']}: {exc}")
                        mark_failed = getattr(self._transport, "mark_disconnected", None)
                        if mark_failed:
                            mark_failed()
                    break
            if flushed_msgs:
                _log(f"channel=wechat 队列 flush 成功 {flushed_msgs} 条 "
                     f"session={session_id}")

    # ---- HTTP 回调入口 ----

    async def handle_http_callback(self, body: dict[str, Any]) -> dict[str, Any]:
        """处理 /api/wechat/callback 的归一化消息。"""
        if not self.enabled:
            return {"error": "微信通道未启用（WECHAT_ENABLED=0 或 WECHAT_TRANSPORT=none）"}
        if config.WECHAT_CALLBACK_TOKEN and body.get("token") != config.WECHAT_CALLBACK_TOKEN:
            return {"error": "token 校验失败"}
        await self.ingest_message(body, source="http-callback")
        return {"ok": True, "status": "accepted"}


# ---------- 模块级单例（server lifespan / 独立进程共用） ----------

_channel: WechatChannel | None = None


def get_channel() -> WechatChannel:
    global _channel
    if _channel is None:
        _channel = WechatChannel()
    return _channel


async def start() -> None:
    await get_channel().start()


async def stop() -> None:
    global _channel
    if _channel is not None:
        await _channel.stop()
        _channel = None


def status() -> dict[str, Any]:
    if _channel is None:
        ch = WechatChannel()
        return ch.status()
    return _channel.status()


async def handle_http_callback(body: dict[str, Any]) -> dict[str, Any]:
    return await get_channel().handle_http_callback(body)


def qrcode_status() -> dict[str, Any]:
    """登录二维码 / 登录态（ilink 接入层用；其它接入层返回不适用）。"""
    ch = get_channel()
    st = ch.status()
    if config.WECHAT_TRANSPORT != "ilink":
        return {"supported": False,
                "message": "仅 WECHAT_TRANSPORT=ilink 时由后端生成登录二维码",
                "qr_url": None, "login_status": st.get("login_status", "idle")}
    return {
        "supported": True,
        "enabled": st.get("enabled"),
        "qr_url": st.get("qr_url"),
        "login_status": st.get("login_status", "idle"),
        "ilink_connected": st.get("ilink_connected", False),
        "note": st.get("note"),
        "message": ("已扫码登录，长轮询收发中" if st.get("ilink_connected")
                    else "请用手机微信扫描二维码（或点开链接）完成授权"),
    }


async def refresh_qrcode() -> dict[str, Any]:
    """手动刷新登录二维码。"""
    ch = get_channel()
    if config.WECHAT_TRANSPORT != "ilink":
        return {"ok": False, "message": "仅 ilink 接入层支持二维码刷新"}
    if ch._transport is None:
        return {"ok": False, "message": "通道未启动：请先设置 WECHAT_ENABLED=1 并重启服务"}
    result = await ch._transport.refresh_qr()
    result["qr_url"] = ch.status().get("qr_url")
    result["login_status"] = ch.status().get("login_status")
    return result
