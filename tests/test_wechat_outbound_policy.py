# -*- coding: utf-8 -*-
"""微信出站投递策略离线验证（2026-11-12 诊断报告修复）。

运行：.venv/bin/python -m unittest tests.test_wechat_outbound_policy -v
或：  .venv/bin/python tests/test_wechat_outbound_policy.py

不连真实微信、不发任何真实消息，全部用替身 transport / 内存数据：
1. sendmessage ret=-2 → 退避暂停（不 mark_disconnected、不按轮询轰炸、水位不推进）
2. 退避按 1m→5m→15m→1h 封顶逐级放大
3. 暂停期到点后恢复投递，成功即复位退避
4. 收到新微信入站消息（新 context_token）→ 立即复位退避
5. 推送类消息（channel != 'wechat'）被抑制：不发送、水位推进、计数可见且落盘
6. 超保鲜期的即时回复被放弃：不发送、水位推进、计数可见
7. 达到阈值的积压即时回复合并为一条发送
8. 非 ret=-2 错误保持既有行为（mark_disconnected、水位不推进）
9. quota_exhausted 判定（ret 属性 / 消息文本正则 / send_media_item 真实抛出路径）
"""
import contextlib
import json
import tempfile
import time
import unittest
from datetime import datetime, timedelta
from pathlib import Path
from unittest.mock import patch

from app import config, task_queue, wechat, wechat_ilink
from app.wechat_ilink import IlinkApiError

NOW = datetime.now().isoformat(timespec="seconds")


class FakeTransport:
    """可脚本化失败的替身接入层（failures 里每次 send_text 弹出一个异常）。"""

    def __init__(self, failures=None):
        self.sent = []
        self.files = []
        self.disconnected_calls = 0
        self._failures = list(failures or [])

    def available(self):
        return True, ""

    def mark_disconnected(self):
        self.disconnected_calls += 1

    def on_inbound(self, payload):
        pass

    def extra_status(self):
        return {}

    async def send_text(self, to, text):
        if self._failures:
            raise self._failures.pop(0)
        self.sent.append((to, text))

    async def send_file(self, to, path, filename="", mime=""):
        self.files.append((filename, path))


def make_channel(failures=None):
    """构造隔离通道（setUp 已把 config/状态目录 patch 到临时目录，不触真实数据）。"""
    tr = FakeTransport(failures)
    ch = wechat.WechatChannel(tr)
    ch._started = True
    ch._bindings[wechat.SESSION_ID] = {"to": "user-1", "context_token": "ctx"}
    ch._last_message_id[wechat.SESSION_ID] = 0
    return ch, tr


def feed_rows(rows):
    """patch 掉 db 查询，返回 rows 作为 get_messages_after 的替身。"""
    return patch.object(wechat.db, "get_messages_after",
                        side_effect=lambda *a, **k: rows)


def assistant(id, content, channel="wechat", created=NOW):
    return {"id": id, "role": "assistant", "content": content,
            "channel": channel, "created_at": created}


