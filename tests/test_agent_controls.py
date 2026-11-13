"""Agent switches: persistence, dispatch guard and queued-run guard."""
import asyncio
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from app import cli_agents, config, settings


class AgentControlTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.path = patch.object(config, "SETTINGS_PATH", Path(self.tmp.name) / "settings.json")
        self.path.start()
        self.old_enabled = config.AGENT_ENABLED.copy()
        config.AGENT_ENABLED.clear()

    def tearDown(self):
        config.AGENT_ENABLED.clear()
        config.AGENT_ENABLED.update(self.old_enabled)
        self.path.stop()
        self.tmp.cleanup()

    def test_default_and_persistence(self):
        self.assertFalse(config.agent_enabled("claude"))
        self.assertEqual(settings.save({"agents": {"codex": False}}), {})
        config.AGENT_ENABLED.clear()
        settings.load()
        self.assertFalse(config.agent_enabled("codex"))
        self.assertEqual(settings.save({"agents": {"codex": True}}), {})
        config.AGENT_ENABLED.clear()
        settings.load()
        self.assertTrue(config.agent_enabled("codex"))
        self.assertTrue(settings.save({"agents": {"codex": "false"}}))

    def test_disabled_rejected_and_enabled_scheduled(self):
        async def check():
            config.AGENT_ENABLED["codex"] = False
            with self.assertRaisesRegex(ValueError, "已停用"):
                await cli_agents.schedule_cli_agent("codex", "test", "s", 1)
            config.AGENT_ENABLED["codex"] = True
            with patch.object(cli_agents, "run_cli_agent", return_value={"run_id": 1}) as run:
                result = await cli_agents.schedule_cli_agent("codex", "test", "s", 1)
                self.assertTrue(result["submitted"])
                await asyncio.sleep(0)
                run.assert_awaited_once()
        asyncio.run(check())

    def test_queued_disabled_never_starts(self):
        config.AGENT_ENABLED["codex"] = False
        rows = [{"id": 42, "agent_name": "codex"}]
        with patch.object(cli_agents.db, "get_queue_runs", return_value=rows), \
             patch.object(cli_agents, "_run_meta_path"), \
             patch.object(cli_agents.cli_processes, "read_json", return_value={"argv": ["codex"]}), \
             patch.object(cli_agents.db, "finish_run") as finish, \
             patch.object(cli_agents, "_submit_detached") as submit:
            self.assertIsNone(cli_agents._promote_next_queued("session"))
            self.assertIn("已停用", finish.call_args.args[3])
            submit.assert_not_called()


if __name__ == "__main__":
    unittest.main()
