# -*- coding: utf-8 -*-
"""主对话多模态看图自测（纯本地离线，临时 DB/目录，不依赖外部网络）。

运行：.venv/bin/python tests/test_chat_multimodal.py

覆盖验证（对齐 AgentScope 2.0.11 官方规范）：
1. SDK 层按 AgentScope 2.0 规范构造 `UserMsg([DataBlock(URLSource("file:///...")), TextBlock])`，
   不在业务层手拼裸 dict 或全量读文件转 Base64Source；含中文/空格文件名与 image/jpg 别名自动规范化；
2. 协议层经 AgentScope 内置 OpenAI / DeepSeek / DashScope Formatter 序列化后，自动将 `file://` URI
   转为底层 `/chat/completions` 接口要求的 `image_url` data URI；
3. 多图顺序严格保持（最多 4 张按序进入 UserMsg.content，超出部分截断并在文本注明）；
4. 读取失败 / 空文件 / 超单图上限（20MB）不崩，降级为 `[图片读取失败: 原因，路径 ...]` 文本占位；
5. `_build_model` 按 AgentScope `ModelCard` 同步 `input_types`：`deepseek-flash` 原生放行图片，
   已知纯文本模型 `deepseek-chat` 由 `Agent._reply` 零报错原生降级保留 `file://` 路径，
   未知自定义模型若遇远端 400 不支持多模态则自动降级重试一次纯文本（附图片路径），不阻塞事件流；
6. 主链路与独立视觉模型 app.vision.describe_attachments 共存：识图在事件进主流程前
   往附件写中文描述/降级占位，不影响对话模型收到的多模态消息（该链路单独由 test_vision.py 覆盖）。
"""
import asyncio
import base64
import sys
import tempfile
from dataclasses import dataclass
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))

import app.config as config  # noqa: E402

_TMP = Path(tempfile.mkdtemp(prefix="agent_hub_chat_mm_test_"))
config.DATA_DIR = _TMP
config.DB_PATH = _TMP / "test.sqlite3"
config.UPLOAD_DIR = _TMP / "uploads"
config.MEDIA_DIR = _TMP / "media"
config.WECHAT_MEDIA_DIR = _TMP / "media" / "wechat"
config.WORKSPACE_DIR = _TMP / "ws"
config.MEMORY_PATH = _TMP / "memory.md"
config.AGENTS_MD_PATH = _TMP / "AGENTS.md"
config.CUSTOM_SKILLS_DIR = _TMP / "skills"
for _d in (config.UPLOAD_DIR, config.MEDIA_DIR, config.WECHAT_MEDIA_DIR, config.WORKSPACE_DIR):
    _d.mkdir(parents=True, exist_ok=True)

from agentscope.formatter import (  # noqa: E402
    DashScopeChatFormatter,
    DeepSeekChatFormatter,
    OpenAIChatFormatter,
)
from agentscope.message import DataBlock, TextBlock, URLSource  # noqa: E402
from agentscope.model import ChatModelBase, ChatResponse  # noqa: E402

from app import db, io_layers, orchestrator, pipeline, vision  # noqa: E402

db.init_db()


@dataclass
class FakeAtt:
    token: str = "tok"
    orig_name: str = "img.jpg"
    mime: str = "image/jpeg"
    size: int = 0
    local_path: str = ""
    channel: str = "wechat"
    direction: str = "inbound"
    message_id: int | None = None


# 最小合法图片头字节（附加序号 payload 以便逐张校验顺序与完整性）
JPEG_HEAD = b"\xff\xd8\xff\xe0\x00\x10JFIF\x00"
PNG_1PX = bytes.fromhex(
    "89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c489"
    "0000000d4944415478da63fcffff3f0300050001a5f645400000000049454e44ae426082"
)

results: list[str] = []


def check(name: str, cond: bool, detail: str = "") -> None:
    line = f"{'PASS' if cond else 'FAIL'}  {name}" + (f"  ({detail})" if detail else "")
    results.append(line)
    if not cond:
        print("\n".join(results))
        raise SystemExit(1)


