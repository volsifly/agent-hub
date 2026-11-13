"""断线恢复后主动、有序补发，所有 IO 用内存和临时目录替身。"""
import asyncio
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from app import config, wechat, wechat_ilink


class FakeTransport:
    def __init__(self):
        self.ready = False
        self.sent = []
        self.fail_once = True
    async def ensure_connected(self):
        return self.ready
    def on_inbound(self, payload):
        self.restored = payload
    def mark_disconnected(self):
        self.ready = False
    async def send_text(self, to, text):
        if self.fail_once:
            self.fail_once = False
            raise RuntimeError('temporary outage')
        self.sent.append(text)


class ReconnectTest(unittest.IsolatedAsyncioTestCase):
    async def test_startup_failure_is_retried(self):
        class Starter:
            connected = True
            def __init__(self): self.calls = 0
            def available(self): return True, ""
            async def start(self, on_message=None):
                self.calls += 1
                if self.calls == 1: raise OSError("offline")
        tr = Starter()
        ch = wechat.WechatChannel(tr)
        self.assertFalse(await ch._ensure_connected())
        self.assertEqual(tr.calls, 1)
        self.assertFalse(await ch._ensure_connected())
        self.assertEqual(tr.calls, 1)
        ch._retry_at = 0
        self.assertTrue(await ch._ensure_connected())
        self.assertEqual(tr.calls, 2)

    async def test_expired_login_generates_new_qr(self):
        class Client:
            token = "expired-token"
        tr = wechat_ilink.IlinkTransport(client=Client())
        tr.login_status = "expired"
        async def start_login():
            tr.login_status = "waiting"
            tr.qr_url = "https://example.invalid/qr"
        tr._start_login = start_login
        self.assertFalse(await tr.ensure_connected())
        self.assertEqual(tr.client.token, "")
        self.assertEqual(tr.login_status, "waiting")

    async def test_ilink_poll_recovers_after_network_error(self):
        class Client:
            token = "test-token"
            def __init__(self): self.calls = 0; self.success = asyncio.Event()
            async def get_updates(self, _buf):
                self.calls += 1
                if self.calls == 1: raise OSError("offline")
                self.success.set()
                if self.calls > 2: await asyncio.Event().wait()
                return {"ret": 0, "msgs": []}
        with tempfile.TemporaryDirectory() as t, patch.object(config, 'WECHAT_ILINK_STATE_DIR', Path(t)):
            client = Client()
            tr = wechat_ilink.IlinkTransport(client=client)
            tr.connected = True
            loop = asyncio.create_task(tr._poll_loop())
            await asyncio.wait_for(client.success.wait(), timeout=3)
            await asyncio.sleep(0)
            self.assertTrue(tr.connected)
            self.assertGreaterEqual(client.calls, 2)
            tr._stop.set()
            loop.cancel()
            with self.assertRaises(asyncio.CancelledError):
                await loop

    async def test_reconnect_flush_and_restart_watermark(self):
        with tempfile.TemporaryDirectory() as t, \
             patch.object(config, 'WECHAT_ILINK_STATE_DIR', Path(t)), \
             patch.object(config, 'WECHAT_TRANSPORT', 'ilink'), \
             patch.object(config, 'WECHAT_POLL_INTERVAL', 0.01), \
             patch.object(wechat.db, 'get_max_message_id', return_value=2), \
             patch.object(wechat.db, 'attachments_for_message', return_value=[]):
            rows = [{'id': 3, 'role': 'assistant', 'content': 'one', 'channel': 'wechat'},
                    {'id': 4, 'role': 'assistant', 'content': 'two', 'channel': 'wechat'}]
            def messages(watermark, session, limit=50):
                return [r for r in rows if r['id'] > watermark]
            with patch.object(wechat.db, 'get_messages_after', side_effect=messages):
                tr = FakeTransport()
                ch = wechat.WechatChannel(tr)
                ch._started = True
                ch._bindings[wechat.SESSION_ID] = {'to': 'user', 'context_token': 'context'}
                ch._last_message_id[wechat.SESSION_ID] = 2
                ch._save_reply_binding(ch._bindings[wechat.SESSION_ID])
                loop = asyncio.create_task(ch._outbound_loop())
                await asyncio.sleep(0.04)
                self.assertEqual(tr.sent, [])
                tr.ready = True
                await asyncio.sleep(0.05)
                self.assertEqual(tr.sent, [])  # first send fails, no watermark advance
                self.assertEqual(ch._last_message_id[wechat.SESSION_ID], 2)
                tr.ready = True
                for _ in range(100):
                    if len(tr.sent) == 2:
                        break
                    await asyncio.sleep(0.02)
                self.assertEqual(tr.sent, ['one', 'two'])
                ch._stop.set()
                await loop
                restored = wechat.WechatChannel(FakeTransport())
                restored._restore_reply_binding()
                self.assertEqual(restored._last_message_id[wechat.SESSION_ID], 4)
                self.assertEqual(restored._transport.restored['context_token'], 'context')
                await restored._push_pending_replies()
                self.assertEqual(restored._transport.sent, [])


if __name__ == '__main__': unittest.main()
