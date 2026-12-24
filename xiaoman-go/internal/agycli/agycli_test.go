package agycli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeFakeAgy 在临时目录创建一个可执行 shell 脚本，模拟 agy CLI 行为并记录每次调用的 argv。
func writeFakeAgy(t *testing.T, scriptBody string) (binPath string, callsFile string) {
	t.Helper()
	dir := t.TempDir()
	callsFile = filepath.Join(dir, "calls.log")
	binPath = filepath.Join(dir, "fake-agy")
	script := "#!/bin/sh\n" +
		"echo \"$*\" >> " + shellQuote(callsFile) + "\n" +
		scriptBody + "\n"
	if err := os.WriteFile(binPath, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake-agy: %v", err)
	}
	return binPath, callsFile
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	raw := strings.TrimSpace(string(b))
	if raw == "" {
		return nil
	}
	return strings.Split(raw, "\n")
}

// TestRunStdoutFirstLineAndAutoProject 验证：
// 1) 自动匹配 cwd 对应的 project 并透传 --project 与 --model；
// 2) stdout 首行严格是 session_id=<id>，不含任何 [agy-cli] 诊断信息；
// 3) 诊断日志输出到 stderr。
func TestRunStdoutFirstLineAndAutoProject(t *testing.T) {
	workDir := t.TempDir()
	metaPath := filepath.Join(t.TempDir(), "conversation_metadata.json")
	meta := `{
  "conversations": {
    "c1": {
      "summary": {
        "ID": "c1",
        "UpdatedAt": "2026-12-23T01:00:00Z",
        "WorkspaceURIs": ["file://` + workDir + `"],
        "AppDataDir": "antigravity-cli",
        "ProjectID": "proj-auto-123"
      }
    }
  }
}`
	if err := os.WriteFile(metaPath, []byte(meta), 0o600); err != nil {
		t.Fatalf("write metadata: %v", err)
	}

	fakeBin, callsFile := writeFakeAgy(t, `
printf '{"conversation_id":"conv-new-1","status":"SUCCESS","response":"你好，已完成\\n"}'
exit 0
`)

	var stdout, stderr bytes.Buffer
	rc := Run(Options{
		Cwd:          workDir,
		Model:        "gemini-4-neon-low",
		Command:      fakeBin,
		MetadataPath: metaPath,
		Stdin:        strings.NewReader("帮我检查代码"),
		Stdout:       &stdout,
		Stderr:       &stderr,
	})
	if rc != 0 {
		t.Fatalf("rc=%d, want 0; stderr=%s", rc, stderr.String())
	}

	// stdout 首行必须是 session_id=conv-new-1
	outLines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
	if len(outLines) < 2 {
		t.Fatalf("stdout 行数不足: %q", stdout.String())
	}
	if outLines[0] != "session_id=conv-new-1" {
		t.Fatalf("stdout 首行=%q, 期望 %q", outLines[0], "session_id=conv-new-1")
	}
	if outLines[1] != "你好，已完成" {
		t.Fatalf("stdout 正文=%q, 期望 %q", outLines[1], "你好，已完成")
	}
	if strings.Contains(stdout.String(), "[agy-cli]") {
		t.Fatalf("stdout 不应混入诊断信息: %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "匹配到 project=proj-auto-123") {
		t.Fatalf("stderr 应包含 project 匹配诊断: %q", stderr.String())
	}

	// 验证传给 fake-agy 的参数
	calls := readLines(t, callsFile)
	if len(calls) != 1 {
		t.Fatalf("期望调用 1 次 agy，实际 %d 次: %v", len(calls), calls)
	}
	if !strings.Contains(calls[0], "--project proj-auto-123") ||
		!strings.Contains(calls[0], "--model gemini-4-neon-low") ||
		!strings.Contains(calls[0], "--print=帮我检查代码") {
		t.Fatalf("argv 不符合预期: %s", calls[0])
	}
}

// TestRunResumeInvalidSessionFallback_NonZeroExit 验证：
// --resume 目标会话不存在（agy 真实报错 exit=1 + JSON status=ERROR + "conversation ... not found"）时，
// 精准降级为去掉 --resume 重试新建，stdout 首行打印新 session_id，stderr 打 session_load_failed。
func TestRunResumeInvalidSessionFallback_NonZeroExit(t *testing.T) {
	workDir := t.TempDir()
	fakeBin, callsFile := writeFakeAgy(t, `
case "$*" in
  *"--resume old-dead-id"*)
    printf '{"conversation_id":"old-dead-id","status":"ERROR","response":"","error":"conversation \"old-dead-id\" not found","finished_reason":"error"}\n'
    echo 'error: conversation "old-dead-id" not found' >&2
    exit 1
    ;;
  *)
    printf '{"conversation_id":"conv-reborn-2","status":"SUCCESS","response":"已新建完成\\n"}\n'
    exit 0
    ;;
esac
`)

	var stdout, stderr bytes.Buffer
	rc := Run(Options{
		Cwd:          workDir,
		Resume:       "old-dead-id",
		Project:      "proj-1",
		Command:      fakeBin,
		MetadataPath: filepath.Join(t.TempDir(), "none.json"),
		Stdin:        strings.NewReader("继续上次任务"),
		Stdout:       &stdout,
		Stderr:       &stderr,
	})
	if rc != 0 {
		t.Fatalf("降级新建后应返回 0，实际 rc=%d; stderr=%s", rc, stderr.String())
	}

	outLines := strings.Split(strings.TrimRight(stdout.String(), "\n"), "\n")
	if len(outLines) == 0 || outLines[0] != "session_id=conv-reborn-2" {
		t.Fatalf("stdout 首行应为新 session_id，实际: %q", stdout.String())
	}
	if !strings.Contains(stderr.String(), "[agy-cli] session_load_failed:") {
		t.Fatalf("stderr 应包含 session_load_failed 标记: %q", stderr.String())
	}

	calls := readLines(t, callsFile)
	if len(calls) != 2 {
		t.Fatalf("期望调用 2 次（resume + 降级新建），实际 %d 次: %v", len(calls), calls)
	}
	if !strings.Contains(calls[0], "--resume old-dead-id") {
		t.Fatalf("第 1 次应带 --resume: %s", calls[0])
	}
	if strings.Contains(calls[1], "--resume") {
		t.Fatalf("第 2 次降级新建不应带 --resume: %s", calls[1])
	}
	if !strings.Contains(calls[1], "--project proj-1") {
		t.Fatalf("第 2 次仍应保留 --project: %s", calls[1])
	}
}

// TestRunResumeInvalidSessionFallback_ZeroExitJSONError 验证：
// 即使 agy 退出码为 0，只要 JSON status=ERROR 且明确指出 conversation/session 不存在，也同样降级新建。
func TestRunResumeInvalidSessionFallback_ZeroExitJSONError(t *testing.T) {
	workDir := t.TempDir()
	fakeBin, callsFile := writeFakeAgy(t, `
case "$*" in
  *"--resume stale-zero-exit"*)
    printf '{"conversation_id":"stale-zero-exit","status":"ERROR","response":"","error":"session expired or not found"}\n'
    exit 0
    ;;
  *)
    printf '{"conversation_id":"conv-reborn-3","status":"SUCCESS","response":"ok\\n"}\n'
    exit 0
    ;;
esac
`)

	var stdout, stderr bytes.Buffer
	rc := Run(Options{
		Cwd:          workDir,
		Resume:       "stale-zero-exit",
		Command:      fakeBin,
		MetadataPath: filepath.Join(t.TempDir(), "none.json"),
		Stdin:        strings.NewReader("hi"),
		Stdout:       &stdout,
		Stderr:       &stderr,
	})
	if rc != 0 {
		t.Fatalf("rc=%d, want 0; stderr=%s", rc, stderr.String())
	}
	if !strings.HasPrefix(stdout.String(), "session_id=conv-reborn-3\n") {
		t.Fatalf("stdout 首行=%q, 期望 session_id=conv-reborn-3", stdout.String())
	}
	calls := readLines(t, callsFile)
	if len(calls) != 2 {
		t.Fatalf("期望降级重试 2 次，实际 %d 次", len(calls))
	}
}

// TestRunResumeInvalidSessionFallback_ZeroExitJSONErrorNoStatus 验证：
// 即使退出码为 0 且 JSON 省略 status 字段，只要 error 明确指出会话不存在，也能正确降级新建。
func TestRunResumeInvalidSessionFallback_ZeroExitJSONErrorNoStatus(t *testing.T) {
	workDir := t.TempDir()
	fakeBin, callsFile := writeFakeAgy(t, `
case "$*" in
  *"--resume stale-no-status"*)
    printf '{"conversation_id":"stale-no-status","error":"conversation \"stale-no-status\" not found"}\n'
    exit 0
    ;;
  *)
    printf '{"conversation_id":"conv-reborn-5","status":"SUCCESS","response":"ok\\n"}\n'
    exit 0
    ;;
esac
`)

	var stdout, stderr bytes.Buffer
	rc := Run(Options{
		Cwd:          workDir,
		Resume:       "stale-no-status",
		Command:      fakeBin,
		MetadataPath: filepath.Join(t.TempDir(), "none.json"),
		Stdin:        strings.NewReader("hi"),
		Stdout:       &stdout,
		Stderr:       &stderr,
	})
	if rc != 0 {
		t.Fatalf("rc=%d, want 0; stderr=%s", rc, stderr.String())
	}
	if !strings.HasPrefix(stdout.String(), "session_id=conv-reborn-5\n") {
		t.Fatalf("stdout 首行=%q, 期望 session_id=conv-reborn-5", stdout.String())
	}
	calls := readLines(t, callsFile)
	if len(calls) != 2 {
		t.Fatalf("期望降级重试 2 次，实际 %d 次", len(calls))
	}
}

// TestRunResumeInvalidSessionFallback_StderrOnlyNonJSON 验证：
// 无结构化 JSON 输出、仅 stderr 明确报会话不存在（exit=1）时，仍能正确降级新建 session。
func TestRunResumeInvalidSessionFallback_StderrOnlyNonJSON(t *testing.T) {
	workDir := t.TempDir()
	fakeBin, callsFile := writeFakeAgy(t, `
case "$*" in
  *"--resume dead-stderr-only"*)
    echo 'error: conversation "dead-stderr-only" not found' >&2
    exit 1
    ;;
  *)
    printf '{"conversation_id":"conv-reborn-4","status":"SUCCESS","response":"stderr降级成功\\n"}\n'
    exit 0
    ;;
esac
`)

	var stdout, stderr bytes.Buffer
	rc := Run(Options{
		Cwd:          workDir,
		Resume:       "dead-stderr-only",
		Command:      fakeBin,
		MetadataPath: filepath.Join(t.TempDir(), "none.json"),
		Stdin:        strings.NewReader("hi"),
		Stdout:       &stdout,
		Stderr:       &stderr,
	})
	if rc != 0 {
		t.Fatalf("rc=%d, want 0; stderr=%s", rc, stderr.String())
	}
	if !strings.HasPrefix(stdout.String(), "session_id=conv-reborn-4\n") {
		t.Fatalf("stdout 首行=%q, 期望 session_id=conv-reborn-4", stdout.String())
	}
	if !strings.Contains(stderr.String(), "[agy-cli] session_load_failed:") {
		t.Fatalf("stderr 应包含 session_load_failed: %q", stderr.String())
	}
	calls := readLines(t, callsFile)
	if len(calls) != 2 {
		t.Fatalf("期望降级重试 2 次，实际 %d 次: %v", len(calls), calls)
	}
}

// TestRunResumeMixedLogsCounterexampleDoNotFallback 验证独立复核反例：
// JSON error="model bad-model not found"、stderr 含 "resuming conversation old"、退出码 1 时，
// 绝不得误判为会话失效去降级重试——必须只调用 1 次、保留非零退出码并原样透传原始错误内容。
func TestRunResumeMixedLogsCounterexampleDoNotFallback(t *testing.T) {
	workDir := t.TempDir()
	fakeBin, callsFile := writeFakeAgy(t, `
case "$*" in
  *"--resume old"*)
    printf '{"conversation_id":"old","status":"ERROR","response":"","error":"model bad-model not found","finished_reason":"error"}\n'
    echo 'resuming conversation old' >&2
    exit 1
    ;;
  *)
    printf '{"conversation_id":"should-not-happen","status":"SUCCESS","response":"不应走到这里\\n"}\n'
    exit 0
    ;;
esac
`)

	var stdout, stderr bytes.Buffer
	rc := Run(Options{
		Cwd:          workDir,
		Resume:       "old",
		Model:        "bad-model",
		Command:      fakeBin,
		MetadataPath: filepath.Join(t.TempDir(), "none.json"),
		Stdin:        strings.NewReader("hi"),
		Stdout:       &stdout,
		Stderr:       &stderr,
	})
	if rc != 1 {
		t.Fatalf("反例应保留非零退出码 1，实际 rc=%d; stdout=%q stderr=%q", rc, stdout.String(), stderr.String())
	}
	calls := readLines(t, callsFile)
	if len(calls) != 1 {
		t.Fatalf("反例不得降级重试，期望调用 1 次，实际 %d 次: %v", len(calls), calls)
	}
	if strings.Contains(stderr.String(), "session_load_failed") {
		t.Fatalf("反例不应打印 session_load_failed: %q", stderr.String())
	}
	if !strings.Contains(stderr.String(), "model bad-model not found") {
		t.Fatalf("反例必须透传原始 JSON 错误内容，实际 stderr=%q", stderr.String())
	}
	if !strings.Contains(stderr.String(), "resuming conversation old") {
		t.Fatalf("反例必须保留原始 stderr 内容，实际 stderr=%q", stderr.String())
	}
}

// TestRunResumeMixedLogsCounterexampleDoNotFallback_ZeroExit 验证独立复核反例的 exit 0 变体：
// JSON error="model bad-model not found"、stderr 含 "resuming conversation old"、退出码 0 时，
// 按 JSON error 路径处理且全局否决降级——只调用 1 次、返回非零退出码 1、原样透传错误且无降级标记。
func TestRunResumeMixedLogsCounterexampleDoNotFallback_ZeroExit(t *testing.T) {
	workDir := t.TempDir()
	fakeBin, callsFile := writeFakeAgy(t, `
case "$*" in
  *"--resume old"*)
    printf '{"conversation_id":"old","status":"ERROR","response":"","error":"model bad-model not found","finished_reason":"error"}\n'
    echo 'resuming conversation old' >&2
    exit 0
    ;;
  *)
    printf '{"conversation_id":"should-not-happen","status":"SUCCESS","response":"不应走到这里\\n"}\n'
    exit 0
    ;;
esac
`)

	var stdout, stderr bytes.Buffer
	rc := Run(Options{
		Cwd:          workDir,
		Resume:       "old",
		Model:        "bad-model",
		Command:      fakeBin,
		MetadataPath: filepath.Join(t.TempDir(), "none.json"),
		Stdin:        strings.NewReader("hi"),
		Stdout:       &stdout,
		Stderr:       &stderr,
	})
	if rc != 1 {
		t.Fatalf("exit 0 反例应返回非零退出码 1，实际 rc=%d; stdout=%q stderr=%q", rc, stdout.String(), stderr.String())
	}
	calls := readLines(t, callsFile)
	if len(calls) != 1 {
		t.Fatalf("exit 0 反例不得降级重试，期望调用 1 次，实际 %d 次: %v", len(calls), calls)
	}
	if strings.Contains(stderr.String(), "session_load_failed") {
		t.Fatalf("exit 0 反例不应打印 session_load_failed: %q", stderr.String())
	}
	if !strings.Contains(stderr.String(), "model bad-model not found") {
		t.Fatalf("exit 0 反例必须透传原始 JSON 错误内容，实际 stderr=%q", stderr.String())
	}
	if !strings.Contains(stderr.String(), "resuming conversation old") {
		t.Fatalf("exit 0 反例必须保留原始 stderr 内容，实际 stderr=%q", stderr.String())
	}
}

// TestRunResumeNonSessionErrorsDoNotFallback 验证：
// 当带 --resume 调用因鉴权、模型错误、网络超时、限流、混合日志、或二进制不存在而失败时，
// 绝不能误判为 session 失效而丢弃会话重试，必须只调用 1 次、透传原始错误内容并返回非 0 退出码。
func TestRunResumeNonSessionErrorsDoNotFallback(t *testing.T) {
	cases := []struct {
		name          string
		script        string
		wantCode      int
		wantErrSubstr []string
	}{
		{
			name: "鉴权失败不降级并透传错误",
			script: `
printf '{"conversation_id":"valid-id","status":"ERROR","response":"","error":"authentication required: token expired"}\n'
echo 'error: authentication required' >&2
exit 1
`,
			wantCode:      1,
			wantErrSubstr: []string{"authentication required: token expired", "error: authentication required"},
		},
		{
			name: "模型不存在不降级并透传错误",
			script: `
printf '{"conversation_id":"valid-id","status":"ERROR","response":"","error":"model \"bad-model\" not found"}\n'
exit 1
`,
			wantCode:      1,
			wantErrSubstr: []string{`model "bad-model" not found`},
		},
		{
			name: "网络超时exit2不降级并透传错误",
			script: `
echo 'network timeout connecting to backend' >&2
exit 2
`,
			wantCode:      2,
			wantErrSubstr: []string{"network timeout connecting to backend"},
		},
		{
			name: "exit0但JSON限流报错不降级并透传错误",
			script: `
printf '{"conversation_id":"valid-id","status":"ERROR","response":"","error":"rate limit exceeded"}\n'
exit 0
`,
			wantCode:      1,
			wantErrSubstr: []string{"rate limit exceeded"},
		},
		{
			name: "多行非JSON混合stderr不跨行误判并透传错误",
			script: `
echo 'resuming conversation valid-id' >&2
echo 'model bad-model not found' >&2
exit 1
`,
			wantCode:      1,
			wantErrSubstr: []string{"resuming conversation valid-id", "model bad-model not found"},
		},
		{
			name: "鉴权登录session过期不误判降级并透传错误",
			script: `
printf '{"conversation_id":"valid-id","status":"ERROR","response":"","error":"auth session expired, please login again"}\n'
exit 1
`,
			wantCode:      1,
			wantErrSubstr: []string{"auth session expired, please login again"},
		},
		{
			name: "exit0但JSON无status仅error非会话报错不吞错也不降级",
			script: `
printf '{"conversation_id":"valid-id","error":"backend internal failure"}\n'
exit 0
`,
			wantCode:      1,
			wantErrSubstr: []string{"backend internal failure"},
		},
		{
			name: "同行非会话加载失败提及conversation不误判",
			script: `
printf '{"conversation_id":"valid-id","status":"ERROR","response":"","error":"failed to load model for conversation valid-id"}\n'
exit 1
`,
			wantCode:      1,
			wantErrSubstr: []string{"failed to load model for conversation valid-id"},
		},
		{
			name: "混合stderr含resuming与invalid session token不误判降级",
			script: `
echo 'resuming conversation valid-id' >&2
echo 'error: invalid session token' >&2
exit 1
`,
			wantCode:      1,
			wantErrSubstr: []string{"resuming conversation valid-id", "invalid session token"},
		},
		{
			name: "session cookie失效不误判为对话失效",
			script: `
printf '{"conversation_id":"valid-id","status":"ERROR","response":"","error":"session cookie is invalid"}\n'
exit 1
`,
			wantCode:      1,
			wantErrSubstr: []string{"session cookie is invalid"},
		},
		{
			name: "cannot resume冒号后为模型错误不误判降级",
			script: `
echo 'cannot resume: model bad-model not found' >&2
exit 1
`,
			wantCode:      1,
			wantErrSubstr: []string{"cannot resume: model bad-model not found"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			fakeBin, callsFile := writeFakeAgy(t, tc.script)
			var stdout, stderr bytes.Buffer
			rc := Run(Options{
				Cwd:          workDir,
				Resume:       "valid-id",
				Command:      fakeBin,
				MetadataPath: filepath.Join(t.TempDir(), "none.json"),
				Stdin:        strings.NewReader("hi"),
				Stdout:       &stdout,
				Stderr:       &stderr,
			})
			if rc != tc.wantCode {
				t.Fatalf("rc=%d, want %d; stdout=%q stderr=%q", rc, tc.wantCode, stdout.String(), stderr.String())
			}
			calls := readLines(t, callsFile)
			if len(calls) != 1 {
				t.Fatalf("非会话错误不应降级重试，实际调用 %d 次: %v", len(calls), calls)
			}
			if strings.Contains(stderr.String(), "session_load_failed") {
				t.Fatalf("非会话错误不应打印 session_load_failed: %q", stderr.String())
			}
			for _, sub := range tc.wantErrSubstr {
				if !strings.Contains(stderr.String(), sub) {
					t.Fatalf("原始错误未透传，期望 stderr 包含 %q，实际 stderr=%q", sub, stderr.String())
				}
			}
		})
	}

	// 二进制不存在也不应降级，且原始错误必须透传
	t.Run("命令不存在不降级并透传错误", func(t *testing.T) {
		missingBin := "/nonexistent/path/to/agy-missing-bin"
		attempts := 0
		origExec := execAgyHook
		execAgyHook = func(bin, cwd, projectID, model, resumeID, task string) (*agyJSONResult, string, string, int, error) {
			attempts++
			return origExec(bin, cwd, projectID, model, resumeID, task)
		}
		t.Cleanup(func() { execAgyHook = origExec })

		var stdout, stderr bytes.Buffer
		rc := Run(Options{
			Cwd:          t.TempDir(),
			Resume:       "valid-id",
			Command:      missingBin,
			MetadataPath: filepath.Join(t.TempDir(), "none.json"),
			Stdin:        strings.NewReader("hi"),
			Stdout:       &stdout,
			Stderr:       &stderr,
		})
		if rc == 0 {
			t.Fatalf("命令不存在应返回非 0")
		}
		if attempts != 1 {
			t.Fatalf("命令不存在不应降级重试，期望启动尝试 1 次，实际 %d 次", attempts)
		}
		if strings.Contains(stderr.String(), "session_load_failed") {
			t.Fatalf("命令不存在不应触发 session_load_failed: %q", stderr.String())
		}
		if !strings.Contains(stderr.String(), missingBin) {
			t.Fatalf("命令不存在的原始错误未透传，期望包含 %q，实际 stderr=%q", missingBin, stderr.String())
		}
	})
}

// TestRunMergedLogFirstLine 验证 hook-runner 将 stdout+stderr 合并到同一文件时，
// session_id= 依然位于合并日志的第一行。
func TestRunMergedLogFirstLine(t *testing.T) {
	workDir := t.TempDir()
	fakeBin, _ := writeFakeAgy(t, `
printf '{"conversation_id":"conv-merged-9","status":"SUCCESS","response":"合并日志正文\\n"}\n'
exit 0
`)

	var merged bytes.Buffer
	rc := Run(Options{
		Cwd:          workDir,
		Command:      fakeBin,
		MetadataPath: filepath.Join(t.TempDir(), "none.json"),
		Stdin:        strings.NewReader("test"),
		Stdout:       &merged,
		Stderr:       &merged,
	})
	if rc != 0 {
		t.Fatalf("rc=%d, want 0", rc)
	}
	firstLine := strings.SplitN(merged.String(), "\n", 2)[0]
	if firstLine != "session_id=conv-merged-9" {
		t.Fatalf("合并日志首行=%q, 期望 %q; 全文=%q", firstLine, "session_id=conv-merged-9", merged.String())
	}
}

// TestRunResumeNoConversationFoundWithSessionID 验证缺陷 1：
// "No conversation found with session ID: old"（含 stderr exit 1 与 JSON exit 0 变体）
// 必须识别为会话失效并降级新建会话（调用 2 次）。
func TestRunResumeNoConversationFoundWithSessionID(t *testing.T) {
	cases := []struct {
		name   string
		script string
	}{
		{
			name: "stderr_exit1_NoConversationFoundWithSessionID",
			script: `
case "$*" in
  *"--resume old"*)
    echo 'No conversation found with session ID: old' >&2
    exit 1
    ;;
  *)
    printf '{"conversation_id":"conv-new-1","status":"SUCCESS","response":"ok-from-new\\n"}\n'
    exit 0
    ;;
esac
`,
		},
		{
			name: "json_exit0_NoConversationFoundWithSessionID",
			script: `
case "$*" in
  *"--resume old"*)
    printf '{"conversation_id":"","status":"ERROR","response":"","error":"No conversation found with session ID: old"}\n'
    exit 0
    ;;
  *)
    printf '{"conversation_id":"conv-new-2","status":"SUCCESS","response":"ok-from-new-json\\n"}\n'
    exit 0
    ;;
esac
`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			fakeBin, callsFile := writeFakeAgy(t, tc.script)
			var stdout, stderr bytes.Buffer
			rc := Run(Options{
				Cwd:          workDir,
				Resume:       "old",
				Command:      fakeBin,
				MetadataPath: filepath.Join(t.TempDir(), "none.json"),
				Stdin:        strings.NewReader("hi"),
				Stdout:       &stdout,
				Stderr:       &stderr,
			})
			if rc != 0 {
				t.Fatalf("rc=%d, want 0; stderr=%q", rc, stderr.String())
			}
			calls := readLines(t, callsFile)
			if len(calls) != 2 {
				t.Fatalf("调用次数=%d, 期望 2（降级新建）; calls=%v stderr=%q", len(calls), calls, stderr.String())
			}
			if !strings.Contains(stderr.String(), "session_load_failed") {
				t.Fatalf("stderr 应包含 session_load_failed: %q", stderr.String())
			}
			if !strings.HasPrefix(stdout.String(), "session_id=conv-new-") {
				t.Fatalf("stdout 首行应为新 session_id: %q", stdout.String())
			}
		})
	}
}

