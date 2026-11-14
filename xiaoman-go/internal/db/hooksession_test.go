package db

import (
	"strings"
	"testing"
)

// hook 事件自带的 session id 幂等登记进 agent_sessions（source='event_hook'），
// 且 FindProfileSession 能按项目路径命中该行——外部 TUI 会话据此直接续接。
func TestUpsertHookSessionAndFind(t *testing.T) {
	database := openTestDB(t)
	sid := "01a1d80f-e5b4-71f0-b37c-eccb785e3a09"
	id, action, err := database.UpsertHookSession("codex", sid, "/tmp/opencode/codex-probe")
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if action != "inserted" {
		t.Fatalf("首次登记应为 inserted，得到 %s", action)
	}
	// 重复事件：幂等收敛到同一行（refreshed），不产生重复
	id2, action2, err := database.UpsertHookSession("codex", sid, "/tmp/opencode/codex-probe")
	if err != nil {
		t.Fatalf("upsert again: %v", err)
	}
	if id2 != id || action2 != "refreshed" {
		t.Fatalf("重复登记应 refreshed 且同行: id=%d/%d action=%s", id, id2, action2)
	}
	// 复用解析：同 agent 同项目路径可命中 event_hook 来源的 session
	row, err := database.FindProfileSession("codex", "/tmp/opencode/codex-probe", "")
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if row == nil || row.CLISessionID == nil || *row.CLISessionID != sid {
		t.Fatalf("FindProfileSession 未命中 event_hook session: %+v", row)
	}
	if row.Source != "event_hook" {
		t.Fatalf("source 应为 event_hook，得到 %q", row.Source)
	}
}

// event_logs.cli_session_id 列：落库与查询均携带源头会话 id（幂等迁移后可审计）。
func TestEventLogCarriesCLISessionID(t *testing.T) {
	database := openTestDB(t)
	sid := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	if _, err := database.InsertEventLog("Codex 回合结束", "system", "codex",
		"内容", "codex-hook", "default", "{}", "", sid); err != nil {
		t.Fatalf("insert: %v", err)
	}
	rows, err := database.ListEventLogs(10, "")
	if err != nil || len(rows) == 0 {
		t.Fatalf("list: %v rows=%d", err, len(rows))
	}
	if got, _ := rows[0]["cli_session_id"].(string); got != sid {
		t.Fatalf("event_logs.cli_session_id=%v，期望 %s", rows[0]["cli_session_id"], sid)
	}
	// 未带 id 的事件：列为空串而非 NULL
	if _, err := database.InsertEventLog("其他事件", "system", "api",
		"内容", "api", "default", "{}", "", ""); err != nil {
		t.Fatalf("insert2: %v", err)
	}
	rows, _ = database.ListEventLogs(10, "")
	if got, _ := rows[0]["cli_session_id"].(string); got != "" {
		t.Fatalf("无 id 事件 cli_session_id 应为空串: %q", got)
	}
}

// 旧库缺列场景：migrate 幂等补齐 event_logs.cli_session_id。
func TestMigrateAddsEventLogsCLISessionID(t *testing.T) {
	database := openTestDB(t)
	rows, err := database.Conn().Query("PRAGMA table_info(event_logs)")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	found := false
	ctype := ""
	for rows.Next() {
		var cid, notNull, pk int
		var name, colType string
		var dflt any
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		if name == "cli_session_id" {
			found = true
			ctype = colType
		}
	}
	if !found {
		t.Fatal("event_logs.cli_session_id 列缺失")
	}
	if !strings.Contains(ctype, "TEXT") {
		t.Fatalf("列类型应为 TEXT，得到 %s", ctype)
	}
}
