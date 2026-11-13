"""真实 runner + 假 CLI 中断回归，仅使用临时运行目录和数据库。"""
import asyncio
import sys
import tempfile
import threading
import unittest
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from unittest.mock import patch

from app import cli_agents, cli_processes, config, db


class InterruptTest(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        settings = patch.multiple(config, DB_PATH=self.root / "test.db",
                                  TASK_RUNS_DIR=self.root / "runs",
                                  WORKSPACE_DIR=self.root / "workspace",
                                  AGENT_HUB_HOOK_URL="http://127.0.0.1:1/api/events",
                                  HOOK_RETRY_TIMES=1, CLI_TIMEOUT_SECONDS=10)
        settings.start()
        self.addCleanup(settings.stop)
        db.init_db()

    async def test_term_escalates_and_late_hook_cannot_overwrite(self):
        ready = self.root / "ready"
        script = (
            "import os, signal, subprocess, sys, time\n"
            "from pathlib import Path\n"
            "signal.signal(signal.SIGTERM, signal.SIG_IGN)\n"
            "child = subprocess.Popen([sys.executable, '-c', 'import time; time.sleep(10)'])\n"
            f"Path({str(ready)!r}).write_text(str(child.pid))\n"
            "time.sleep(10)\n"
        )
        spec = {"label": "Test CLI", "argv": [sys.executable, "-c", script], "stdin_prompt": True}
        with patch.dict(config.AGENT_SPECS, {"fake-stop": spec}), patch.object(cli_processes, "STOP_GRACE", 0.2):
            run = await cli_agents.run_cli_agent("fake-stop", "stop regression", "test", None)
            self.addCleanup(cli_agents.stop_run, db.get_run(run["run_id"]), "测试清理")
            for _ in range(80):
                if ready.exists():
                    break
                await asyncio.sleep(0.025)
            row = db.get_run(run["run_id"])
            meta = cli_agents._run_meta_path(row)
            identities = cli_processes.read_json(cli_processes.artifact(meta, "pids.json"))
            child_pid = int(ready.read_text())
            pids = [row["pid"], identities["cli"]["pid"], child_pid]
            self.assertTrue(all(cli_agents._pid_alive(pid) for pid in pids))
            self.assertTrue(cli_agents.stop_run(row, "测试停止"))
            self.assertFalse(any(cli_agents._pid_alive(pid) for pid in pids))
            self.assertEqual(db.get_run(row["id"])["message_id"], 0)
            self.assertEqual(db.get_run(row["id"])["status"], "terminated")
            self.assertEqual(cli_processes.read_json(Path(row["exit_path"]))["status"], "terminated")
            self.assertTrue(cli_agents.finalize_run_from_event(
                {"run_id": row["id"], "status": "done"})["stopped"])
            self.assertFalse(db.finish_run(row["id"], "done", 0, None, 0, ""))
            print(f"isolated pids={pids}; status=terminated; exit marker verified", flush=True)

    async def test_null_session_queued_and_atomic_claim(self):
        lane = "conversation:test"
        old = db.insert_run("test", None, "codex", "", "", "", str(self.root),
                            queue_key=lane)
        pending = db.insert_run("test", None, "codex", "", "", "", str(self.root),
                                status="queued", queue_key=lane)
        self.assertFalse(db.claim_queued_run(pending, lane))
        self.assertTrue(cli_agents.stop_run(db.get_run(old), "未启动的运行"))
        barrier = threading.Barrier(2)

        def claim():
            barrier.wait()
            return db.claim_queued_run(pending, lane)

        with ThreadPoolExecutor(2) as executor:
            calls = [executor.submit(claim) for _ in range(2)]
            self.assertEqual(sorted(call.result() for call in calls), [False, True])
        self.assertIn(pending, cli_agents.reconcile_stale_runs()["interrupted"])

    async def test_unknown_legacy_pid_blocks_replacement(self):
        run_id = db.insert_run("test", 1, "codex", "", "", "", str(self.root),
                               cli_session_id="old-session")
        db.set_run_pid(run_id, 99_999_999)
        self.assertFalse(cli_agents.stop_run(db.get_run(run_id), "无法核验"))
        self.assertEqual(db.get_run(run_id)["status"], "stopping")
        self.assertEqual(db.get_running_runs_by_cli_session("old-session")[0]["id"], run_id)


    async def test_active_writer_closes_reuse_and_rebuilds_waiting_argv(self):
        cid = "test-writer"
        db.upsert_agent_session("codex", "named-test", cid, str(self.root), "test")
        running = db.insert_run("test", 1, "codex", "", "", "", str(self.root),
                                cli_session_id=cid, session_reused=True)
        pending = db.insert_run("test", 2, "codex", "", "", "", str(self.root),
                                cli_session_id=cid, session_reused=True, status="queued")
        meta = cli_agents._run_meta_path(db.get_run(pending))
        meta.parent.mkdir(parents=True, exist_ok=True)
        cli_processes.write_json(meta, {"argv": ["codex", "exec", "resume", cid], "payload": {}})
        with patch.object(cli_agents, "_submit_detached", return_value=123) as submit:
            result = cli_agents.finalize_run_from_event(
                {"run_id": running, "status": "failed", "exit_code": 1,
                 "output": "thread-store conflict: already has an active writer",
                 "allow_fallback": False})
        self.assertEqual(result["status"], "failed")
        self.assertTrue(db.cli_session_is_closed("codex", cid))
        self.assertIsNone(db.get_run(pending)["cli_session_id"])
        self.assertNotIn("resume", cli_processes.read_json(meta)["argv"])
        submit.assert_called_once_with(pending, meta)
