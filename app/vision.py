# -*- coding: utf-8 -*-
"""图片理解：微信/钉钉入站图片 → 独立视觉模型 → 结构化中文描述 → 注入调度员上下文。

调用时机：pipeline.handle_user_message 把事件交给调度员主流程（orchestrator）之前，
对本条消息里来自 wechat / dingtalk 的图片附件逐张识别，结果写到附件的
``vision_description``，再由 io_layers.attachment_section 追加进任务正文（即上下文）。

约束（对应验收）：
- 三项配置 VISION_BASE_URL / VISION_API_KEY / VISION_MODEL 齐全才启用；未配置
  自动禁用，不报错、不调用，仅注入「识别失败: 原因」占位文本继续处理事件。
- 单图 > VISION_MAX_IMAGE_MB（默认 20MB）、格式不支持、识别超时
  （VISION_TIMEOUT_SECONDS，默认 60s）或任何失败 → 逐张降级为占位文本，
  绝不抛异常、绝不阻塞事件流；异常一律写日志。
- 只处理已落盘的本地图片路径（渠道适配层负责下载，见 README），读文件后 base64
  以 image_url 传给 OpenAI 兼容 /chat/completions。
- 文本消息 / 文件消息 / 其它渠道附件一律不改动。
"""
import asyncio
import base64
import mimetypes
import time
from pathlib import Path

import httpx

from . import config

# 仅处理这两个渠道进来的图片（不改 web 等其它渠道的既有行为）
_TARGET_CHANNELS = {"wechat", "dingtalk"}
# 支持的图片格式；其它 image/* 视为不支持并降级
_SUPPORTED_MIMES = {
    "image/png", "image/jpeg", "image/jpg", "image/gif",
    "image/webp", "image/bmp",
}

VISION_PROMPT = (
    "请用中文对这张图片做一段结构化描述，分四节输出，每节一行：\n"
    "画面内容：<主体、场景、布局；截图请列出关键 UI 元素（按钮/输入框/菜单/标签等）>\n"
    "可见文字：<OCR 出全部文字；报错信息请完整给出错误码与提示原文；"
    "表格/数据请按行给出要点与关键数值；没有则写\"无\">\n"
    "风格配色：<风格、色调、主要颜色>\n"
    "用途猜测：<这张图可能的用途/上下文>\n"
    "只输出这四行，不要额外解释。"
)


def _log(msg: str) -> None:
    print(f"[vision] {msg}", flush=True)


def vision_configured() -> bool:
    """总开关打开且三项核心配置齐全 → 启用；否则功能自动禁用。"""
    return config.vision_configured()


def _is_target_channel(att, fallback: str = "") -> bool:
    ch = ((getattr(att, "channel", "") or "").strip()
          or (fallback or "").strip()).lower()
    return ch in _TARGET_CHANNELS


def _sniff_image_mime(head: bytes) -> str:
    """按文件头识别常见图片格式；无法识别返回空串。"""
    if head.startswith(b"\x89PNG\r\n\x1a\n"):
        return "image/png"
    if head.startswith(b"\xff\xd8\xff"):
        return "image/jpeg"
    if head[:6] in (b"GIF87a", b"GIF89a"):
        return "image/gif"
    if len(head) >= 12 and head[:4] == b"RIFF" and head[8:12] == b"WEBP":
        return "image/webp"
    if head.startswith(b"BM"):
        return "image/bmp"
    return ""


def _image_mime(att) -> str:
    """判定附件是否为图片并返回规范化 image/* MIME；非图片返回空串。

    优先级：att.mime → 文件名/路径扩展名 → octet-stream 时嗅探文件头 16 字节。
    """
    raw = (getattr(att, "mime", "") or "").lower()
    if raw.startswith("image/"):
        return raw
    for name in (getattr(att, "orig_name", "") or "",
                 getattr(att, "local_path", "") or ""):
        guessed = (mimetypes.guess_type(name)[0] or "").lower()
        if guessed.startswith("image/"):
            return guessed
    if raw in ("", "application/octet-stream", "binary/octet-stream"):
        path = getattr(att, "local_path", "") or ""
        if path:
            try:
                with open(path, "rb") as f:
                    return _sniff_image_mime(f.read(16))
            except OSError:
                return ""
    return ""


