// resolve_prefix_test.go 会话 id 前缀解析：截断短 id → 唯一完整 id / 歧义报错 / 无命中放行。
package agentsessions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xiaoman/internal/db"
)

func writeRollout(t *testing.T, root, ts, uuid string) {
	t.Helper()
	dir := filepath.Join(root, "2026", "11", "18")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	name := "rollout-" + ts + "-" + uuid + ".jsonl"
	if err := os.WriteFile(filepath.Join(dir, name), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLooksLikeCompleteSessionID(t *testing.T) {
	full := "01a1e82b-0c8a-7832-a088-6a702639e099"
	cases := map[string]bool{
		full:                               true,
		"01a1e82b0c8a7832a0886a702639e099": true,
		"ses_e1dce639cffeIQrN3CQtCetkgp":   true,
		"01a1e82b":                         false,
		"":                                 false,
		"zzzz":                             false,
	}
	for in, want := range cases {
		if got := LooksLikeCompleteSessionID(in); got != want {
			t.Errorf("LooksLikeCompleteSessionID(%q)=%v, 期望 %v", in, got, want)
		}
	}
}

func TestResolveSessionIDPrefixFromDisk(t *testing.T) {
	root := t.TempDir()
	codexSessionsRootOverride = root
	t.Cleanup(func() { codexSessionsRootOverride = "" })
	writeRollout(t, root, "2026-11-17T14-21-37", "01a1e82b-0c8a-7832-a088-6a702639e099")
	writeRollout(t, root, "2026-11-18T09-55-30", "01a1ec5d-bd8a-7253-a4ba-a6f28ab4d1ea")

	// 唯一命中：8 位前缀 → 完整 uuid
	got, err := ResolveSessionIDPrefix(nil, "codex", "01a1e82b")
	if err != nil || got != "01a1e82b-0c8a-7832-a088-6a702639e099" {
		t.Fatalf("resolve 01a1e82b = (%q, %v)", got, err)
	}
	// 带连字符的部分前缀也支持
	got, err = ResolveSessionIDPrefix(nil, "codex", "01a1ec5d-bd8a")
	if err != nil || got != "01a1ec5d-bd8a-7253-a4ba-a6f28ab4d1ea" {
		t.Fatalf("resolve 01a1ec5d-bd8a = (%q, %v)", got, err)
	}
	// 完整 id 原样返回
	got, err = ResolveSessionIDPrefix(nil, "codex", "01a1e82b-0c8a-7832-a088-6a702639e099")
	if err != nil || got != "01a1e82b-0c8a-7832-a088-6a702639e099" {
		t.Fatalf("完整 id 应原样返回: (%q, %v)", got, err)
	}
	// 无命中：放行（返回空串），交由原流程
	got, err = ResolveSessionIDPrefix(nil, "codex", "deadbeef")
	if err != nil || got != "" {
		t.Fatalf("无命中应返回空: (%q, %v)", got, err)
	}
	// 非 codex agent 不做磁盘扫描
	got, err = ResolveSessionIDPrefix(nil, "codebuddy", "01a1e82b")
	if err != nil || got != "" {
		t.Fatalf("非 codex 不扫盘: (%q, %v)", got, err)
	}
}

func TestResolveSessionIDPrefixAmbiguous(t *testing.T) {
	root := t.TempDir()
	codexSessionsRootOverride = root
	t.Cleanup(func() { codexSessionsRootOverride = "" })
	writeRollout(t, root, "2026-11-17T14-21-37", "01a1e82b-0c8a-7832-a088-6a702639e099")
	writeRollout(t, root, "2026-11-18T09-55-30", "01a1e82b-ffff-7832-a088-6a702639e099")
	_, err := ResolveSessionIDPrefix(nil, "codex", "01a1e82b")
	if err == nil || !strings.Contains(err.Error(), "歧义") {
		t.Fatalf("歧义前缀应报错，实际 %v", err)
	}
}

func TestResolveSessionIDPrefixTooShort(t *testing.T) {
	if _, err := ResolveSessionIDPrefix(nil, "codex", "01a"); err == nil {
		t.Fatalf("过短前缀应报错")
	}
}

// 回归：复用表里同前缀既有完整 uuid 行、又有缺陷期误登记的 8 位短 id 行时，
// 短 id 行是永远无法 resume 的截断脏数据，应被忽略、按完整 id 唯一命中，
// 而不是误报歧义。
func TestResolveSessionIDPrefixIgnoresShortIDRows(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "t.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}
	full := "01a1ec5d-bd8a-7253-a4ba-a6f28ab4d1ea"
	// 完整 id 行（真实会话）+ 短 id 脏行（缺陷期原样登记的截断 id）
	if _, err := database.UpsertAgentSession("codex", "codex|profile|"+full,
		&full, "/tmp/x", "topic", nil, nil); err != nil {
		t.Fatal(err)
	}
	short := "01a1ec5d"
	if _, err := database.UpsertAgentSession("codex", "codex|profile|"+short,
		&short, "/tmp/x", "topic", nil, nil); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveSessionIDPrefix(database, "codex", "01a1ec5d")
	if err != nil || got != full {
		t.Fatalf("短前缀应唯一解析到完整 id: got=%q err=%v", got, err)
	}
}
