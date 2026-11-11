# -*- coding: utf-8 -*-
"""【已弃用 / Deprecated】独立视觉模型识图模块（不再参与主对话链路）。

说明：
- 原方案：先把图片附件交给单独的视觉模型（VISION_*）生成结构化中文描述，再把文本注入调度上下文。
- 现主链路（见 app/orchestrator.py 与 CHAT_VISION_* 配置）：来源于微信/钉钉/网页的图片附件直接转成
  base64 data URL 放入对话模型 user message 的多模态 content 数组（image_url + text），由对话模型
  自己理解图片，不再经过本模块的二次识别调用。
- 本文件仅作为历史兼容实现保留（不要删除，供旧测试或外部独立脚本按需引用）。

原识别通道说明（历史保留）：
1. 视觉模型 API（OpenAI 兼容 chat/completions 多模态端点；key/base_url 缺省复用调度 LLM 的）
2. 本机 CLI agent 视觉兜底（VISION_FALLBACK_CLI，如 claude）
3. 都不可用 → 优雅降级为仅附件路径
"""
import asyncio
import base64
import io
import mimetypes
import time
from pathlib import Path

import httpx

from . import config


def _log(msg: str) -> None:
    print(f"[vision] {msg}", flush=True)


VISION_PROMPT = (
    "请用中文对这张图片做结构化描述，分为四节，每节一行，格式如下：\n"
    "画面内容：<图中主体、场景、布局；截图请列出关键 UI 元素（按钮/输入框/菜单等）>\n"
    "可见文字：<OCR 出的全部文字；报错信息请完整给出错误码与提示原文；"
    "表格数据按行给出要点；没有则写\"无\">\n"
    "风格配色：<风格、色调、主要颜色>\n"
    "用途猜测：<这张图可能的用途/上下文>\n"
    "只输出这四行，不要额外解释。"
)


def _is_image(att) -> bool:
    mime = getattr(att, "mime", "") or ""
    if mime.startswith("image/"):
        return True
    guess = mimetypes.guess_type(getattr(att, "orig_name", "") or "")[0] or ""
    return guess.startswith("image/")


def _image_mime(att) -> str:
    mime = getattr(att, "mime", "") or ""
    if mime.startswith("image/"):
        return mime
    guess = mimetypes.guess_type(getattr(att, "orig_name", "") or "")[0] or ""
    if guess.startswith("image/"):
        return guess
    return "image/png"


def _load_image_bytes(path: str, size_hint: int | None,
                      mime_hint: str = "") -> tuple[bytes, str] | None:
    """读取图片字节；超上限时尽量用 Pillow 压缩，失败返回 None（调用方记跳过）。

    返回 (bytes, mime)。
    """
    p = Path(path)
    try:
        raw = p.read_bytes()
    except OSError as exc:
        raise RuntimeError(f"图片读取失败 {path}: {exc}") from exc
    cap = config.VISION_MAX_IMAGE_MB * 1024 * 1024
    guessed = mimetypes.guess_type(p.name)[0] or ""
    mime = (mime_hint if mime_hint.startswith("image/")
            else (guessed if guessed.startswith("image/") else "image/png"))
    if len(raw) <= cap:
        return raw, mime
    # 超限：尝试 Pillow 压缩（等比缩到 1568px 内、转 JPEG q85）；失败则跳过
    try:
        from PIL import Image
        img = Image.open(io.BytesIO(raw))
        img.thumbnail((1568, 1568))
        buf = io.BytesIO()
        img.convert("RGB").save(buf, format="JPEG", quality=85)
        data = buf.getvalue()
        if len(data) > cap:
            _log(f"图片压缩后仍超限，跳过 {p.name}（{len(data)} 字节）")
            return None
        _log(f"图片超限已压缩 {p.name}: {len(raw)} → {len(data)} 字节")
        return data, "image/jpeg"
    except Exception as exc:  # noqa: BLE001  # 未装 Pillow 或图片损坏
        _log(f"图片超限且无法压缩（Pillow 不可用/图片损坏），跳过 {p.name}: "
             f"{exc}; size={size_hint or len(raw)}")
        return None


async def _describe_via_api(image_bytes: bytes, mime: str) -> str:
    """OpenAI 兼容多模态 chat/completions 调用，返回模型文本。"""
    api_key = config.VISION_API_KEY or config.LLM_API_KEY
    base_url = (config.VISION_BASE_URL or config.LLM_BASE_URL or "").rstrip("/")
    if not base_url:
        base_url = "https://api.openai.com/v1"
    b64 = base64.b64encode(image_bytes).decode("ascii")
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
            f"{base_url}/chat/completions",
            headers={"Authorization": f"Bearer {api_key}"},
            json=payload,
        )
        resp.raise_for_status()
        data = resp.json()
        choices = data.get("choices") or []
        if not choices:
            raise RuntimeError(f"视觉 API 响应无 choices: {str(data)[:200]}")
        raw_content = (choices[0].get("message") or {}).get("content") or ""
        if isinstance(raw_content, list):
            raw_content = "\n".join(
                part.get("text", "") for part in raw_content if isinstance(part, dict)
            )
        text = str(raw_content).strip()
        if not text:
            raise RuntimeError("视觉模型返回空内容")
        return text


