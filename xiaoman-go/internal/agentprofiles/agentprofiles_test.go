package agentprofiles

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testSessionID = "01a1c984-9491-7ad2-851d-f28f76bac862"
	testCWD       = "/home/volsifly/work/hongling"
)

// sessionMetaLine 构造 rollout 首行的 session_meta 元数据行（真实结构简化版）。
func sessionMetaLine(id, cwd string) string {
	return `{"timestamp":"2026-11-11T07:32:03.571Z","ordinal":0,"type":"session_meta",` +
		`"payload":{"session_id":"` + id + `","id":"` + id + `",` +
		`"timestamp":"2026-11-11T07:31:11.641Z","cwd":"` + cwd + `",` +
		`"originator":"codex-tui","cli_version":"0.167.1","source":"vscode"}}`
}

// msgLines 构造元数据之后的消息行：事件行 + 带 msg_ 前缀 id 的开发者/用户消息行。
// 这些行的 payload 里也有 id（msg_xxx）和 thread_id，但都不是 session id。
func msgLines(userText string) []string {
	return []string{
		`{"timestamp":"2026-11-12T02:19:13.315Z","ordinal":1,"type":"event_msg",` +
			`"payload":{"type":"thread_settings_applied","thread_id":"` + testSessionID + `",` +
			`"thread_settings":{"model":"gpt-6.1","cwd":"` + testCWD + `"}}}`,
		`{"timestamp":"2026-11-12T02:19:15.664Z","ordinal":2,"type":"response_item",` +
			`"payload":{"type":"message","id":"msg_01a1cd8d-5b4f-7bb0-b4e9-8411974abced",` +
			`"role":"developer","content":[{"type":"input_text","text":"You are Codex"}]}}`,
		`{"timestamp":"2026-11-12T02:19:16.000Z","ordinal":3,"type":"response_item",` +
			`"payload":{"type":"message","id":"msg_01a1cd8d-5b4f-7bb0-b4e9-8411974abced",` +
			`"role":"user","content":[{"type":"input_text","text":"` + userText + `"}]}}`,
	}
}

func writeRollout(t *testing.T, dir, name string, lines ...string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatalf("写测试文件失败: %v", err)
	}
	return path
}

// TestScanCodexDirMultiLineJSONL 多行 JSONL（首行元数据 + 后续消息行）应能取出 UUID 与 cwd。
func TestScanCodexDirMultiLineJSONL(t *testing.T) {
	dir := t.TempDir()
	dayDir := filepath.Join(dir, "2026", "11", "11")
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeRollout(t, dayDir,
		"rollout-2026-11-11T15-31-11-"+testSessionID+".jsonl",
		append([]string{sessionMetaLine(testSessionID, testCWD)}, msgLines("帮我修复 rollout 扫描 bug")...)...)
	// 干扰文件：非 rollout 前缀 / 非 .jsonl 后缀，均不应登记
	writeRollout(t, dayDir, "notes.txt", "hello")
	writeRollout(t, dayDir, "other.jsonl",
		sessionMetaLine("22222222-3333-4444-5555-666666666666", "/tmp"))

	items := scanCodexDir(dir)
	if len(items) != 1 {
		t.Fatalf("应登记 1 条，实际 %d 条: %v", len(items), items)
	}
	it := items[0]
	if it["agent"] != "codex" {
		t.Errorf("agent=%q", it["agent"])
	}
	if it["cli_session_id"] != testSessionID {
		t.Errorf("cli_session_id=%q, 期望 %q", it["cli_session_id"], testSessionID)
	}
	if it["project_path"] != testCWD {
		t.Errorf("project_path=%q, 期望 %q", it["project_path"], testCWD)
	}
	if want := "帮我修复 rollout 扫描 bug"; it["topic"] != want {
		t.Errorf("topic=%q, 期望 %q", it["topic"], want)
	}
}

// TestScanCodexDirCorruptFirstLine 首行损坏但第二行是有效元数据时，应继续向后扫描并取出会话。
func TestScanCodexDirCorruptFirstLine(t *testing.T) {
	dir := t.TempDir()
	secondID := "0f9c7a4e-1111-4222-8333-9abcdef00001"
	writeRollout(t, dir, "rollout-broken-first.jsonl",
		// 首行被截断损坏（模拟写入中断）
		`{"timestamp":"2026-11-11T07:32:03.571Z","ordinal":0,"type":"session_meta","payload":{"session_id":"`+testSessionID+`"}`,
		// 第二行才是有效元数据
		sessionMetaLine(secondID, testCWD),
		msgLines("继续写回归测试")[2])

	items := scanCodexDir(dir)
	if len(items) != 1 {
		t.Fatalf("应登记 1 条，实际 %d 条: %v", len(items), items)
	}
	it := items[0]
	if it["cli_session_id"] != secondID {
		t.Errorf("cli_session_id=%q, 期望 %q", it["cli_session_id"], secondID)
	}
	if it["project_path"] != testCWD {
		t.Errorf("project_path=%q, 期望 %q", it["project_path"], testCWD)
	}
}

