package agycli

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// TestSetConversationTitle_HTTPSuccessAndError 验证 setConversationTitle 的请求契约：
// 发送正确路径、Headers 与 JSON Body；遇到 HTTP 500 时返回错误供调用侧优雅降级。
func TestSetConversationTitle_HTTPSuccessAndError(t *testing.T) {
	var gotPath, gotCSRF, gotProto string
	var gotBody map[string]any
	statusCode := http.StatusOK

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotCSRF = r.Header.Get("x-antigravity-csrf-token")
		gotProto = r.Header.Get("Connect-Protocol-Version")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(statusCode)
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	t.Setenv("ANTIGRAVITY_LS_ADDRESS", addr)
	t.Setenv("ANTIGRAVITY_CSRF_TOKEN", "test-csrf-token")

	if err := setConversationTitle("conv-123", "修复小满任务标题"); err != nil {
		t.Fatalf("setConversationTitle 返回意外错误: %v", err)
	}
	if gotPath != "/product.v1.ConversationService/UpdateConversation" {
		t.Fatalf("path=%q", gotPath)
	}
	if gotCSRF != "test-csrf-token" || gotProto != "1" {
		t.Fatalf("headers csrf=%q proto=%q", gotCSRF, gotProto)
	}
	if gotBody["conversationId"] != "conv-123" {
		t.Fatalf("conversationId=%v", gotBody["conversationId"])
	}
	ann, _ := gotBody["annotations"].(map[string]any)
	if ann["title"] != "修复小满任务标题" {
		t.Fatalf("annotations.title=%v", ann["title"])
	}

	// HTTP 500 时应返回错误
	statusCode = http.StatusInternalServerError
	if err := setConversationTitle("conv-123", "失败测试"); err == nil {
		t.Fatalf("HTTP 500 应返回错误")
	}
}

// TestRunCustomCommandSkipsRealTitleHTTP 验证注入自定义 Command（测试场景）时，
// Run 不会向本机 cli-server 发起真实标题更新 HTTP 请求。
func TestRunCustomCommandSkipsRealTitleHTTP(t *testing.T) {
	orig := setTitleHook
	called := false
	setTitleHook = func(conversationID, title string) error {
		called = true
		return nil
	}
	defer func() { setTitleHook = orig }()

	workDir := t.TempDir()
	fakeBin, _ := writeFakeAgy(t, `
printf '{"conversation_id":"conv-custom-1","status":"SUCCESS","response":"ok\\n"}\n'
exit 0
`)

	var stdout, stderr bytes.Buffer
	rc := Run(Options{
		Cwd:          workDir,
		Command:      fakeBin,
		MetadataPath: filepath.Join(t.TempDir(), "none.json"),
		Stdin:        strings.NewReader("自定义命令不发真实HTTP"),
		Stdout:       &stdout,
		Stderr:       &stderr,
	})
	if rc != 0 {
		t.Fatalf("rc=%d, want 0", rc)
	}
	if called {
		t.Fatalf("注入自定义 opts.Command 时不应调用 setTitleHook")
	}
}
