# -*- coding: utf-8 -*-
"""运行时可变设置：data/settings.json 持久化，保存后即时覆盖 config 模块全局值。

优先级：settings.json > .env > 代码默认值。settings.json 只存显式保存过的字段。
敏感字段（api_key / app_secret）在文件里明文落盘（权限 0600），但 API 层永不回传明文：
读取接口把敏感字段置 None 并附 `<field>_set` 布尔；保存时敏感字段留空 = 保持原值。

生效说明：LLM / 行为类配置即时生效（调用方都经 config.X 属性读取）；
钉钉通道由 server 在保存后自动重连（stop → 重置 enabled → start），无需重启。
"""
import json
import os
from typing import Any

from . import config

# 敏感字段：读取时掩码，保存时留空表示保持原值
SECRET_KEYS = {"llm.api_key", "dingtalk.app_secret", "vision.api_key"}

LLM_PROVIDERS = ("openai_compatible", "deepseek", "dashscope")


def _http_url_validator(label: str):
    def _check(v: str) -> str | None:
        if not v:
            return None
        if not v.startswith(("http://", "https://")):
            return f"{label} 须以 http:// 或 https:// 开头"
        return None
    return _check


# 字段注册表：(json_key, config 属性名, 类型, 默认值, 校验函数)
# 校验函数返回 None 表示合法，否则返回错误文案
FIELDS: list[tuple[str, str, type, Any, Any]] = [
    # ---- 调度 LLM ----
    ("llm.provider", "LLM_PROVIDER", str, "openai_compatible",
     lambda v: None if v in LLM_PROVIDERS else f"provider 须为 {' / '.join(LLM_PROVIDERS)}"),
    ("llm.model", "LLM_MODEL", str, "", None),
    ("llm.api_key", "LLM_API_KEY", str, "", None),
    ("llm.base_url", "LLM_BASE_URL", str, "", _http_url_validator("base_url")),
    ("llm.temperature", "LLM_TEMPERATURE", float, None,
     lambda v: None if v is None or 0 <= v <= 2 else "temperature 须在 0 ~ 2 之间"),
    # ---- 钉钉 ----
    ("dingtalk.enabled", "DINGTALK_ENABLED", bool, True, None),
    ("dingtalk.app_key", "DINGTALK_APP_KEY", str, "", None),
    ("dingtalk.app_secret", "DINGTALK_APP_SECRET", str, "", None),
    ("dingtalk.robot_code", "DINGTALK_ROBOT_CODE", str, "", None),
    # ---- 对话多模态看图（主链路） ----
    ("chat_vision.enabled", "CHAT_VISION_ENABLED", bool, True, None),
    ("chat_vision.max_images", "CHAT_VISION_MAX_IMAGES", int, 4,
     lambda v: None if 1 <= v <= 10 else "max_images 须在 1 ~ 10"),
    ("chat_vision.max_image_mb", "CHAT_VISION_MAX_IMAGE_MB", float, 20.0,
     lambda v: None if 0.1 <= v <= 50 else "max_image_mb 须在 0.1 ~ 50"),
    ("chat_vision.timeout_seconds", "CHAT_VISION_TIMEOUT_SECONDS", float, 60.0,
     lambda v: None if 1 <= v <= 600 else "超时须在 1 ~ 600 秒"),
    # ---- 独立视觉模型识图（三项配置齐全才启用；未配置自动禁用） ----
    ("vision.enabled", "VISION_ENABLED", bool, True, None),
    ("vision.model", "VISION_MODEL", str, "", None),
    ("vision.api_key", "VISION_API_KEY", str, "", None),
    ("vision.base_url", "VISION_BASE_URL", str, "", _http_url_validator("vision base_url")),
    ("vision.max_image_mb", "VISION_MAX_IMAGE_MB", float, 20.0,
     lambda v: None if 0.1 <= v <= 50 else "max_image_mb 须在 0.1 ~ 50"),
    ("vision.timeout_seconds", "VISION_TIMEOUT_SECONDS", float, 60.0,
     lambda v: None if 1 <= v <= 600 else "超时须在 1 ~ 600 秒"),
    # ---- 调度行为 ----
    ("behavior.cli_timeout_seconds", "CLI_TIMEOUT_SECONDS", int, 600,
     lambda v: None if v >= 1 else "超时须为正整数秒"),
    ("behavior.context_message_limit", "CONTEXT_MESSAGE_LIMIT", int, 12,
     lambda v: None if v >= 1 else "上下文条数须为正整数"),
    ("behavior.history_injection_enabled", "HISTORY_INJECTION_ENABLED", bool, True, None),
    ("behavior.history_injection_max_messages", "HISTORY_INJECTION_MAX_MESSAGES", int, 30,
     lambda v: None if 1 <= v <= 200 else "注入条数须在 1 ~ 200"),
    ("behavior.history_auto_context_enabled", "HISTORY_AUTO_CONTEXT_ENABLED", bool, True, None),
    ("behavior.history_auto_context_max_messages", "HISTORY_AUTO_CONTEXT_MAX_MESSAGES", int, 30,
     lambda v: None if 1 <= v <= 200 else "跨轮记忆条数须在 1 ~ 200"),
    ("behavior.agent_profile_survey_hours", "AGENT_PROFILE_SURVEY_HOURS", float, 24.0,
     lambda v: None if v >= 0.5 else "摸底间隔须 ≥ 0.5 小时"),
    ("behavior.session_reuse_days", "CLI_SESSION_REUSE_DAYS", float, 7.0,
     lambda v: None if v >= 0 else "session 复用天数须 ≥ 0（0 表示永不按过期丢弃）"),
]

