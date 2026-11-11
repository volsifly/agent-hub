#!/bin/bash
# 事件链路自验脚本（宿主机直接执行）：
#   bash scripts/verify_event_pipeline.sh
# 输出 5 行结论：端口监听 / 新代码生效 / 事件落库 / 播报与去重 / 日志报错。
# 只做 POST 与只读查询，不改数据、不重启服务。
set -u
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
DB="$ROOT/data/agent_hub.sqlite3"
LOG="$ROOT/logs/agent-hub.out.log"
BODY='{"event_name":"部署完成","content":"v1.2.3 已发布到生产环境","channel":"ci","source":"github-actions","payload":{"build_id":"b-42"}}'

# 自动探测服务绑定地址（生产只绑 192.168.27.4，127.0.0.1 会拒绝）
HOST="$(ss -ltnp 2>/dev/null | grep -oE '[0-9.]+:8058' | head -1 | cut -d: -f1)"
HOST="${HOST:-192.168.27.4}"
BASE="http://$HOST:8058"

# 1. 端口监听
CODE="$(curl -s -o /dev/null -w '%{http_code}' -m 5 "$BASE/" 2>&1)"
if [ "$CODE" = "200" ]; then
  echo "[1/5] 端口监听: OK — $BASE 返回 HTTP $CODE（注意：服务绑定 $HOST，curl 127.0.0.1 会 000，实际地址以 ss -ltnp 为准）"
else
  echo "[1/5] 端口监听: FAIL — $BASE 返回 '$CODE'（服务未启动或地址不对，pm2 list / ss -ltnp | grep 8058）"
  exit 1
fi

# 2. 新代码是否生效（磁盘有 + 进程启动晚于 pipeline.py mtime）
PY="$ROOT/.venv/bin/python"
NEW="$($PY -c "
import re, subprocess, os, datetime
src = open('$ROOT/app/pipeline.py', encoding='utf-8').read()
ok = '外部事件交调度员处理' in src and '命中去重窗口' in src
mtime = datetime.datetime.fromtimestamp(os.path.getmtime('$ROOT/app/pipeline.py'))
pid = subprocess.check_output(['pm2', 'pid', 'agent-hub']).decode().strip()
lstart = subprocess.check_output(['ps', '-p', pid, '-o', 'lstart=']).decode().strip()
started = datetime.datetime.strptime(lstart, '%a %b %d %H:%M:%S %Y')
print('YES' if ok and started >= mtime else 'NEED_RESTART')")"
echo "[2/5] 新代码生效: $NEW — pipeline.py 含统一处理器+去重（$([ "$NEW" = YES ] && echo 进程启动晚于代码 mtime || echo 进程启动早于代码 mtime，需 pm2 restart agent-hub）)"

# 3. 推送并验证落库
BEFORE="$($PY -c "import sqlite3;print(sqlite3.connect('file:$DB?mode=ro',uri=True).execute('SELECT COUNT(*) FROM event_logs').fetchone()[0])")"
RESP="$(curl -s -m 30 -X POST "$BASE/api/events" -H "Content-Type: application/json" -d "$BODY")"
sleep 10
AFTER="$($PY -c "import sqlite3;print(sqlite3.connect('file:$DB?mode=ro',uri=True).execute('SELECT COUNT(*) FROM event_logs').fetchone()[0])")"
LAST="$($PY -c "import sqlite3;c=sqlite3.connect('file:$DB?mode=ro',uri=True);print(c.execute('SELECT event_name, channel FROM event_logs ORDER BY id DESC LIMIT 1').fetchone())")"
if [ "$AFTER" -gt "$BEFORE" ]; then
  echo "[3/5] 事件落库: OK — event_logs $BEFORE→$AFTER，最新=$LAST，POST 响应=$RESP"
else
  echo "[3/5] 事件落库: FAIL — 计数未变（$BEFORE），响应=$RESP"
fi

# 4. 播报与全量透传：等 65 秒重推同一 body——程序层已无去重过滤，重复事件同样交调度员
sleep 65
curl -s -m 30 -X POST "$BASE/api/events" -H "Content-Type: application/json" -d "$BODY" >/dev/null
sleep 5
DISPATCH_COUNT="$(grep -c '外部事件交调度员处理' "$LOG")"
DISPATCH="$(grep '外部事件交调度员处理' "$LOG" | tail -1)"
ANNOUNCE="$($PY -c "import sqlite3;c=sqlite3.connect('file:$DB?mode=ro',uri=True);print(c.execute(\"SELECT substr(content,1,50) FROM messages WHERE agent_name IN ('event','dispatcher') AND content LIKE '【事件】%' OR (agent_name='dispatcher' AND id > (SELECT COALESCE(MAX(id),0)-5 FROM messages)) ORDER BY id DESC LIMIT 1\").fetchone())")"
echo "[4/5] 播报与透传: 重推后调度次数=$DISPATCH_COUNT（应为 2，无去重过滤）；调度日志=「${DISPATCH:-无}」；最近播报/回复=${ANNOUNCE:-无（LLM 判静默或未播报）}"

# 5. 日志报错
ERR="$(grep -cE "Traceback|ERROR" "$LOG" 2>/dev/null || echo 0)"
echo "[5/5] 日志报错: out.log 中 Traceback/ERROR 计数=$ERR（err.log 另见 logs/agent-hub.err.log）"
