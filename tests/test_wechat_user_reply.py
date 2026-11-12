"""用户消息不能因为模型返回静默或空文本而消失。"""
import unittest
from unittest.mock import AsyncMock, patch

from app import pipeline


class UserReplyTest(unittest.IsolatedAsyncioTestCase):
    async def test_user_message_always_gets_visible_reply(self):
        for answer, expected in (("[静默] 用户已确认", "收到。"), ("   ", "收到。"), ("好的，我知道了。", "好的，我知道了。")):
            with self.subTest(answer=answer), \
                 patch.object(pipeline.config, "llm_configured", return_value=True), \
                 patch.object(pipeline.orchestrator, "run_event_dispatcher", new=AsyncMock(return_value=answer)), \
                 patch.object(pipeline.db, "insert_message", side_effect=[101, 102]) as insert, \
                 patch.object(pipeline.db, "bind_attachments_to_message"), \
                 patch.object(pipeline.db, "attachments_for_message", return_value=[]), \
                 patch.object(pipeline.db, "get_runs_for_message", return_value=[]), \
                 patch.object(pipeline, "_bind_reply_attachments"):
                emit = AsyncMock()
                ids = await pipeline.handle_user_message("default", "微信收到了", emit, task_id="task", channel="wechat")
                self.assertEqual(ids, (101, 102))
                self.assertEqual(insert.call_args_list[1].args[3], expected)
                self.assertEqual(insert.call_args_list[1].kwargs["channel"], "wechat")
                self.assertEqual(emit.await_args_list[-1].args[0], "final")


if __name__ == "__main__": unittest.main()
