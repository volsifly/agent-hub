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

	"xiaoman/internal/config"
)

func TestManagerResumeFailureDoesNotStartThread(t *testing.T) {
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
	check := func(info map[string]any) {
		t.Helper()
		if info["status"] != "failed" || info["resume_failed"] != true || info["session_reused"] != false || info["cli_session_id"] != "01a1e82b" || !strings.Contains(info["error"].(string), "未新建会话") {
			t.Fatalf("unexpected resume result: %v", info)
		}
	}
	check(exitInfo)
	select {
	case p := <-payloadCh:
		check(p)
	case <-time.After(2 * time.Second):
		t.Fatalf("超时：未收到完成事件")
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.resumeCalls != 1 || fs.startCalls != 0 {
		t.Errorf("resume/start 调用次数=%d/%d，期望 1/0", fs.resumeCalls, fs.startCalls)
	}
}
