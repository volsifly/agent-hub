// turn_fallback_test.go thread/resume 失败回退新建的可见性：
// 输出尾部显著告警 + exit.json / 事件 payload 标记 resume_fallback（台账据此轮换）。
package codexapp

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xiaoman/internal/agentsessions"
	"xiaoman/internal/config"
)

func TestManagerResumeFallbackMarksNotice(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	fs := &fakeServer{t: t, conn: server, resumeFails: true}
	go fs.serve()

	payloadCh := make(chan map[string]any, 1)
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["event_name"] == "agent_completed" {
			if p, ok := body["payload"].(map[string]any); ok {
				select {
				case payloadCh <- p:
				default:
				}
			}
		}
		w.WriteHeader(200)
	}))
	defer hookSrv.Close()

	dir := t.TempDir()
	logPath := filepath.Join(dir, "r.log")
	exitPath := filepath.Join(dir, "r.exit.json")
	metaPath := filepath.Join(dir, "r.meta.json")
	cfg := newTestConfig(t, hookSrv.URL)
	mgr := NewManager(cfg)
	mgr.dialFn = func(*config.Config) (*transport, error) {
		return &transport{rwc: client, desc: "fake-pipe"}, nil
	}
	defer mgr.Close()
	if err := mgr.Prepare(); err != nil {
		t.Fatalf("Prepare 失败: %v", err)
	}
	mgr.Submit(Job{
		RunID: 9, SessionID: "default", Label: "Codex CLI",
		Prompt: "任务", Cwd: dir,
		CLISessionID: "01a1e82b",
		LogPath:      logPath, ExitPath: exitPath, MetaPath: metaPath,
		Timeout: 30 * time.Second, HookURL: hookSrv.URL,
		RetryTimes: 2, RetryInterval: 0.1,
		Payload: map[string]any{"agent": "codex"},
	})

	deadline := time.Now().Add(10 * time.Second)
	var exitInfo map[string]any
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(exitPath); err == nil {
			_ = json.Unmarshal(b, &exitInfo)
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if exitInfo == nil {
		t.Fatalf("超时：exit.json 未生成")
	}
	if exitInfo["resume_fallback"] != true {
		t.Errorf("exit.json 缺 resume_fallback: %v", exitInfo)
	}
	if exitInfo["requested_cli_session_id"] != "01a1e82b" {
		t.Errorf("requested_cli_session_id=%v，期望 01a1e82b", exitInfo["requested_cli_session_id"])
	}
	if exitInfo["cli_session_id"] != "thread-new-1" {
		t.Errorf("cli_session_id 应为实际新 thread id: %v", exitInfo["cli_session_id"])
	}
	logBytes, _ := os.ReadFile(logPath)
	if !strings.Contains(string(logBytes), "session 续接未生效") {
		t.Errorf("日志缺少续接失败告警：\n%s", logBytes)
	}
	select {
	case p := <-payloadCh:
		if p["resume_fallback"] != true {
			t.Errorf("事件 payload 缺 resume_fallback: %v", p)
		}
		if p["cli_session_id"] != "thread-new-1" {
			t.Errorf("payload cli_session_id=%v，期望实际新 thread id", p["cli_session_id"])
		}
		out, _ := p["output"].(string)
		if !strings.Contains(out, "session 续接未生效") {
			t.Errorf("output 尾部缺告警：%q", out)
		}
		// 告警行本身不得命中会话失效特征（任务已真实执行完毕，不应因告警文本
		// 被改判 failed 并触发全新会话自动重试——重复消耗）。
		for _, line := range strings.Split(out, "\n") {
			if strings.Contains(line, "session 续接未生效") {
				if agentsessions.LooksLikeResumeFailure(line) {
					t.Errorf("告警行命中了 invalid-session 特征：%q", line)
				}
				break
			}
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("超时：未收到完成事件")
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.resumeCalls != 1 || fs.startCalls != 1 {
		t.Errorf("resume/start 调用次数=%d/%d，期望 1/1", fs.resumeCalls, fs.startCalls)
	}
}
