# -*- coding: utf-8 -*-
"""图片理解自测：stub 视觉模型 API，覆盖启用/未配置/多图/超限/格式/失败/超时/降级。

运行：.venv/bin/python tests/test_vision.py
临时目录，不触碰真实 data/；不调用任何真实视觉模型端点。
"""
import asyncio
import sys
import tempfile
from dataclasses import dataclass
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))

import app.config as config  # noqa: E402
from app import io_layers, vision  # noqa: E402

_TMP = Path(tempfile.mkdtemp(prefix="agent_hub_vision_test_"))

# 1x1 合法 PNG（走真实文件读取 + base64 编码路径）
PNG_1PX = bytes.fromhex(
    "89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c489"
    "0000000d4944415478da63fcffff3f0300050001a5f645400000000049454e44ae426082")

DESC = ("画面内容：登录页截图，含用户名输入框与登录按钮\n"
        "可见文字：Error 500: Internal Server Error；表格：Q1 营收 120 万\n"
        "风格配色：简洁蓝白\n"
        "用途猜测：报错排查")

results: list[str] = []


def check(name: str, cond: bool, detail: str = "") -> None:
    results.append(f"{'PASS' if cond else 'FAIL'}  {name}  {detail}")
    if not cond:
        raise SystemExit("\n".join(results))


@dataclass
class FakeAtt:
    orig_name: str = "a.png"
    mime: str = "image/png"
    size: int = 0
    local_path: str = ""
    channel: str = "wechat"
    vision_description: str = ""
    direction: str = "inbound"
    message_id: int | None = None
    token: str = "t"


def make_image(name: str, *, channel: str = "wechat", data: bytes = PNG_1PX,
               mime: str = "image/png") -> FakeAtt:
    p = _TMP / name
    p.write_bytes(data)
    return FakeAtt(orig_name=name, mime=mime, size=len(data),
                   local_path=str(p), channel=channel)


async def main() -> None:
    calls = {"n": 0}

    async def stub_ok(mime, b64):
        calls["n"] += 1
        assert b64 and mime.startswith("image/")
        return DESC

    orig_call = vision._call_vision_api
    vision._call_vision_api = stub_ok

    # 配置齐全
    config.VISION_ENABLED = True
    config.VISION_BASE_URL = "https://example.invalid/v1"
    config.VISION_API_KEY = "test-key"
    config.VISION_MODEL = "test-vl"
    config.VISION_MAX_IMAGE_MB = 20.0
    config.VISION_TIMEOUT_SECONDS = 60.0

    # 0：无附件 → 不调用、无副作用
    await vision.describe_attachments([])
    check("无附件 → 不调用视觉", calls["n"] == 0)

    # 1：非目标渠道 / 非图片附件 → 原样不动（不改文件消息逻辑）
    web = make_image("web.png", channel="web")
    pdf = FakeAtt(orig_name="report.pdf", mime="application/pdf", size=10,
                  local_path=str(_TMP / "report.pdf"), channel="dingtalk")
    await vision.describe_attachments([web, pdf])
    check("web 渠道与非图片附件不处理",
          web.vision_description == "" and pdf.vision_description == ""
          and calls["n"] == 0)

    # 2：单图成功 → 描述写入附件，且由 attachment_section 注入任务正文
    att = make_image("one.png")
    await vision.describe_attachments([att], channel="wechat")
    section = io_layers.attachment_section([att])
    check("单图成功 → 结构化中文描述写入并注入上下文",
          calls["n"] == 1 and "画面内容" in att.vision_description
          and "Error 500" in att.vision_description and "Q1 营收" in att.vision_description
          and "图片识别（自动）" in section and "Error 500" in section)

    # 3：多图逐张、按顺序拼接
    calls["n"] = 0
    a1, a2, a3 = (make_image(f"m{i}.png") for i in range(1, 4))
    await vision.describe_attachments([a1, a2, a3])
    section = io_layers.attachment_section([a1, a2, a3])
    check("多图逐张识别并按顺序拼接",
          calls["n"] == 3
          and all("画面内容" in a.vision_description for a in (a1, a2, a3))
          and section.index("m1.png") < section.index("m2.png") < section.index("m3.png"))

    # 4：单图超上限 → 降级占位、不调用 API
    config.VISION_MAX_IMAGE_MB = 0.001  # 1KB
    big = make_image("big.png", data=b"\x00" * (2 * 1024))
    calls["n"] = 0
    await vision.describe_attachments([big])
    check("单图超大小上限 → 降级占位且不调用",
          big.vision_description.startswith("识别失败:")
          and "超过单图上限" in big.vision_description and calls["n"] == 0)
    config.VISION_MAX_IMAGE_MB = 20.0
    (_TMP / "big.png").unlink(missing_ok=True)

    # 5：格式不支持 → 降级占位、不调用 API
    tiff = make_image("x.tiff", mime="image/tiff")
    calls["n"] = 0
    await vision.describe_attachments([tiff])
    check("不支持格式 → 降级占位且不调用",
          tiff.vision_description.startswith("识别失败:")
          and "不支持的图片格式" in tiff.vision_description and calls["n"] == 0)

    # 6：识别失败 → 降级占位、不抛出
    async def stub_fail(mime, b64):
        calls["n"] += 1
        raise RuntimeError("API 500（stub）")

    vision._call_vision_api = stub_fail
    fail = make_image("fail.png")
    await vision.describe_attachments([fail])
    check("识别失败 → 降级占位且不抛出",
          fail.vision_description.startswith("识别失败: RuntimeError"))

    # 7：识别超时 → 降级占位、不抛出
    async def stub_timeout(mime, b64):
        calls["n"] += 1
        await asyncio.sleep(0.2)
        return DESC

    config.VISION_TIMEOUT_SECONDS = 0.01
    vision._call_vision_api = stub_timeout
    slow = make_image("slow.png")
    await vision.describe_attachments([slow])
    check("识别超时 → 降级占位且不抛出",
          slow.vision_description.startswith("识别失败:"))
    config.VISION_TIMEOUT_SECONDS = 60.0

    # 8：多图部分失败互不影响
    calls["n"] = 0

    async def stub_partial(mime, b64):
        calls["n"] += 1
        if calls["n"] == 2:
            raise RuntimeError("第二张失败（stub）")
        return DESC

    vision._call_vision_api = stub_partial
    p1, p2 = make_image("p1.png"), make_image("p2.png")
    await vision.describe_attachments([p1, p2])
    check("多图部分失败 → 成功描述与失败占位并存",
          "画面内容" in p1.vision_description
          and p2.vision_description.startswith("识别失败:"))

    # 9：未配置 → 自动禁用、不调用、注入占位文本、绝不抛异常
    vision._call_vision_api = stub_ok
    config.VISION_MODEL = ""
    calls["n"] = 0
    unc = make_image("unc.png")
    await vision.describe_attachments([unc])
    check("未配置视觉模型 → 自动禁用 + 降级占位",
          vision.vision_configured() is False and calls["n"] == 0
          and unc.vision_description.startswith("识别失败: 未配置视觉模型"))

    # 10：总开关关闭 → 同样自动禁用
    config.VISION_MODEL = "test-vl"
    config.VISION_ENABLED = False
    off = make_image("off.png")
    await vision.describe_attachments([off])
    check("AGENT_HUB_VISION 关闭 → 自动禁用 + 降级占位",
          off.vision_description.startswith("识别失败: 未配置视觉模型"))

    vision._call_vision_api = orig_call
    print("\n".join(results))
    print(f"\n全部通过。临时目录（可删）：{_TMP}")


asyncio.run(main())
