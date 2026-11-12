"""钉钉标题只来自回复正文，避免将提示词或推理内容作为标题。"""
import json
import unittest
from unittest.mock import patch

from app import config, dingtalk


class TitleTests(unittest.IsolatedAsyncioTestCase):
    async def test_short_reply_and_empty(self):
        with patch.object(config, 'DINGTALK_TITLE_MAX_CHARS', 30):
            self.assertEqual(await dingtalk.summarize_title('**任务完成**。可以开始验收'), '任务完成')
            self.assertEqual(await dingtalk.summarize_title(''), dingtalk._MSG_TITLE_FALLBACK)

    async def test_long_reply_does_not_call_model(self):
        text = '> 用户原问题\n## **部署已经完成**。' + '后续内容' * 2000
        with patch.object(config, 'DINGTALK_TITLE_MAX_CHARS', 30), \
             patch.object(dingtalk.httpx, 'AsyncClient', side_effect=AssertionError('不应调用模型')):
            self.assertEqual(await dingtalk.summarize_title(text), '部署已经完成')
            title = await dingtalk.summarize_title('已生成报告' * 1000)
            self.assertLessEqual(len(title), 30)
            self.assertTrue(title.startswith('已生成报告'))
            self.assertNotIn('请为下面', title)

    async def test_webhook_markdown_title_from_body(self):
        class Response:
            status_code = 200
            text = '{}'
            def json(self): return {'errcode': 0}
        class Http:
            def __init__(self): self.payload = None
            async def post(self, _url, json): self.payload = json; return Response()
        channel = dingtalk.DingTalkChannel()
        channel._http = Http()
        await channel.send_via_webhook('https://example.invalid', '> 用户问题\n**测试通过**。更多内容')
        message = json.loads(channel._http.payload['msgParam'])
        self.assertEqual(message['title'], '测试通过')
        self.assertIn('更多内容', message['text'])


if __name__ == '__main__':
    unittest.main()