class OutboundPolicyTest(unittest.IsolatedAsyncioTestCase):

    def setUp(self):
        self._tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self._tmp.cleanup)
        # 整个测试类期间：状态目录/传输方式/策略参数全部隔离，绝不写真实
        # data/、绝不真实发送（transport 是替身，db 查询按需 patch）。
        stack = contextlib.ExitStack()
        self.addCleanup(stack.close)
        stack.enter_context(patch.object(config, "WECHAT_ILINK_STATE_DIR",
                                         Path(self._tmp.name)))
        stack.enter_context(patch.object(config, "WECHAT_TRANSPORT", "webhook"))
        stack.enter_context(patch.object(config, "WECHAT_IMMEDIATE_REPLY_ONLY", True))
        stack.enter_context(patch.object(config, "WECHAT_REPLY_MAX_AGE_S", 1800))
        stack.enter_context(patch.object(config, "WECHAT_BACKLOG_MERGE_THRESHOLD", 3))
        self._patch_attachments = stack.enter_context(
            patch.object(wechat.db, "attachments_for_message", return_value=[]))

    async def test_ret_minus2_enters_backoff_not_reconnect(self):
        """ret=-2 → 退避暂停：不断连、不推进水位、暂停期内不再发。"""
        ch, tr = make_channel(failures=[
            IlinkApiError("sendmessage ret=-2 errmsg=prepare failed", ret=-2)])
        rows = [assistant(10, "积压的即时回复")]
        with feed_rows(rows):
            await ch._push_pending_replies()
            self.assertEqual(tr.sent, [])                                 # 发送被拒
            self.assertEqual(tr.disconnected_calls, 0)                    # 不再断开重连
            self.assertEqual(ch._last_message_id[wechat.SESSION_ID], 0)   # 水位不推进
            self.assertGreater(ch._quota_paused_remaining(), 0)           # 进入暂停
            self.assertIn("ret=-2", ch.last_error)                        # 异常对用户可见
            self.assertEqual(ch._stats["quota_backoffs_total"], 1)
            # 暂停期内下一轮：不再发送（不会每 ~17 秒轰炸）
            await ch._push_pending_replies()
            self.assertEqual(tr.sent, [])
            self.assertEqual(tr._failures, [])     # 失败异常只被消费一次
        st = ch.status()["outbound_policy"]["quota_backoff"]
        self.assertTrue(st["paused"])
        self.assertGreater(st["resume_in_s"], 0)
        self.assertEqual(st["level"], 1)

    async def test_backoff_schedule_escalates_and_caps(self):
        """连续 ret=-2：60s→300s→900s→3600s→3600s（封顶）。"""
        ch, _tr = make_channel()
        exc = IlinkApiError("sendmessage ret=-2 errmsg=prepare failed", ret=-2)
        expect = [60, 300, 900, 3600, 3600]
        for delay in expect:
            with patch.object(config, "WECHAT_SEND_BACKOFF_SCHEDULE_S",
                              [60, 300, 900, 3600]):
                ch._enter_quota_backoff(1, exc)
            remaining = ch._quota_paused_remaining()
            self.assertLessEqual(remaining, delay)
            self.assertGreater(remaining, delay - 5,
                               f"期望 ~{delay}s，实际 {remaining:.0f}s")
        self.assertEqual(ch._stats["quota_backoffs_total"], len(expect))

    async def test_resume_after_pause_and_reset_on_success(self):
        """暂停到期恢复投递；发送成功即复位退避级别。"""
        ch, tr = make_channel(failures=[
            IlinkApiError("sendmessage ret=-2 errmsg=prepare failed", ret=-2)])
        rows = [assistant(11, "稍后送达的回复")]
        with feed_rows(rows):
            await ch._push_pending_replies()
            self.assertEqual(tr.sent, [])
            ch._quota_paused_until = time.monotonic() - 0.01   # 模拟暂停到期
            await ch._push_pending_replies()
        self.assertEqual([t for _, t in tr.sent], ["稍后送达的回复"])
        self.assertEqual(ch._last_message_id[wechat.SESSION_ID], 11)
        self.assertEqual(ch._quota_backoff_level, 0)       # 成功即复位
        self.assertEqual(ch._quota_paused_remaining(), 0.0)
        self.assertEqual(ch._stats["sent_total"], 1)

    async def test_inbound_message_resets_backoff(self):
        """收到新的微信入站消息（新 context_token）→ 立即复位退避。"""
        ch, _tr = make_channel()
        ch._enter_quota_backoff(1, IlinkApiError("sendmessage ret=-2", ret=-2))
        self.assertGreater(ch._quota_paused_remaining(), 0)
        with patch.object(wechat.db, "get_max_message_id", return_value=0), \
             patch.object(task_queue, "create_task", return_value={"id": "fake"}) as ct:
            await ch.ingest_message({"msg_id": "m1", "from": "user-1",
                                     "content": "你好"}, source="test")
        self.assertEqual(ch._quota_paused_remaining(), 0.0)
        self.assertEqual(ch._quota_backoff_level, 0)
        self.assertEqual(ct.call_args.kwargs.get("channel"), "wechat")

    async def test_push_type_messages_suppressed(self):
        """推送类消息（channel != 'wechat'，空 channel 亦然）被抑制不发送。"""
        ch, tr = make_channel()
        rows = [
            assistant(20, "任务完成汇报", channel="agent_hook"),
            assistant(21, "网页回复", channel="web"),
            assistant(22, "系统通知", channel="system"),
            assistant(23, "旧数据空渠道", channel=""),
            assistant(24, "微信即时回复", channel="wechat"),
            {"id": 25, "role": "user", "content": "question", "channel": "dingtalk"},
        ]
        with feed_rows(rows):
            await ch._push_pending_replies()
        self.assertEqual([t for _, t in tr.sent], ["微信即时回复"])
        self.assertEqual(ch._last_message_id[wechat.SESSION_ID], 25)  # 水位推进过被抑制者
        self.assertEqual(ch._stats["suppressed_total"], 4)
        self.assertEqual(ch._stats["dropped_stale_total"], 0)
        self.assertEqual(ch._stats["sent_total"], 1)
        self.assertEqual(ch.status()["outbound_policy"]["counters"]["suppressed_total"], 4)
        state = ch._policy_state_path()
        self.assertTrue(state.exists())
        self.assertEqual(json.loads(state.read_text(encoding="utf-8"))["suppressed_total"], 4)

    async def test_stale_immediate_reply_dropped(self):
        """超过保鲜期的即时回复被放弃（不发送、水位推进、计数可见）。"""
        ch, tr = make_channel()
        stale_time = (datetime.now() - timedelta(hours=2)).isoformat(timespec="seconds")
        rows = [
            assistant(30, "两小时前的回复", channel="wechat", created=stale_time),
            assistant(31, "刚产生的回复", channel="wechat"),
        ]
        with feed_rows(rows):
            await ch._push_pending_replies()
        self.assertEqual([t for _, t in tr.sent], ["刚产生的回复"])
        self.assertEqual(ch._last_message_id[wechat.SESSION_ID], 31)
        self.assertEqual(ch._stats["dropped_stale_total"], 1)

    async def test_backlog_merged_into_one_message(self):
        """达到阈值的多条积压即时回复合并为一条发送（省配额）。"""
        ch, tr = make_channel()
        rows = [
            assistant(40, "回复一", channel="wechat"),
            assistant(41, "回复二", channel="wechat"),
            assistant(42, "回复三", channel="wechat"),
        ]
        with feed_rows(rows):
            await ch._push_pending_replies()
        self.assertEqual(len(tr.sent), 1)               # 只发一条
        merged = tr.sent[0][1]
        for part in ("回复一", "回复二", "回复三", "合并"):
            self.assertIn(part, merged)                 # 原文完整保留
        self.assertEqual(ch._last_message_id[wechat.SESSION_ID], 42)
        self.assertEqual(ch._stats["merged_flushes"], 1)
        self.assertEqual(ch._stats["merged_messages_total"], 3)
        self.assertEqual(ch._stats["sent_total"], 3)

    async def test_merge_disabled_sends_individually(self):
        """阈值为 1（关闭合并）时逐条发送。"""
        ch, tr = make_channel()
        rows = [assistant(50, "a"), assistant(51, "b")]
        with feed_rows(rows), \
             patch.object(config, "WECHAT_BACKLOG_MERGE_THRESHOLD", 1):
            await ch._push_pending_replies()
        self.assertEqual([t for _, t in tr.sent], ["a", "b"])
        self.assertEqual(ch._stats["merged_flushes"], 0)

    async def test_other_errors_keep_reconnect_behavior(self):
        """非 ret=-2 错误保持既有行为：mark_disconnected、水位不推进、不误入退避。"""
        ch, tr = make_channel(failures=[RuntimeError("network timeout")])
        rows = [assistant(60, "待发回复")]
        with feed_rows(rows):
            await ch._push_pending_replies()
        self.assertEqual(tr.sent, [])
        self.assertEqual(tr.disconnected_calls, 1)
        self.assertEqual(ch._last_message_id[wechat.SESSION_ID], 0)
        self.assertEqual(ch._quota_paused_remaining(), 0.0)
        self.assertEqual(ch._stats["quota_backoffs_total"], 0)

    async def test_quota_exhausted_detection(self):
        """ret=-2 识别：ret 属性、消息文本正则、send_media_item 真实抛出路径。"""
        self.assertTrue(wechat_ilink.quota_exhausted(
            IlinkApiError("sendmessage ret=-2 errmsg=prepare failed", ret=-2)))
        self.assertTrue(wechat_ilink.quota_exhausted(
            IlinkApiError("sendmessage ret=-2 errmsg=prepare failed")))  # 无 ret 属性
        self.assertFalse(wechat_ilink.quota_exhausted(
            IlinkApiError("sendmessage ret=-14", ret=-14)))
        self.assertFalse(wechat_ilink.quota_exhausted(RuntimeError("boom")))

        class FakeResp:
            status_code = 200
            text = ""
            def json(self):
                return {"ret": -2, "errmsg": "prepare failed"}

        class FakeHttp:
            async def post(self, url, **kw):
                return FakeResp()

        client = wechat_ilink.IlinkClient(http=FakeHttp(), token="tok")
        with self.assertRaises(IlinkApiError) as ctx:
            await client.send_media_item("user-1",
                                         {"type": 1, "text_item": {"text": "x"}})
        self.assertEqual(ctx.exception.ret, -2)
        self.assertTrue(wechat_ilink.quota_exhausted(ctx.exception))


if __name__ == "__main__":
    unittest.main()