def write_att(filename: str, payload: bytes, mime: str = "image/jpeg",
              channel: str = "wechat") -> FakeAtt:
    p = config.MEDIA_DIR / filename
    p.write_bytes(payload)
    return FakeAtt(
        token=f"tok_{filename}",
        orig_name=filename,
        mime=mime,
        size=len(payload),
        local_path=str(p),
        channel=channel,
    )


class StubChatModel(ChatModelBase):
    """不联网的本地测试对话模型：记录每次格式化后的 wire messages，按策略返回或抛错。"""

    def __init__(self, handler, formatter=None):
        super().__init__(
            credential=None,
            model="stub-chat-model",
            parameters=None,
            stream=False,
            max_retries=0,
            retry_delay=0.01,
        )
        self._handler = handler
        self.formatter = formatter or OpenAIChatFormatter()

    @classmethod
    def _get_retryable_exceptions(cls):
        return ()

    async def _call_api(self, model_name, messages, tools=None, tool_choice=None, **kwargs):
        formatted = await self.formatter.format(messages)
        reply_text = await self._handler(formatted, messages)
        return ChatResponse(content=[TextBlock(text=reply_text)], is_last=True)


async def main() -> None:
    # 固定为「未配置视觉模型」，保证默认检查可重复、不依赖本机 .env
    config.VISION_BASE_URL = ""
    config.VISION_API_KEY = ""
    config.VISION_MODEL = ""
    # 0. 默认配置检查：CHAT_VISION_ENABLED 默认开启；独立视觉模型总开关默认开启，
    #    但三项 VISION_* 凭据未配置时 vision_configured() 为 False（功能自动禁用）
    check(
        "默认配置：CHAT_VISION_ENABLED=True 且独立视觉模型未配置时自动禁用",
        config.CHAT_VISION_ENABLED is True
        and config.CHAT_VISION_MAX_IMAGES == 4
        and config.VISION_ENABLED is True
        and config.vision_configured() is False,
        f"chat_vision={config.CHAT_VISION_ENABLED} max={config.CHAT_VISION_MAX_IMAGES} "
        f"vision_enabled={config.VISION_ENABLED} vision_configured={config.vision_configured()}",
    )

    # 1. SDK 层 DataBlock(URLSource("file:///...")) + 三种 provider formatter 格式验证
    img_bytes = JPEG_HEAD + b"SINGLE_WECHAT_IMG"
    att_jpg = write_att("微信截图 1.jpg", img_bytes, mime="image/jpg", channel="wechat")
    prep = orchestrator.prepare_multimodal_user_msg("请看这张报错截图", [att_jpg])
    expected_uri = Path(att_jpg.local_path).resolve().as_uri()
    expected_b64 = base64.b64encode(img_bytes).decode("ascii")
    expected_wire_url = f"data:image/jpeg;base64,{expected_b64}"

    check(
        "SDK 层构造符合 AgentScope 2.0 规范：DataBlock(URLSource(file://...)) + TextBlock 且 image/jpg 规范化为 image/jpeg",
        prep.has_images is True
        and prep.image_count == 1
        and isinstance(prep.content, list)
        and len(prep.content) == 2
        and isinstance(prep.content[0], DataBlock)
        and isinstance(prep.content[0].source, URLSource)
        and str(prep.content[0].source.url) == expected_uri
        and prep.content[0].source.media_type == "image/jpeg"
        and isinstance(prep.content[1], TextBlock)
        and prep.content[1].text == "请看这张报错截图",
        f"uri={expected_uri}",
    )

    for fmt_name, fmt in (
        ("OpenAI", OpenAIChatFormatter()),
        ("DeepSeek(deepseek-flash)", DeepSeekChatFormatter(
            input_types=["text/plain", "image/jpeg", "image/png", "image/gif", "image/webp"]
        )),
        ("DashScope", DashScopeChatFormatter()),
    ):
        wire = await fmt.format([prep.user_msg])
        wire_content = wire[0]["content"]
        check(
            f"{fmt_name} formatter 自动将本地 file:// URLSource 转为标准 API messages[0].content",
            isinstance(wire_content, list)
            and len(wire_content) == 2
            and wire_content[0] == {"type": "image_url", "image_url": {"url": expected_wire_url}}
            and wire_content[1] == {"type": "text", "text": "请看这张报错截图"},
        )

    # 验证微信/钉钉无扩展名 .bin + application/octet-stream 文件头自动嗅探，以及非图片过滤
    att_bin = write_att("media_no_ext.bin", PNG_1PX, mime="application/octet-stream")
    att_txt = write_att("readme.txt", b"just plain text", mime="text/plain")
    prep_bin = orchestrator.prepare_multimodal_user_msg("混合附件", [att_txt, att_bin])
    check(
        ".bin 图片按文件头嗅探为 image/png（URLSource），非图片 .txt 不混入 DataBlock",
        prep_bin.has_images is True
        and prep_bin.image_count == 1
        and isinstance(prep_bin.content[0], DataBlock)
        and isinstance(prep_bin.content[0].source, URLSource)
        and prep_bin.content[0].source.media_type == "image/png",
    )

    # 2. 多图顺序严格保持 + 超过 4 张自动截断并注明
    five_atts = []
    five_uris = []
    for idx in range(5):
        raw_i = JPEG_HEAD + f"ORDER_MARKER_{idx}".encode("ascii")
        att_i = write_att(f"seq_{idx}.jpg", raw_i, mime="image/jpeg", channel="dingtalk")
        five_atts.append(att_i)
        five_uris.append(Path(att_i.local_path).resolve().as_uri())

    prep_multi = orchestrator.prepare_multimodal_user_msg("按顺序对比这几张图", five_atts)
    actual_uris = [
        str(blk.source.url)
        for blk in prep_multi.content
        if isinstance(blk, DataBlock) and isinstance(blk.source, URLSource)
    ]
    text_part = prep_multi.content[-1].text if isinstance(prep_multi.content[-1], TextBlock) else ""
    check(
        "多图顺序与上限：5 张图严格按 0→1→2→3 顺序放入前 4 张 DataBlock，第 5 张截断并在文本注明",
        prep_multi.has_images is True
        and prep_multi.image_count == 4
        and prep_multi.overflow_count == 1
        and actual_uris == five_uris[:4]
        and isinstance(prep_multi.content[-1], TextBlock)
        and "共 5 张图片" in text_part
        and "前 4 张" in text_part
        and "其余 1 张已截断" in text_part,
        f"count={prep_multi.image_count} overflow={prep_multi.overflow_count}",
    )

    # 3. 读文件失败 / 空文件 / 超过单图上限 -> 降级为 `[图片读取失败: 原因，路径 ...]` 文本占位
    missing_path = str(config.MEDIA_DIR / "not_exists_999.jpg")
    att_missing = FakeAtt(
        token="tok_miss", orig_name="not_exists_999.jpg",
        mime="image/jpeg", size=100, local_path=missing_path,
    )
    att_empty = write_att("empty.png", b"", mime="image/png")

    orig_max_mb = config.CHAT_VISION_MAX_IMAGE_MB
    config.CHAT_VISION_MAX_IMAGE_MB = 0.001  # 设为约 1KB 触发超限分支，免写 20MB 大临时文件
    att_oversize = write_att("oversize.jpg", JPEG_HEAD + b"X" * 4096, mime="image/jpeg")

    prep_partial_fail = orchestrator.prepare_multimodal_user_msg(
        "部分图片损坏测试", [att_missing, att_jpg, att_empty, att_oversize]
    )
    config.CHAT_VISION_MAX_IMAGE_MB = orig_max_mb

    partial_text = prep_partial_fail.content[-1].text
    check(
        "读取失败/空文件/超限不崩溃：好图正常进 DataBlock(URLSource)，坏图降级为 `[图片读取失败: ...，路径 ...]`",
        prep_partial_fail.has_images is True
        and prep_partial_fail.image_count == 1
        and isinstance(prep_partial_fail.content[0], DataBlock)
        and str(prep_partial_fail.content[0].source.url) == expected_uri
        and len(prep_partial_fail.failed_notes) == 3
        and "[图片读取失败:" in partial_text
        and f"路径 {missing_path}]" in partial_text
        and f"路径 {att_empty.local_path}]" in partial_text
        and f"路径 {att_oversize.local_path}]" in partial_text,
        f"failed={len(prep_partial_fail.failed_notes)}",
    )

    prep_all_fail = orchestrator.prepare_multimodal_user_msg("单张丢失图测试", [att_missing])
    check(
        "全部图片读取失败时自动退回纯文本消息（附 `[图片读取失败: ...，路径 ...]`）继续对话",
        prep_all_fail.has_images is False
        and isinstance(prep_all_fail.content, str)
        and "[图片读取失败:" in prep_all_fail.content
        and f"路径 {missing_path}]" in prep_all_fail.content,
    )

    # 4. 主链路端到端验证（pipeline -> orchestrator）：
    #    4a) 独立视觉模型 app.vision.describe_attachments 在事件进主流程前被调用，
    #        但它只往附件写中文描述/降级占位，不影响对话模型收到的多模态消息；
    #    4b) 已知纯文本模型（formatter 仅支持 text/plain）由 AgentScope Agent 原生零报错降级保留 file:// 路径；
    #    4c) 未知自定义端点若报 400 invalid content type 自动降级纯文本（附路径）重试成功。
    orig_build_model = orchestrator._build_model
    orig_llm_cfg = config.llm_configured
    orig_vision_desc = vision.describe_attachments

    # 独立识图链路由 tests/test_vision.py 单独覆盖；此处 stub 成 no-op，
    # 专注验证 CHAT_VISION 多模态消息构造，并确认两条链路共存互不干扰。
    async def noop_vision_call(atts, channel=""):
        return None

    vision.describe_attachments = noop_vision_call
    config.llm_configured = lambda: True

    try:
        # 4a) 支持多模态的对话模型：一次成功
        seen_calls_ok: list[tuple[list[dict], list]] = []

        async def ok_mm_handler(formatted_msgs, raw_msgs):
            seen_calls_ok.append((formatted_msgs, raw_msgs))
            return "本姑娘直接看清啦：截图里是登录页报错 E1001。"

        orchestrator._build_model = lambda multimodal=False: StubChatModel(ok_mm_handler)

        saved_wx = io_layers.save_upload(
            JPEG_HEAD + b"REAL_WX_PAYLOAD", "wx_err.jpg",
            channel="wechat", mime="image/jpeg", directory=config.WECHAT_MEDIA_DIR,
        )
        emitted_events: list[tuple[str, dict]] = []

        async def collect_emit(ev: str, payload: dict) -> None:
            emitted_events.append((ev, payload))

        u_id, r_id = await pipeline.handle_user_message(
            "default", "帮我看下这张微信截图报什么错",
            emit=collect_emit, attachment_tokens=[saved_wx.token], channel="wechat",
        )
        raw_user_msg = [m for m in seen_calls_ok[0][1] if m.role == "user"][0]
        user_wire_msg = [m for m in seen_calls_ok[0][0] if m["role"] == "user"][0]
        reply_row = db.get_message(r_id)
        check(
            "主链路直接多模态：Agent 收到 DataBlock(URLSource)，Formatter 产出标准 wire 格式（独立识图链路共存）",
            len(seen_calls_ok) == 1
            and isinstance(raw_user_msg.content[0], DataBlock)
            and isinstance(raw_user_msg.content[0].source, URLSource)
            and isinstance(user_wire_msg["content"], list)
            and user_wire_msg["content"][0]["type"] == "image_url"
            and user_wire_msg["content"][0]["image_url"]["url"].startswith("data:image/jpeg;base64,")
            and user_wire_msg["content"][1]["type"] == "text"
            and "帮我看下这张微信截图报什么错" in user_wire_msg["content"][1]["text"]
            and reply_row is not None and "E1001" in reply_row["content"],
            f"calls={len(seen_calls_ok)}",
        )

        # 4b) AgentScope 原生纯文本模型降级（如 deepseek-chat，formatter.input_types=['text/plain']）：
        #     Agent._reply 自动将 DataBlock(URLSource("file:///...")) 转为保留 file:// 路径的文本，一次成功不撞 400
        seen_native_dg: list[list[dict]] = []

        async def native_dg_handler(formatted_msgs, raw_msgs):
            seen_native_dg.append(formatted_msgs)
            return "纯文本模型已通过 AgentScope 原生降级拿到 file:// 路径。"

        orchestrator._build_model = lambda multimodal=False: StubChatModel(
            native_dg_handler, formatter=DeepSeekChatFormatter(input_types=["text/plain"])
        )
        saved_native = io_layers.save_upload(
            PNG_1PX, "native_dg.png",
            channel="dingtalk", mime="image/png", directory=config.MEDIA_DIR,
        )
        _, native_reply_id = await pipeline.handle_user_message(
            "default", "纯文本模型原生降级测试",
            attachment_tokens=[saved_native.token], channel="dingtalk",
        )
        # 跨轮记忆启用后历史消息会先于本轮输入进入模型上下文，因此按内容匹配本轮
        # 多模态输入（原生降级后含 file:// URI 的用户消息），不依赖消息位置
        native_ok = any(
            m["role"] == "user" and isinstance(m["content"], str)
            and Path(saved_native.local_path).resolve().as_uri() in m["content"]
            for m in seen_native_dg[0]
        )
        check(
            "已知纯文本模型由 AgentScope 原生将 DataBlock(URLSource) 零报错降级为含 file:// 的提示文本",
            len(seen_native_dg) == 1 and native_ok,
        )

        # 4c) 未知端点不支持多模态（首次调用报 400 invalid content type）→ 自动降级纯文本重试一次
        seen_calls_fb: list[tuple[bool, list[dict]]] = []

        def build_text_only_endpoint_model(multimodal: bool = False):
            async def text_only_handler(formatted_msgs, raw_msgs):
                seen_calls_fb.append((multimodal, formatted_msgs))
                for m in formatted_msgs:
                    if isinstance(m.get("content"), list) and any(
                        b.get("type") == "image_url" for b in m["content"]
                    ):
                        err = RuntimeError(
                            "Error code: 400 - {'error': {'message': "
                            "'Invalid content type. image_url is not supported by this model'}}"
                        )
                        err.status_code = 400  # type: ignore[attr-defined]
                        raise err
                return "当前对话模型不支持直接看图，已收到本地路径，可派发 CLI agent 读取。"

            fmt = (
                DeepSeekChatFormatter(input_types=["text/plain", "image/*"])
                if multimodal else DeepSeekChatFormatter()
            )
            return StubChatModel(text_only_handler, formatter=fmt)

        orchestrator._build_model = build_text_only_endpoint_model
        emitted_fb: list[tuple[str, dict]] = []

        async def collect_fb_emit(ev: str, payload: dict) -> None:
            emitted_fb.append((ev, payload))

        saved_dd = io_layers.save_upload(
            PNG_1PX, "dd_shot.png",
            channel="dingtalk", mime="image/png", directory=config.MEDIA_DIR,
        )
        _, fb_reply_id = await pipeline.handle_user_message(
            "default", "看看钉钉发来的截图",
            emit=collect_fb_emit, attachment_tokens=[saved_dd.token], channel="dingtalk",
        )
        fb_reply_row = db.get_message(fb_reply_id)
        # 跨轮记忆启用后按内容匹配降级重试消息（含图片路径与降级提示），不依赖消息位置
        fb_retry_ok = any(
            m["role"] == "user" and isinstance(m["content"], str)
            and saved_dd.local_path in m["content"] and "[多模态降级提示:" in m["content"]
            for m in seen_calls_fb[1][1]
        )
        fb_event_names = [e[0] for e in emitted_fb]

        check(
            "未知端点报 400 不支持多模态时自动降级：重试一次纯文本（含图片本地路径），事件流不中断",
            len(seen_calls_fb) == 2
            and seen_calls_fb[0][0] is True
            and seen_calls_fb[1][0] is False
            and fb_retry_ok
            and "multimodal_fallback" in fb_event_names
            and fb_reply_row is not None
            and "已收到本地路径" in fb_reply_row["content"],
            f"calls={len(seen_calls_fb)} events={fb_event_names}",
        )

        # 4d) CHAT_VISION_ENABLED=False 开关关闭时直接走纯文本（附本地路径），不注入 DataBlock
        config.CHAT_VISION_ENABLED = False
        seen_disabled: list[tuple[bool, list[dict]]] = []

        def build_disabled_check_model(multimodal: bool = False):
            async def handler(formatted_msgs, raw_msgs):
                seen_disabled.append((multimodal, formatted_msgs))
                return "开关关闭纯文本回复"
            return StubChatModel(handler, formatter=DeepSeekChatFormatter())

        orchestrator._build_model = build_disabled_check_model
        saved_dd_off = io_layers.save_upload(
            PNG_1PX, "dd_off.png",
            channel="dingtalk", mime="image/png", directory=config.MEDIA_DIR,
        )
        await pipeline.handle_user_message(
            "default", "开关关闭测试",
            attachment_tokens=[saved_dd_off.token], channel="dingtalk",
        )
        config.CHAT_VISION_ENABLED = True
        # 跨轮记忆启用后按内容匹配纯文本输入（含图片本地路径），不依赖消息位置
        disabled_ok = any(
            m["role"] == "user" and isinstance(m["content"], str)
            and saved_dd_off.local_path in m["content"]
            for m in seen_disabled[0][1]
        )
        check(
            "CHAT_VISION_ENABLED=false 时不注入 DataBlock，直接以纯文本+路径调用对话模型",
            len(seen_disabled) == 1
            and seen_disabled[0][0] is False
            and disabled_ok
            and not any(
                isinstance(m.get("content"), list)
                and any(b.get("type") == "image_url" for b in m["content"])
                for m in seen_disabled[0][1]),
        )
    finally:
        orchestrator._build_model = orig_build_model
        config.llm_configured = orig_llm_cfg
        vision.describe_attachments = orig_vision_desc

    # 5. 验证 _build_model 的 ModelCard 同步与自定义模型兜底逻辑
    orig_prov, orig_key, orig_mod, orig_base = (
        config.LLM_PROVIDER, config.LLM_API_KEY, config.LLM_MODEL, config.LLM_BASE_URL
    )
    try:
        config.LLM_API_KEY = "dummy-key-offline"
        config.LLM_BASE_URL = "http://127.0.0.1:9/v1"

        # 5a) 命中内置 ModelCard：deepseek-flash 同步官方支持图片类型；deepseek-chat 保持纯文本
        config.LLM_PROVIDER = "deepseek"
        config.LLM_MODEL = "deepseek-flash"
        m_ds_flash = orchestrator._build_model(multimodal=True)
        check(
            "_build_model 命中内置 ModelCard(deepseek-flash) 同步支持 image/jpeg,png,gif,webp",
            "image/jpeg" in m_ds_flash.formatter.supported_input_media_types
            and "image/png" in m_ds_flash.formatter.supported_input_media_types,
            f"media={m_ds_flash.formatter.supported_input_media_types}",
        )

        config.LLM_MODEL = "deepseek-chat"
        m_ds_chat = orchestrator._build_model(multimodal=True)
        check(
            "_build_model 命中内置纯文本 ModelCard(deepseek-chat) 不盲发图片（交由 Agent 原生降级）",
            m_ds_chat.formatter.supported_input_media_types == [],
            f"media={m_ds_chat.formatter.supported_input_media_types}",
        )

        # 5b) 未命中内置 ModelCard 的自定义模型名：三种 provider 在 multimodal=True 下均放行 image/*
        config.LLM_MODEL = "custom-unlisted-vl-model"
        for prov in ("openai_compatible", "deepseek", "dashscope"):
            config.LLM_PROVIDER = prov
            m_mm = orchestrator._build_model(multimodal=True)
            media_types = m_mm.formatter.supported_input_media_types
            check(
                f"_build_model 自定义模型 provider={prov} 支持 image/* 且应用超时配置",
                "image/*" in media_types
                and m_mm.client_kwargs.get("timeout") == float(config.CHAT_VISION_TIMEOUT_SECONDS),
                f"media={media_types} client_kwargs={m_mm.client_kwargs}",
            )
    finally:
        config.LLM_PROVIDER, config.LLM_API_KEY, config.LLM_MODEL, config.LLM_BASE_URL = (
            orig_prov, orig_key, orig_mod, orig_base
        )

    print("\n".join(results))
    print(f"\n全部通过（共 {len(results)} 项检查）。临时目录（可删）：{_TMP}")


if __name__ == "__main__":
    asyncio.run(main())