async def _describe_via_cli(image_path: str) -> str:
    """本机 CLI agent 视觉兜底：把图片绝对路径写进 prompt 让 CLI 读图描述。"""
    from . import cli_agents

    agent = config.VISION_FALLBACK_CLI
    config.require_agent_enabled(agent)
    spec = config.get_agent_specs().get(agent)
    if not spec:
        raise RuntimeError(f"VISION_FALLBACK_CLI 未注册：{agent}")
    config.WORKSPACE_DIR.mkdir(parents=True, exist_ok=True)
    prompt = (f"请读取并查看这张图片：{image_path}\n\n{VISION_PROMPT}")
    argv = [a.replace("{workdir}", str(config.WORKSPACE_DIR)) for a in spec["argv"]]
    argv = cli_agents._inject_permission_args(agent, argv)
    if spec.get("stdin_prompt"):
        stdin_data: bytes | None = prompt.encode("utf-8")
    else:
        argv.append(prompt)
        stdin_data = None
    proc = await asyncio.create_subprocess_exec(
        *argv,
        stdin=asyncio.subprocess.PIPE if stdin_data else asyncio.subprocess.DEVNULL,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.STDOUT,
        cwd=str(config.WORKSPACE_DIR),
    )
    try:
        out, _ = await asyncio.wait_for(
            proc.communicate(stdin_data), timeout=config.VISION_TIMEOUT_SECONDS)
    except asyncio.TimeoutError:
        proc.kill()
        await proc.wait()
        raise
    text = out.decode("utf-8", errors="replace").strip()
    if proc.returncode != 0:
        raise RuntimeError(f"CLI 退出码 {proc.returncode}: {text[:200]}")
    if not text:
        raise RuntimeError("CLI 视觉兜底返回空内容")
    return text


async def _describe_one(att) -> str:
    mode = "api" if config.vision_api_ready() else "cli"
    if mode == "api":
        loaded = _load_image_bytes(att.local_path, att.size, _image_mime(att))
        if loaded is None:
            return (f"[图片识别失败: 图片超过大小上限 "
                    f"{config.VISION_MAX_IMAGE_MB:g}MB 且无法压缩，已跳过 {att.orig_name}]")
        data, mime = loaded
        return await _describe_via_api(data, mime)
    p = Path(att.local_path)
    try:
        st_size = p.stat().st_size
    except OSError as exc:
        raise RuntimeError(f"图片读取失败 {att.local_path}: {exc}") from exc
    if st_size > config.VISION_MAX_IMAGE_MB * 1024 * 1024:
        return (f"[图片识别失败: 图片超过大小上限 "
                f"{config.VISION_MAX_IMAGE_MB:g}MB，CLI 兜底已跳过 {att.orig_name}]")
    return await _describe_via_cli(att.local_path)


async def _describe_one_with_retry(att, attempts: int = 2) -> str:
    """单图识别，失败重试一次（共 attempts 次），仍失败抛给调用方记失败行。"""
    last_exc: Exception | None = None
    for attempt in range(max(1, attempts)):
        try:
            return await _describe_one(att)
        except Exception as exc:  # noqa: BLE001
            last_exc = exc
            if attempt + 1 < max(1, attempts):
                _log(f"识别失败 {att.orig_name}，重试一次: "
                     f"{type(exc).__name__}: {str(exc)[:150]}")
                await asyncio.sleep(0.5)
    raise last_exc if last_exc else RuntimeError("识别失败（未知原因）")


async def describe_attachments(attachments: list) -> str:
    """主入口：返回注入文本块。空附件/未启用/不可用时返回空串；绝不抛异常。

    多图部分失败：成功的给描述，失败的给"图片识别失败"行，互不影响。
    """
    images = [a for a in attachments if _is_image(a)]
    if not images or not config.VISION_ENABLED:
        return ""

    t0 = time.monotonic()
    if not config.vision_ready():
        _log(f"识图未配置（VISION_MODEL 空且 VISION_FALLBACK_CLI 空），"
             f"降级为不识别（{len(images)} 张图片仅传路径）")
        return ""

    capped = images[:max(1, config.VISION_MAX_IMAGES)]
    overflow = len(images) - len(capped)
    lines: list[str] = []
    ok = 0
    for att in capped:
        try:
            desc = await _describe_one_with_retry(att)
            if desc.startswith("[图片识别失败"):
                lines.append(desc)  # 大小超限跳过说明（非异常，已含原因）
            else:
                ok += 1
                lines.append(f"### {att.orig_name}\n{desc}")
        except Exception as exc:  # noqa: BLE001
            reason = f"{type(exc).__name__}: {str(exc)[:200]}"
            _log(f"识别失败 {att.orig_name}（已重试，继续处理其余图片）: {reason}")
            lines.append(f"[图片识别失败: {reason}；请让执行 agent 直接读取文件："
                         f"{att.local_path}]")
    if overflow > 0:
        lines.append(f"- 另有 {overflow} 张图片超出单条消息识别上限 "
                     f"{config.VISION_MAX_IMAGES} 张，未识别（文件仍在附件路径）")

    duration_ms = int((time.monotonic() - t0) * 1000)
    _log(f"识别完成：{ok}/{len(capped)} 成功，耗时 {duration_ms}ms，"
         f"model={config.VISION_MODEL or '(CLI 兜底 ' + config.VISION_FALLBACK_CLI + ')'}")
    if ok == 0:
        # 全部失败/跳过：仍注入提示，但保持轻量
        return ("[图片识别失败: 全部图片识别失败/跳过]\n" + "\n".join(lines)
                + f"\n（识别耗时 {duration_ms}ms）")
    return ("[图片内容识别]（自动，供理解图片用）：\n" + "\n".join(lines)
            + f"\n（识别耗时 {duration_ms}ms，识别结果供参考，最终以实际文件为准）")