_FIELDS_BY_KEY = {f[0]: f for f in FIELDS}


def _cast(value: Any, typ: type):
    """宽松类型转换：bool 接受 true/1/yes；数字转换失败抛 ValueError 由上层兜。"""
    if typ is bool:
        if isinstance(value, bool):
            return value
        return str(value).strip().lower() in {"1", "true", "yes", "on"}
    if typ is int:
        return int(float(value))  # 允许 "600" / 600.0
    if typ is float:
        return float(value)
    if value is None:
        return ""
    return str(value).strip()


def _validate(key: str, value: Any) -> str | None:
    spec = _FIELDS_BY_KEY.get(key)
    if not spec:
        return f"未知配置项：{key}"
    check = spec[4]
    return check(value) if check else None


def _flatten(data: dict) -> dict[str, Any]:
    """{section: {key: value}} → {"section.key": value}"""
    out: dict[str, Any] = {}
    for section, kv in (data or {}).items():
        if section == "channels":
            continue
        if isinstance(kv, dict):
            for k, v in kv.items():
                out[f"{section}.{k}"] = v
    # Nested channel settings are canonical; legacy top-level dingtalk remains readable.
    channels = (data or {}).get("channels")
    if isinstance(channels, dict) and isinstance(channels.get("dingtalk"), dict):
        for k, v in channels["dingtalk"].items():
            out[f"dingtalk.{k}"] = v
    return out


def _apply(flat: dict[str, Any]) -> None:
    """把合法值写入 config 模块全局（调用方都经 config.X 属性读取，即时生效）。"""
    for key, raw in flat.items():
        if key.startswith("agents."):
            name = key.removeprefix("agents.")
            if name in config.get_agent_specs() and isinstance(raw, bool):
                config.AGENT_ENABLED[name] = raw
            continue
        spec = _FIELDS_BY_KEY.get(key)
        if not spec:
            continue
        _, attr, typ, _, _ = spec
        try:
            value = _cast(raw, typ)
        except (TypeError, ValueError):
            continue
        err = _validate(key, value)
        if err:
            continue
        setattr(config, attr, value)


