package codexapp

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"xiaoman/internal/config"
)

func TestUnixTransportWebSocketRPC(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/rpc" {
			t.Errorf("path = %q", r.URL.Path)
		}
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer ws.Close()
		_, b, err := ws.ReadMessage()
		if err != nil {
			t.Error(err)
			return
		}
		var req Message
		if err := json.Unmarshal(b, &req); err != nil {
			t.Error(err)
			return
		}
		if req.Method != "initialize" {
			t.Errorf("method = %q", req.Method)
		}
		_ = ws.WriteJSON(map[string]any{"id": json.RawMessage(req.ID), "result": map[string]any{"ok": true}})
	})}
	go server.Serve(l)
	defer server.Close()
	tr, err := dialTransport(&config.Config{CodexAppServerAddr: "unix://" + path})
	if err != nil {
		t.Fatal(err)
	}
	c := newConn(tr.rwc, nil, nil, nil)
	defer c.close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var result struct {
		OK bool `json:"ok"`
	}
	if err := c.call(ctx, "initialize", map[string]any{}, &result); err != nil || !result.OK {
		t.Fatalf("result=%+v error=%v", result, err)
	}
}

// TestSpawnChildInjectsNoApprovalEnv 无害实测：spawnChild 启动的子进程确实收到
// 方案①的三个免审批环境变量（不触碰真实 codex / 不写任何文件）。
func TestSpawnChildInjectsNoApprovalEnv(t *testing.T) {
	tr, err := spawnChild([]string{"/bin/sh", "-c",
		`printf '%s|%s|%s' "$APPROVAL" "$SANDBOX" "$ASK_FOR_APPROVAL"`}, "env probe")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.kill()
	got, err := io.ReadAll(tr.rwc)
	if err != nil {
		t.Fatal(err)
	}
	const want = "allow_all|danger-full-access|never"
	if string(got) != want {
		t.Fatalf("子进程环境 = %q, 期望 %q", got, want)
	}
}

func TestLiveSharedDaemonResume(t *testing.T) {
	path := os.Getenv("XIAOMAN_TEST_SHARED_SOCKET")
	if path == "" {
		t.Skip("set XIAOMAN_TEST_SHARED_SOCKET for live daemon test")
	}
	m := NewManager(&config.Config{CodexAppServerAddr: "unix://" + path})
	c, err := m.getConn()
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	id := os.Getenv("XIAOMAN_TEST_THREAD_ID")
	if id == "" {
		t.Skip("set XIAOMAN_TEST_THREAD_ID to an idle existing session")
	}
	var resumed struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	if err := c.call(ctx, "thread/resume", map[string]any{"threadId": id}, &resumed); err != nil {
		t.Fatal(err)
	}
	if resumed.Thread.ID != id {
		t.Fatalf("resumed %q, expected %q", resumed.Thread.ID, id)
	}
}
