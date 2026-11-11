"""钉钉渠道配置的旧格式兼容、优先级和敏感字段掩码。"""
import json
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from app import config, settings


class ChannelSettingsTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.file = Path(self.tmp.name) / 'settings.json'
        self.path = patch.object(config, 'SETTINGS_PATH', self.file)
        self.path.start()
        self.attrs = {k: getattr(config, k) for k in ('DINGTALK_ENABLED', 'DINGTALK_APP_KEY', 'DINGTALK_APP_SECRET', 'DINGTALK_ROBOT_CODE')}

    def tearDown(self):
        for k, v in self.attrs.items():
            setattr(config, k, v)
        self.path.stop()
        self.tmp.cleanup()

    def test_legacy_then_channel_precedence_and_masking(self):
        self.file.write_text(json.dumps({'dingtalk': {'app_key': 'old', 'app_secret': 'test-secret', 'robot_code': 'robot'}}))
        settings.load()
        self.assertEqual(config.DINGTALK_APP_KEY, 'old')
        self.assertEqual(settings.save({'channels': {'dingtalk': {'app_key': 'new', 'app_secret': ''}}}), {})
        saved = json.loads(self.file.read_text())
        self.assertEqual(saved['channels']['dingtalk']['app_key'], 'new')
        self.assertEqual(saved['dingtalk']['app_key'], 'new')
        self.assertEqual(config.DINGTALK_APP_SECRET, 'test-secret')
        config.DINGTALK_APP_KEY = 'environment'
        settings.load()
        self.assertEqual(config.DINGTALK_APP_KEY, 'new')
        view = settings.public_view()
        self.assertIsNone(view['channels']['dingtalk']['app_secret'])
        self.assertTrue(view['channels']['dingtalk']['app_secret_set'])
        self.assertIsNone(view['dingtalk']['app_secret'])

    def test_legacy_updates_canonical_and_wins_environment(self):
        self.file.write_text(json.dumps({'channels': {'dingtalk': {'robot_code': 'first'}}}))
        settings.load()
        self.assertEqual(settings.save({'dingtalk': {'robot_code': 'second'}}), {})
        config.DINGTALK_ROBOT_CODE = 'environment'
        settings.load()
        self.assertEqual(config.DINGTALK_ROBOT_CODE, 'second')


if __name__ == '__main__':
    unittest.main()
