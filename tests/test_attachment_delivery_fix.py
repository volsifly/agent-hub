import asyncio
import json
import stat
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import AsyncMock, patch

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from app import config, dingtalk, io_layers, wechat


class AttachmentFixTests(unittest.IsolatedAsyncioTestCase):
    async def test_path_fallback_and_ambiguity(self):
        with tempfile.TemporaryDirectory() as t:
            root = Path(t)
            upload = root / 'uploads'; upload.mkdir()
            original = upload / 'abcdef_report.pdf'; original.write_bytes(b'pdf')
            with patch.object(config, 'DATA_DIR', root), patch.object(config, 'UPLOAD_DIR', upload), patch.object(config, 'OUTBOX_DIR', root / 'outbox'):
                self.assertEqual(io_layers.resolve_outgoing_path('/missing/report.pdf'), original.resolve())
                (upload / 'another_report.pdf').write_bytes(b'pdf')
                with self.assertRaisesRegex(ValueError, '多个同名候选'):
                    io_layers.resolve_outgoing_path('/missing/report.pdf')
                with self.assertRaisesRegex(ValueError, '已查找附件目录'):
                    io_layers.resolve_outgoing_path('/missing/absent.pdf')

    async def test_dingtalk_file_payload_and_failure(self):
        ch = dingtalk.DingTalkChannel()
        ch.upload_media = AsyncMock(return_value='@media')
        ch._robot_send = AsyncMock(return_value={})
        await ch._send_file_to_session('s', {'conversation_type':'1','staff_id':'u'}, {'local_path':'/tmp/a.jpg','orig_name':'头像.jpg','mime':'image/jpeg'})
        path, body = ch._robot_send.await_args.args
        self.assertEqual(path, '/v1.0/robot/oToMessages/batchSend')
        self.assertEqual(json.loads(body['msgParam']), {'mediaId':'@media', 'fileName':'头像.jpg', 'fileType':'jpg'})
        ch.upload_media.side_effect = RuntimeError('upload rejected')
        with self.assertRaisesRegex(RuntimeError, 'upload rejected'):
            await ch._send_file_to_session('s', {'conversation_type':'1'}, {'local_path':'/tmp/a.jpg'})

    async def test_upload_uses_oapi_and_reports_rejection(self):
        class Response:
            status_code = 200
            text = '{"errcode":40001}'
            def json(self): return {"errcode": 40001, "errmsg": "invalid token"}
        class Http:
            def __init__(self): self.url = None
            async def post(self, url, **kwargs): self.url = url; return Response()
        with tempfile.TemporaryDirectory() as t:
            f = Path(t) / 'a.txt'; f.write_text('x')
            ch = dingtalk.DingTalkChannel(); ch._http = Http()
            ch._access_token = AsyncMock(return_value='test')
            with self.assertRaisesRegex(RuntimeError, '40001'):
                await ch.upload_media(str(f), 'text/plain')
            self.assertEqual(ch._http.url, config.DINGTALK_OAPI_BASE + '/media/upload')

    async def test_wechat_binding_persistence(self):
        class FakeTransport:
            def __init__(self): self.inbound = None
            def on_inbound(self, data): self.inbound = data
        with tempfile.TemporaryDirectory() as t, patch.object(config,'WECHAT_ILINK_STATE_DIR',Path(t)), patch.object(config,'WECHAT_TRANSPORT','ilink'), patch.object(wechat.db,'get_max_message_id',return_value=10):
            ch = wechat.WechatChannel()
            ch._save_reply_binding({'to':'fake-user','context_token':'fake-context'})
            p = Path(t) / 'reply-binding.json'
            self.assertEqual(stat.S_IMODE(p.stat().st_mode), 0o600)
            other = wechat.WechatChannel(); other._transport = FakeTransport()
            other._restore_reply_binding()
            self.assertEqual(other._transport.inbound['context_token'],'fake-context')
            self.assertEqual(other._last_message_id[wechat.SESSION_ID],10)

    async def test_base_transport_reports_unsupported(self):
        with self.assertRaises(NotImplementedError):
            await wechat.WechatTransport().send_file('u','/missing','file')


if __name__ == '__main__': unittest.main()