def load() -> dict[str, Any]:
    """启动时加载 settings.json 并覆盖 config 全局；文件缺失/损坏时静默用默认值。"""
    try:
        data = json.loads(config.SETTINGS_PATH.read_text(encoding="utf-8"))
    except FileNotFoundError:
        return {}
    except Exception as exc:  # json 损坏等：不阻断启动
        print(f"[settings] 读取失败（忽略，使用 .env/默认值）：{exc}", flush=True)
        return {}
    _apply(_flatten(data))
    return data


def _saved_secrets() -> dict[str, str]:
    """当前已落盘的敏感字段明文（供"留空保持原值"合并用）。"""
    try:
        data = json.loads(config.SETTINGS_PATH.read_text(encoding="utf-8"))
    except Exception:
        data = {}
    flat = _flatten(data)
    return {k: str(v) for k, v in flat.items() if k in SECRET_KEYS and v}


def save(payload: dict) -> dict[str, str]:
    """校验 → 合并（敏感字段留空保持原值）→ 落盘 0600 → 覆盖 config 全局。

    返回错误字典（key -> 文案）；为空表示全部成功。
    """
    flat = _flatten(payload)
    errors: dict[str, str] = {}
    merged: dict[str, Any] = {}

    secrets = _saved_secrets()
    for key, raw in flat.items():
        if key.startswith("agents."):
            name = key.removeprefix("agents.")
            if name not in config.get_agent_specs() or not isinstance(raw, bool):
                errors[key] = "未知 agent 或开关值不是布尔值"
            else:
                merged[key] = raw
            continue
        if key not in _FIELDS_BY_KEY:
            errors[key] = "未知配置项"
            continue
        _, _, typ, _, _ = spec = _FIELDS_BY_KEY[key]
        try:
            value = _cast(raw, typ)
        except (TypeError, ValueError):
            errors[key] = "格式不正确"
            continue
        if key in SECRET_KEYS and not value:
            continue  # 留空 = 保持已保存值，不覆盖
        if (err := _validate(key, value)) is not None:
            errors[key] = err
            continue
        merged[key] = value

    if errors:
        return errors

    # 只保存显式改过的字段；未提及的字段保留文件里的旧值
    try:
        existing = json.loads(config.SETTINGS_PATH.read_text(encoding="utf-8"))
    except Exception:
        existing = {}
    for key, value in merged.items():
        section, _, k = key.partition(".")
        existing.setdefault(section, {})[k] = value
        if section == "dingtalk":
            existing.setdefault("channels", {}).setdefault("dingtalk", {})[k] = value
    for key, text in secrets.items():  # 之前保存过的敏感字段若未出现在本次提交，保持原值
        if key not in merged:
            section, _, k = key.partition(".")
            existing.setdefault(section, {}).setdefault(k, text)

    config.SETTINGS_PATH.parent.mkdir(parents=True, exist_ok=True)
    config.SETTINGS_PATH.write_text(
        json.dumps(existing, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    os.chmod(config.SETTINGS_PATH, 0o600)

    _apply(_flatten(existing))
    return {}


def public_view() -> dict[str, Any]:
    """读取接口出参：普通字段返回当前生效值，敏感字段置 None 并附 `<key>_set`。"""
    try:
        saved = _flatten(json.loads(config.SETTINGS_PATH.read_text(encoding="utf-8")))
    except Exception:
        saved = {}
    view: dict[str, Any] = {}
    for key, attr, _, _, _ in FIELDS:
        section, _, k = key.partition(".")
        bucket = view.setdefault(section, {})
        if key in SECRET_KEYS:
            bucket[k] = None
            bucket[f"{k}_set"] = bool(saved.get(key) or getattr(config, attr))
        else:
            bucket[k] = getattr(config, attr)
    # Preserve the legacy section for existing clients while exposing the channel view.
    view["channels"] = {"dingtalk": dict(view.get("dingtalk", {}))}
    return view
