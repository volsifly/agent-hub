"""工作区台账导入、查询、持久化和派发提示，均使用临时数据库。"""
import asyncio
import tempfile
import unittest
from pathlib import Path
from unittest.mock import AsyncMock, patch

from app import config, db, orchestrator, workspaces

MEMORY = '''## 其他\n不应导入\n## 工作区台账\n### alpha（说明）\n- 路径：/work/a\n- 主要内容：项目 A\n- 占用者：codex\n- 最近任务：任务一\n### beta\n- 路径：/work/b\n- 主要内容：项目 B\n## 后续\n### not-workspace\n- 路径：/no\n'''


class WorkspaceTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.path_patch = patch.object(config, 'DB_PATH', Path(self.tmp.name) / 'test.sqlite3')
        self.path_patch.start()
        self.memory = Path(self.tmp.name) / 'memory.md'
        self.memory.write_text(MEMORY, encoding='utf-8')
        db.init_db()

    def tearDown(self):
        self.path_patch.stop()
        self.tmp.cleanup()

    def test_import_and_preserve_updated_rows(self):
        self.assertEqual(workspaces.sync_from_memory(self.memory), 2)
        self.assertEqual(workspaces.sync_from_memory(self.memory), 0)
        workspaces.touch_workspace('alpha', '新任务')
        self.assertEqual(workspaces.sync_from_memory(self.memory), 0)
        self.assertEqual(workspaces.find_workspace('alpha')[0]['last_task'], '新任务')
        self.memory.write_text(MEMORY.replace('项目 A', '更新后的项目 A'), encoding='utf-8')
        self.assertEqual(workspaces.sync_from_memory(self.memory), 1)
        self.assertEqual(workspaces.find_workspace('alpha')[0]['summary'], '更新后的项目 A')

    def test_upsert_search_and_bounded_prompt(self):
        workspaces.upsert_workspace('example', '/abs/path', '关键字', 'codex', 'done')
        workspaces.upsert_workspace('example', '/abs/path')
        self.assertEqual(workspaces.find_workspace('关键字')[0]['agents'], 'codex')
        self.assertEqual(workspaces.find_workspace('%'), [])
        with self.assertRaises(ValueError):
            workspaces.upsert_workspace('bad', 'relative')
        with self.assertRaises(ValueError):
            workspaces.touch_workspace('missing', 'done')
        for i in range(35):
            workspaces.upsert_workspace(f'item{i}', f'/work/{i}', '描述' * 100, last_task='任务' * 100)
        prompt = workspaces.prompt_section()
        self.assertLessEqual(len(prompt), 1500)
        self.assertIn('工作区台账', prompt)
        self.assertIn('更多工作区', prompt)

    def test_agent_receives_workspace_section(self):
        from types import SimpleNamespace
        workspaces.upsert_workspace('alpha', '/work/a', '用途', last_task='最近事项')
        captured = {}
        class FakeToolkit:
            def __init__(self, **kwargs): pass
            async def add_tool(self, _tool): pass
        class FakeAgent:
            def __init__(self, **kwargs): captured.update(kwargs)
            async def reply(self, _msg): return SimpleNamespace(content='ok')
        with patch.object(orchestrator, 'ensure_core_files'), \
             patch.object(orchestrator, 'load_agents_md', return_value=''), \
             patch.object(orchestrator, '_invoke_build_model', return_value=object()), \
             patch.object(orchestrator, '_build_skills', return_value=[]), \
             patch.object(orchestrator.config, 'agent_enabled', return_value=False), \
             patch.object(orchestrator, 'Toolkit', FakeToolkit), \
             patch.object(orchestrator, 'Agent', FakeAgent), \
             patch.object(orchestrator, '_make_schedule_tools', return_value=[]):
            result = asyncio.run(orchestrator.run_event_dispatcher('test', 1, '任务', None))
        self.assertEqual(result, 'ok')
        self.assertIn('## 工作区台账', captured['system_prompt'])
        self.assertIn('alpha | /work/a | 用途', captured['system_prompt'])
        self.assertIn('touch_workspace', captured['system_prompt'])

    def test_tool_dispatch_adds_confirmation(self):
        from app import cli_breaker
        with patch.object(cli_breaker, 'blocked_reason', return_value=''), \
             patch.object(db, 'list_active_named_sessions', return_value=[]), \
             patch('app.quota_guard.check_dispatch',
                   new=AsyncMock(return_value={'allowed': True, 'reason': ''})), \
             patch.object(orchestrator.cli_agents, 'schedule_cli_agent', new=AsyncMock(return_value={'agent': 'codex'})) as schedule:
            tool = orchestrator._make_dispatch_tool('codex', 's', 1, None)
            asyncio.run(tool('完成修改\n工作目录：/work/example\n验收'))
            self.assertTrue(schedule.await_args.args[1].startswith('工作区确认：/work/example\n'))
            asyncio.run(tool('无需指定目录'))
            self.assertEqual(schedule.await_args.args[1], '无需指定目录')


if __name__ == '__main__': unittest.main()
