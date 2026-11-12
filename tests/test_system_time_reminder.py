import os
import time
import unittest
from datetime import datetime, timezone
from unittest.mock import patch
from zoneinfo import ZoneInfo, ZoneInfoNotFoundError

from app import orchestrator


class TimeReminderTests(unittest.TestCase):
    def tearDown(self):
        time.tzset()

    def test_shanghai_deduplicates(self):
        with patch.dict(os.environ, {'TZ': 'Asia/Shanghai'}):
            time.tzset()
            result = orchestrator._system_time_reminder(datetime(2026, 11, 11, 23, 36, 47, tzinfo=timezone.utc))
            self.assertIn('<current-time>2026-11-11T23:36:47+00:00</current-time>', result)
            self.assertIn('<current-time-local>2026-11-12T07:36:47+08:00 Asia/Shanghai</current-time-local>', result)
            self.assertNotIn('<current-time-default>', result)
        time.tzset()

    def test_distinct_local_zone_and_fallback(self):
        with patch.dict(os.environ, {'TZ': 'UTC'}):
            time.tzset()
            now = datetime(2026, 11, 11, 23, 36, 47, tzinfo=timezone.utc)
            result = orchestrator._system_time_reminder(now)
            self.assertIn('2026-11-11T23:36:47+00:00 UTC', result)
            self.assertIn('2026-11-12T07:36:47+08:00 Asia/Shanghai', result)
            def missing_shanghai(name):
                if name == 'Asia/Shanghai':
                    raise ZoneInfoNotFoundError(name)
                return ZoneInfo(name)
            with patch.object(orchestrator, 'ZoneInfo', side_effect=missing_shanghai):
                result = orchestrator._system_time_reminder(now)
            self.assertIn('2026-11-12T07:36:47+08:00 UTC+08:00', result)
        time.tzset()


if __name__ == '__main__':
    unittest.main()
