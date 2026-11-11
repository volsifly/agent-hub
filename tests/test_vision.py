# -*- coding: utf-8 -*-
"""识图能力自测：stub 视觉模型/CLI，覆盖五个场景（临时目录，不触碰真实数据）。

运行：.venv/bin/python tests/test_vision.py

用例：无附件 / 单图成功 / 多图部分失败 / 超大图跳过 / 视觉不可用降级。
"""
import asyncio
import sys
import tempfile
from dataclasses import dataclass
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))

import app.config as config  # noqa: E402

_TMP = Path(tempfile.mkdtemp(prefix="agent_hub_vision_test_"))
config.UPLOAD_DIR = _TMP / "uploads"
config.UPLOAD_DIR.mkdir(parents=True, exist_ok=True)
config.WORKSPACE_DIR = _TMP / "ws"
config.WORKSPACE_DIR.mkdir(parents=True, exist_ok=True)

from app import vision  # noqa: E402


@dataclass
class FakeAtt:
    token: str = "t"
    orig_name: str = "a.png"
    mime: str = "image/png"
    size: int = 0
    local_path: str = ""
    channel: str = "web"
    direction: str = "inbound"
    message_id: int | None = None


# 1x1 PNG（合法图片字节，走 base64 编码路径）
PNG_1PX = bytes.fromhex(
    "89504e470d0a1a0a0000000d49484452000000010000000108060000001f15c489"
    "0000000d4944415478da63fcffff3f0300050001a5f645400000000049454e44ae426082")

results: list[str] = []


def check(name: str, cond: bool, detail: str = "") -> None:
    results.append(f"{'PASS' if cond else 'FAIL'}  {name}  {detail}")
    if not cond:
        raise SystemExit("\n".join(results))


def make_image(name: str, data: bytes) -> FakeAtt:
    p = config.UPLOAD_DIR / name
    p.write_bytes(data)
    return FakeAtt(orig_name=name, mime="image/png", size=len(data), local_path=str(p))