// TestScanCodexDirSkipsFilesWithoutMeta 纯损坏/无元数据文件不应登记，
// 也不能误把消息行里的 msg_ id 当成 session id。
func TestScanCodexDirSkipsFilesWithoutMeta(t *testing.T) {
	dir := t.TempDir()
	writeRollout(t, dir, "rollout-garbage.jsonl", "not json", `{"broken`, "plain text line")
	writeRollout(t, dir, "rollout-nometa.jsonl", msgLines("只有消息行没有元数据")...)
	writeRollout(t, dir, "rollout-good.jsonl",
		sessionMetaLine(testSessionID, testCWD), msgLines("正常文件")[2])

	items := scanCodexDir(dir)
	if len(items) != 1 {
		t.Fatalf("应只登记 1 条（good 文件），实际 %d 条: %v", len(items), items)
	}
	if items[0]["cli_session_id"] != testSessionID {
		t.Errorf("cli_session_id=%q, 期望 %q", items[0]["cli_session_id"], testSessionID)
	}
}

// TestScanCodexDirMissingRoot 目录不存在时应返回空且不 panic。
func TestScanCodexDirMissingRoot(t *testing.T) {
	if items := scanCodexDir(filepath.Join(t.TempDir(), "nope")); len(items) != 0 {
		t.Fatalf("期望空结果，实际 %v", items)
	}
}

// TestParseCodexRolloutMeta 逐行解析：损坏行计数跳过、消息行的 msg_ id 不误取。
func TestParseCodexRolloutMeta(t *testing.T) {
	input := strings.Join([]string{
		"not json at all",
		`{"type":"response_item","payload":{"id":"msg_xxx","role":"user","content":[]}}`,
		sessionMetaLine(testSessionID, testCWD),
	}, "\n")
	sid, cwd, malformed := parseCodexRolloutMeta(strings.NewReader(input))
	if sid != testSessionID {
		t.Errorf("sid=%q, 期望 %q", sid, testSessionID)
	}
	if cwd != testCWD {
		t.Errorf("cwd=%q, 期望 %q", cwd, testCWD)
	}
	if malformed != 1 {
		t.Errorf("malformedLines=%d, 期望 1", malformed)
	}
}

// TestParseCodexRolloutMetaIDOnly 老格式 session_meta 可能只有 payload.id（无 session_id）。
func TestParseCodexRolloutMetaIDOnly(t *testing.T) {
	input := `{"type":"session_meta","payload":{"id":"` + testSessionID + `","cwd":"` + testCWD + `"}}`
	sid, cwd, malformed := parseCodexRolloutMeta(strings.NewReader(input))
	if sid != testSessionID || cwd != testCWD || malformed != 0 {
		t.Fatalf("sid=%q cwd=%q malformed=%d", sid, cwd, malformed)
	}
}

// TestParseCodexRolloutMetaEmpty 空输入应返回空且不 panic。
func TestParseCodexRolloutMetaEmpty(t *testing.T) {
	if sid, cwd, malformed := parseCodexRolloutMeta(strings.NewReader("")); sid != "" || cwd != "" || malformed != 0 {
		t.Fatalf("sid=%q cwd=%q malformed=%d", sid, cwd, malformed)
	}
}

// TestFallbackScanSessionIDRequiresSameCwd 回归 run#812→#813→#850 的中毒链路：
// CodeBuddy 无头派发曾误抓用户在 /home/volsifly 的交互式会话 01a29648… 并绑定到
// hongling-spec-ai-auto-dev-4h，后续 --resume 全部空跑。兜底扫描必须严格限定同 cwd。
func TestFallbackScanSessionIDRequiresSameCwd(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	foreignCwd := filepath.Join(home, "work", "foreign")
	localCwd := filepath.Join(home, "work", "local")
	foreignDir := filepath.Join(home, ".codebuddy", "projects", strings.ReplaceAll(strings.TrimPrefix(foreignCwd, "/"), "/", "-"))
	localDir := filepath.Join(home, ".codebuddy", "projects", strings.ReplaceAll(strings.TrimPrefix(localCwd, "/"), "/", "-"))
	if err := os.MkdirAll(foreignDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		t.Fatal(err)
	}
	foreignSID := "01a29648-e657-7306-8a91-b5faf5ae6b12"
	localSID := "01a2a12d-e401-77db-8bb1-bc4534cdf5a1"
	write := func(dir, sid, cwd string) {
		// 使用真实 CodeBuddy JSONL 分行格式（cwd 在第 2 行，sessionId 在第 3 行）
		body := strings.Join([]string{
			`{"type":"message","role":"user"}`,
			`{"type":"file-history-snapshot","cwd":"` + cwd + `"}`,
			`{"type":"session-meta","sessionId":"` + sid + `"}`,
		}, "\n") + "\n"
		if err := os.WriteFile(filepath.Join(dir, sid+".jsonl"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(foreignDir, foreignSID, foreignCwd)
	// 只有其它目录的会话时，兜底必须返回空，绝不跨目录借用
	if got := FallbackScanSessionID("codebuddy", localCwd); got != "" {
		t.Fatalf("跨目录误命中: %q", got)
	}
	write(localDir, localSID, localCwd)
	if got := FallbackScanSessionID("codebuddy", localCwd); got != localSID {
		t.Fatalf("同 cwd 未命中: %q, 期望 %s", got, localSID)
	}
	// 空文件不是有效会话
	if err := os.WriteFile(filepath.Join(localDir, "00000000-0000-0000-0000-000000000000.jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := FallbackScanSessionID("codebuddy", localCwd); got != localSID {
		t.Fatalf("空 jsonl 影响了兜底结果: %q", got)
	}
}
