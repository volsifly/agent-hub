# -*- coding: utf-8 -*-
"""Web 聊天记录分页回归自测（临时 DB，不触真实数据、不连外部服务）。

运行：.venv/bin/python tests/test_history_pagination.py

背景：聊天记录不再一次拉全量，改为游标分页——前端首屏拉最新一页，
上滚到顶时按 before_id（上一页最早一条的 id）向更早翻页。

覆盖：
1. 首页 limit=N 返回最新 N 条（升序），has_more / next_before_id 正确
2. 带 before_id 翻页取"更早一页"，游标推进正确
3. 最后一页 has_more=false、next_before_id=null
4. 不带 limit/before_id 时保持旧格式兼容（无 has_more 字段）
5. 只传 before_id 时默认页大小 30
6. limit 越界钳制（>500 按 500，<1 按 1）
"""
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))

import app.config as config  # noqa: E402

_TMP = Path(tempfile.mkdtemp(prefix="agent_hub_histpage_"))
config.DB_PATH = _TMP / "test.sqlite3"
config.DATA_DIR = _TMP
config.UPLOAD_DIR = _TMP / "uploads"
config.MEDIA_DIR = _TMP / "media"
config.WECHAT_MEDIA_DIR = _TMP / "media" / "wechat"
config.WECHAT_ILINK_STATE_DIR = _TMP / "wechat"
config.LLM_API_KEY = ""          # 不外呼 LLM

from app import db  # noqa: E402
from fastapi.testclient import TestClient  # noqa: E402
from app.server import app  # noqa: E402

db.init_db()
for i in range(1, 76):  # 75 条消息，id 1..75，覆盖"两整页 + 半页"的翻页路径
    db.insert_message("default", "user" if i % 2 else "assistant",
                      "dispatcher", f"m{i}", channel="web")

client = TestClient(app)
fails = []


def check(label, cond):
    print(("PASS" if cond else "FAIL") + " " + label)
    if not cond:
        fails.append(label)


# 1) 首屏：最新 30 条（id 46..75），升序返回，还有更早的
r = client.get("/api/history", params={"session_id": "default", "limit": 30}).json()
ids = [m["id"] for m in r["messages"]]
check("首页返回30条", len(ids) == 30)
check("首页为最新30条", ids == list(range(46, 76)))
check("首页升序", ids == sorted(ids))
check("首页has_more与游标", r["has_more"] is True and r["next_before_id"] == 46)

# 2) 上滚翻页：before_id=46 → 更早一页（16..45）
r2 = client.get("/api/history",
                params={"session_id": "default", "limit": 30, "before_id": 46}).json()
ids2 = [m["id"] for m in r2["messages"]]
check("第二页为16..45", ids2 == list(range(16, 46)))
check("第二页has_more与游标", r2["has_more"] is True and r2["next_before_id"] == 16)

# 3) 翻到最早：before_id=16 → 剩余 15 条，has_more=false
r3 = client.get("/api/history",
                params={"session_id": "default", "limit": 30, "before_id": 16}).json()
ids3 = [m["id"] for m in r3["messages"]]
check("末页为1..15", ids3 == list(range(1, 16)))
check("末页无更多", r3["has_more"] is False and r3["next_before_id"] is None)

# 4) 旧格式兼容：不带 limit/before_id → 旧响应结构（无 has_more）
r4 = client.get("/api/history", params={"session_id": "default"}).json()
check("旧格式兼容", "has_more" not in r4 and len(r4["messages"]) == 75)

# 5) 只传 before_id 不传 limit → 服务端默认页大小 30
r5 = client.get("/api/history",
                params={"session_id": "default", "before_id": 46}).json()
check("仅before_id默认30条", len(r5["messages"]) == 30 and r5["next_before_id"] == 16)

# 6) limit 钳制：>500 按 500；<1 按 1
r6 = client.get("/api/history", params={"session_id": "default", "limit": 10000}).json()
check("limit过大钳制500", len(r6["messages"]) == 75 and r6["has_more"] is False)
r7 = client.get("/api/history",
                params={"session_id": "default", "limit": 0, "before_id": 46}).json()
check("limit过小钳制1", len(r7["messages"]) == 1 and r7["messages"][0]["id"] == 45)

# 7) 分页页与页之间无遗漏、无重复（三页 id 排序后应等于全量）
page_ids = ids + ids2 + ids3
check("分页拼接等于全量", sorted(page_ids) == list(range(1, 76)) and len(set(page_ids)) == 75)

print()
print("ALL PASS" if not fails else f"FAILED: {fails}")
sys.exit(1 if fails else 0)