// TestRunResumeCrossLineVeto 验证缺陷 2：
// 无论 JSON error 还是 stderr 任一行出现明确非会话错误（鉴权/模型/权限等），
// 即使另一行或另一个流出现 "failed to load conversation"，也必须整体 veto 否决降级（只调用 1 次、透传原文）。
func TestRunResumeCrossLineVeto(t *testing.T) {
	cases := []struct {
		name          string
		script        string
		wantCode      int
		wantErrSubstr []string
	}{
		{
			name: "stderr跨行_先failed_to_load_conversation后authentication_required",
			script: `
echo 'failed to load conversation' >&2
echo 'authentication required' >&2
exit 1
`,
			wantCode:      1,
			wantErrSubstr: []string{"failed to load conversation", "authentication required"},
		},
		{
			name: "json多行error_先failed_to_load_conversation后authentication_required_exit0",
			script: `
printf '{"conversation_id":"","status":"ERROR","response":"","error":"failed to load conversation\\nauthentication required"}\n'
exit 0
`,
			wantCode:      1,
			wantErrSubstr: []string{"authentication required"},
		},
		{
			name: "json为failed_to_load_conversation但stderr出现authentication_required",
			script: `
echo 'authentication required' >&2
printf '{"conversation_id":"","status":"ERROR","response":"","error":"failed to load conversation"}\n'
exit 1
`,
			wantCode:      1,
			wantErrSubstr: []string{"failed to load conversation", "authentication required"},
		},
		{
			name: "方案A跨流否决_json为conversation_not_found但stderr出现auth_token失败_exit0返回1",
			script: `
echo 'error: auth token expired, authentication required' >&2
printf '{"conversation_id":"old","status":"ERROR","response":"","error":"conversation \"old\" not found"}\n'
exit 0
`,
			wantCode:      1,
			wantErrSubstr: []string{`conversation "old" not found`, "auth token expired, authentication required"},
		},
		{
			name: "方案A跨流否决_json为conversation_not_found但stderr出现auth_token失败_exit1",
			script: `
echo 'error: auth token expired, authentication required' >&2
printf '{"conversation_id":"old","status":"ERROR","response":"","error":"conversation \"old\" not found"}\n'
exit 1
`,
			wantCode:      1,
			wantErrSubstr: []string{`conversation "old" not found`, "auth token expired, authentication required"},
		},
		{
			name: "仅resuming_conversation_old不降级",
			script: `
echo 'resuming conversation old' >&2
exit 1
`,
			wantCode:      1,
			wantErrSubstr: []string{"resuming conversation old"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			fakeBin, callsFile := writeFakeAgy(t, tc.script)
			var stdout, stderr bytes.Buffer
			rc := Run(Options{
				Cwd:          workDir,
				Resume:       "old",
				Command:      fakeBin,
				MetadataPath: filepath.Join(t.TempDir(), "none.json"),
				Stdin:        strings.NewReader("hi"),
				Stdout:       &stdout,
				Stderr:       &stderr,
			})
			if rc != tc.wantCode {
				t.Fatalf("rc=%d, want %d; stderr=%q", rc, tc.wantCode, stderr.String())
			}
			calls := readLines(t, callsFile)
			if len(calls) != 1 {
				t.Fatalf("跨行非会话错误不应降级，调用次数=%d, want 1; calls=%v stderr=%q", len(calls), calls, stderr.String())
			}
			if strings.Contains(stderr.String(), "session_load_failed") {
				t.Fatalf("不应输出 session_load_failed: %q", stderr.String())
			}
			for _, sub := range tc.wantErrSubstr {
				if !strings.Contains(stderr.String(), sub) {
					t.Fatalf("原始错误未透传，期望包含 %q，实际 stderr=%q", sub, stderr.String())
				}
			}
		})
	}
}