async def main() -> None:
    # ---- 用例 0：无附件 → 空串，不调用视觉 ----
    calls = {"n": 0}

    async def stub_api(data, mime):
        calls["n"] += 1
        return "画面内容：测试图\n可见文字：HELLO\n风格配色：简洁黑白\n用途猜测：截图示例"

    config.VISION_ENABLED = True
    config.VISION_MODEL = "test-vision-model"
    config.VISION_API_KEY = "test-key"
    config.VISION_BASE_URL = ""
    config.VISION_MAX_IMAGES = 4
    config.VISION_MAX_IMAGE_MB = 0.001  # 1KB 上限（用例 4 用）
    orig_describe_via_api = vision._describe_via_api
    vision._describe_via_api = stub_api

    note = await vision.describe_attachments([])
    check("无附件 → 空串且不调用视觉", note == "" and calls["n"] == 0,
          f"note={note!r} calls={calls['n']}")

    # ---- 用例 1：单图成功（含无扩展名附件按 att.mime 透传） ----
    seen_mimes: list[str] = []

    async def stub_api_record_mime(data, mime):
        calls["n"] += 1
        seen_mimes.append(mime)
        return "画面内容：测试图\n可见文字：HELLO\n风格配色：简洁黑白\n用途猜测：截图示例"

    vision._describe_via_api = stub_api_record_mime
    att1 = make_image("one_no_ext", PNG_1PX)
    att1.mime = "image/jpeg"
    note = await vision.describe_attachments([att1])
    check("单图成功 → 注入 [图片内容识别] 与结构化描述且保留 att.mime",
          note.startswith("[图片内容识别]") and "画面内容" in note
          and "可见文字" in note and "HELLO" in note
          and "one_no_ext" in note and seen_mimes == ["image/jpeg"],
          f"len={len(note)} mimes={seen_mimes}")

    # ---- 用例 2a：单图瞬时失败 → 0.5s 重试一次后成功 ----
    calls["n"] = 0

    async def transient_api(data, mime):
        calls["n"] += 1
        if calls["n"] == 1:
            raise TimeoutError("首次超时（stub）")
        return "画面内容：重试成功\n可见文字：OK\n风格配色：绿\n用途猜测：测试"

    vision._describe_via_api = transient_api
    t_retry = asyncio.get_event_loop().time()
    note = await vision.describe_attachments([att1])
    elapsed = asyncio.get_event_loop().time() - t_retry
    check("单图首次失败 → 0.5s 重试一次成功",
          calls["n"] == 2 and "重试成功" in note and elapsed >= 0.45,
          f"calls={calls['n']} elapsed={elapsed:.2f}s")

    # ---- 用例 2b：多图部分失败（第二张重试后仍失败） ----
    async def second_always_fails_api(data, mime):
        calls["n"] += 1
        if calls["n"] >= 2:  # 第一张成功（1 次），第二张连续失败（第 2、3 次）
            raise TimeoutError("vision API 超时（stub）")
        return "画面内容：图X\n可见文字：无\n风格配色：蓝\n用途猜测：配图"

    vision._describe_via_api = second_always_fails_api
    calls["n"] = 0
    att2 = make_image("two.png", PNG_1PX)
    att3 = make_image("three.png", PNG_1PX)
    note = await vision.describe_attachments([att2, att3])
    check("多图部分失败 → 成功描述与 [图片识别失败: ...] 并存且失败图重试 1 次",
          calls["n"] == 3
          and note.startswith("[图片内容识别]")
          and "### two.png" in note and "画面内容：图X" in note
          and "[图片识别失败: TimeoutError:" in note and "three.png" in note,
          f"calls={calls['n']} note[:120]={note[:120]!r}")

    # ---- 用例 2c：多图上限 4 张 + 前 4 张全败时仍返回 [图片识别失败: 全部图片识别失败/跳过] ----
    async def always_fail_api(data, mime):
        calls["n"] += 1
        raise RuntimeError("API 500（stub）")

    five_imgs = [make_image(f"m{i}.png", PNG_1PX) for i in range(5)]
    vision._describe_via_api = stub_api
    calls["n"] = 0
    note = await vision.describe_attachments(five_imgs)
    check("多图上限 4 张 → 5 张仅识别前 4 张并注明溢出",
          calls["n"] == 4 and "另有 1 张图片超出单条消息识别上限 4 张" in note,
          f"calls={calls['n']}")

    vision._describe_via_api = always_fail_api
    calls["n"] = 0
    note = await vision.describe_attachments(five_imgs)
    check("5 张图前 4 张全败（含溢出提示）→ 注入头仍为 [图片识别失败: 全部图片识别失败/跳过]",
          calls["n"] == 8 and note.startswith("[图片识别失败: 全部图片识别失败/跳过]"),
          f"calls={calls['n']} head={note.splitlines()[0]!r}")

    # ---- 用例 3：超大图（> 上限且无 Pillow 可压时跳过）----
    config.VISION_MAX_IMAGE_MB = 5.0
    big = make_image("big.png", b"\x00" * (6 * 1024 * 1024))  # 6MB 假图
    try:
        import PIL  # noqa: F401
        has_pil = True
    except ImportError:
        has_pil = False
    vision._describe_via_api = stub_api
    calls["n"] = 0
    small = make_image("small.png", PNG_1PX)
    note = await vision.describe_attachments([big, small])
    if has_pil:
        check("超大图：Pillow 可用时压缩或跳过，不阻塞其它图片",
              "[图片识别失败:" in note or "small.png" in note,
              "has_pil=True")
    else:
        check("超大图 → [图片识别失败: ...已跳过] 说明，不影响后续图片",
              "[图片识别失败:" in note and "已跳过 big.png" in note
              and "small.png" in note and calls["n"] == 1,
              f"calls={calls['n']}")
    # 清理大文件
    (config.UPLOAD_DIR / "big.png").unlink(missing_ok=True)

    # ---- 用例 4：视觉不可用降级（开关关 / 未配置）----
    config.VISION_ENABLED = False
    note = await vision.describe_attachments([att1])
    check("开关关闭 → 空串（当前行为）", note == "")
    config.VISION_ENABLED = True
    config.VISION_MODEL = ""
    config.VISION_API_KEY = ""
    config.VISION_FALLBACK_CLI = ""
    note = await vision.describe_attachments([att1])
    check("视觉未配置 → 优雅降级为空串", note == "")

    # ---- 补充：CLI 兜底通道（真实 mock 子进程端到端验证 stdin 与退出码检查）----
    config.MOCK_AGENT_ENABLED = True
    config.VISION_FALLBACK_CLI = "mock"
    note = await vision.describe_attachments([att1])
    check("CLI 兜底通道真实子进程可用",
          note.startswith("[图片内容识别]") and "[mock] 执行完成" in note,
          f"len={len(note)}")
    config.MOCK_AGENT_ENABLED = False
    config.VISION_FALLBACK_CLI = ""

    vision._describe_via_api = orig_describe_via_api

    print("\n".join(results))
    print("\n全部通过。需真实识图时请配置环境变量：VISION_MODEL（多模态模型名，如 "
          "qwen-vl-max / gpt-4o-mini / glm-4v），可选 VISION_API_KEY、VISION_BASE_URL"
          "（留空复用 LLM_API_KEY / LLM_BASE_URL）；或 VISION_FALLBACK_CLI=claude 走本机兜底。"
          f"\n临时目录（可删）：{_TMP}")


asyncio.run(main())