async def _call_vision_api(mime: str, b64: str) -> str:
    """OpenAI 兼容 /chat/completions 多模态调用，返回模型文本（便于测试 stub）。"""
    base = config.VISION_BASE_URL.rstrip("/")
    url = base if base.endswith("/chat/completions") else base + "/chat/completions"
    payload = {
        "model": config.VISION_MODEL,
        "messages": [{
            "role": "user",
            "content": [
                {"type": "image_url",
                 "image_url": {"url": f"data:{mime};base64,{b64}"}},
                {"type": "text", "text": VISION_PROMPT},
            ],
        }],
        "max_tokens": 800,
    }
    async with httpx.AsyncClient(timeout=config.VISION_TIMEOUT_SECONDS) as client:
        resp = await client.post(
            url,
            headers={"Authorization": f"Bearer {config.VISION_API_KEY}"},
            json=payload,
        )
        resp.raise_for_status()
        body = resp.json()
    choices = body.get("choices") or []
    if not choices:
        raise RuntimeError(f"视觉模型响应无 choices: {str(body)[:200]}")
    content = (choices[0].get("message") or {}).get("content") or ""
    if isinstance(content, list):
        content = "\n".join(part.get("text", "") for part in content
                            if isinstance(part, dict))
    text = str(content).strip()
    if not text:
        raise RuntimeError("视觉模型返回空内容")
    return text


async def _describe_one(att, mime: str) -> str:
    """单张图片识别：成功返回结构化中文描述；任何失败返回「识别失败: 原因」占位文本。"""
    name = getattr(att, "orig_name", "") or "（未命名图片）"
    path = getattr(att, "local_path", "") or ""
    try:
        if not path:
            raise RuntimeError("附件缺少本地图片路径")
        p = Path(path)
        st = p.stat()
        if not p.is_file():
            raise RuntimeError("目标不是普通文件")
        if st.st_size <= 0:
            raise RuntimeError("图片为空文件（0 字节）")
        cap_bytes = int(max(0.001, float(config.VISION_MAX_IMAGE_MB)) * 1024 * 1024)
        if st.st_size > cap_bytes:
            raise RuntimeError(
                f"图片大小 {st.st_size / 1048576:.2f}MB 超过单图上限 "
                f"{config.VISION_MAX_IMAGE_MB:g}MB")
        data = p.read_bytes()
        b64 = base64.b64encode(data).decode("ascii")
        timeout = max(0.001, float(config.VISION_TIMEOUT_SECONDS))
        return await asyncio.wait_for(_call_vision_api(mime, b64), timeout=timeout)
    except Exception as exc:  # noqa: BLE001  任何异常都收敛为降级占位
        reason = f"{type(exc).__name__}: {str(exc)[:200]}"
        _log(f"识别失败 {name}（降级占位，继续处理事件）: {reason}")
        return f"识别失败: {reason}"


async def describe_attachments(attachments: list, channel: str = "") -> None:
    """主入口：按附件原顺序逐张识别图片，把中文描述/降级占位写回附件。

    仅处理 wechat / dingtalk 渠道的图片附件；非图片附件与其它渠道一律跳过。
    绝不抛异常、绝不阻塞事件流（识别结果由 io_layers.attachment_section 注入上下文）。
    """
    images: list[tuple[object, str]] = []
    for att in (attachments or []):
        if not _is_target_channel(att, channel):
            continue
        mime = _image_mime(att)
        if mime:  # 非图片附件（文本/文件）保持原样，不处理
            images.append((att, mime))
    if not images:
        return

    t0 = time.monotonic()
    configured = vision_configured()
    if not configured:
        reason = ("未配置视觉模型（VISION_BASE_URL / VISION_API_KEY / VISION_MODEL "
                  "未配置齐全），功能已自动禁用")
        _log(f"{reason}；{len(images)} 张图片降级为占位文本，事件继续处理")

    for att, mime in images:
        name = getattr(att, "orig_name", "") or "（未命名图片）"
        if not configured:
            desc = f"识别失败: {reason}"
        elif mime not in _SUPPORTED_MIMES:
            msg = f"不支持的图片格式 {mime}"
            _log(f"格式不支持 {name}: {mime}（降级占位）")
            desc = f"识别失败: {msg}"
        else:
            desc = await _describe_one(att, mime)
        att.vision_description = desc

    ok = sum(1 for att, _mime in images
             if not str(getattr(att, "vision_description", "")).startswith("识别失败"))
    _log(f"识别完成 {ok}/{len(images)} 成功，耗时 "
         f"{int((time.monotonic() - t0) * 1000)}ms，model={config.VISION_MODEL or '(未配置)'}")
