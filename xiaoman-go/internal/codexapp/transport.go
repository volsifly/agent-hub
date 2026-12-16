// transport.go app-server 连接载体：
//   - 默认：自起 `codex app-server --stdio` 子进程（本服务独占单例）；
//   - AGENT_HUB_CODEX_APPSERVER_ADDR=daemon|proxy：起 `codex app-server proxy`
//     子进程，桥接到本机常驻共享 daemon（多客户端共享同一实例，可与用户 TUI
//     共享活跃会话——这是消除写锁/占用冲突的唯一正解）；
//   - unix://PATH：直接连 Unix socket（daemon 控制 socket 与 ws 实例均可）；
//   - ws://HOST:PORT / wss://：连接用户已启动的 `codex app-server --listen ws://...` 实例。
package codexapp

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"

	"xiaoman/internal/config"
)

// codexNoApprovalEnv 方案①（用户已知悉风险并自愿选择）：codex 免审批配套环境变量。
// 集中定义、单一来源，仅注入 codex 子进程（见 spawnChild），不污染其它 agent 进程。
// 保持 appserver/thread 会话续接能力不变——与方案②（MODE=exec）不同，不切换运行模式。
var codexNoApprovalEnv = []string{
	"APPROVAL=allow_all",
	"SANDBOX=danger-full-access",
	"ASK_FOR_APPROVAL=never",
}

// transport 一条已建立的 app-server 载体。
type transport struct {
	rwc    io.ReadWriteCloser
	kill   func()      // 终止子进程（无子进程为 nil）
	desc   string      // 日志用描述
	stderr *syncBuffer // 子进程 stderr 环形缓冲（诊断用）
}

// spawnChild 以独立进程组拉起 codex app-server 相关子命令，返回 stdio 载体。
func spawnChild(argv []string, desc string) (*transport, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	// 方案①：在 codex app-server 子进程启动时显式注入免审批环境变量（追加在
	// os.Environ() 之后，覆盖同名继承值）。仅作用于该 codex 子进程。
	cmd.Env = append(os.Environ(), codexNoApprovalEnv...)
	// 独立进程组便于整体终止；Pdeathsig：调度进程意外退出时子进程随之退出，不留孤儿
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGTERM}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	errBuf := &syncBuffer{limit: 8192}
	cmd.Stderr = errBuf
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 %s 失败: %w", desc, err)
	}
	// 收尸 goroutine：进程退出即回收，避免僵尸
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	return &transport{
		rwc:    stdioRWC{reader: stdout, writer: stdin, closer: stdin},
		stderr: errBuf,
		desc:   desc,
		kill: func() {
			_ = stdin.Close()
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
				<-done
			}
		},
	}, nil
}

// dialTransport 按配置建立 app-server 连接载体。
func dialTransport(cfg *config.Config) (*transport, error) {
	addr := strings.TrimSpace(cfg.CodexAppServerAddr)
	switch {
	case addr == "":
		return spawnChild([]string{"codex", "app-server", "--stdio"}, "codex app-server --stdio")
	case addr == "daemon" || addr == "proxy":
		return spawnChild([]string{"codex", "app-server", "proxy"}, "codex app-server proxy")
	case strings.HasPrefix(addr, "unix://"):
		path := strings.TrimPrefix(addr, "unix://")
		if path == "" {
			// 裸 unix://：默认连本机 codex daemon 控制 socket（与 `codex app-server proxy` 同源）
			if home, herr := os.UserHomeDir(); herr == nil {
				candidate := filepath.Join(home, ".codex", "app-server-control", "app-server-control.sock")
				if _, serr := os.Stat(candidate); serr == nil {
					path = candidate
				}
			}
		}
		if path == "" {
			return nil, fmt.Errorf("AGENT_HUB_CODEX_APPSERVER_ADDR unix:// 缺少 socket 路径")
		}
		d := websocket.Dialer{HandshakeTimeout: 15 * time.Second, NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "unix", path)
		}}
		ws, resp, err := d.Dial("ws://localhost/rpc", nil)
		if resp != nil && resp.Body != nil {
			defer resp.Body.Close()
		}
		if err != nil {
			return nil, fmt.Errorf("连接 app-server socket %s 失败: %w", path, err)
		}
		return &transport{rwc: newWSRWC(ws), desc: "unix://" + path}, nil
	case strings.HasPrefix(addr, "ws://"), strings.HasPrefix(addr, "wss://"):
		return dialWS(addr)
	case !strings.Contains(addr, "://") && strings.Contains(addr, ":"):
		// 裸 host:port 视为 WebSocket（对应 --listen ws://host:port）
		return dialWS("ws://" + addr)
	default:
		return nil, fmt.Errorf("不支持的 AGENT_HUB_CODEX_APPSERVER_ADDR: %q（支持 daemon|proxy|unix://PATH|ws://HOST:PORT）", addr)
	}
}

// dialWS 连接 WebSocket 形态的 app-server。
func dialWS(addr string) (*transport, error) {
	d := websocket.Dialer{HandshakeTimeout: 15 * time.Second}
	ws, resp, err := d.Dial(addr, nil)
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("连接 app-server %s 失败: %w", addr, err)
	}
	return &transport{rwc: newWSRWC(ws), desc: addr}, nil
}

// wsRWC 把 gorilla WebSocket 适配成 io.ReadWriteCloser（消息边界内按字节流读取）。
type wsRWC struct {
	ws *websocket.Conn
	r  io.Reader
	wm sync.Mutex
}

func newWSRWC(ws *websocket.Conn) *wsRWC { return &wsRWC{ws: ws} }

func (w *wsRWC) Read(p []byte) (int, error) {
	for w.r == nil {
		_, r, err := w.ws.NextReader()
		if err != nil {
			return 0, err
		}
		w.r = r
	}
	n, err := w.r.Read(p)
	if err == io.EOF {
		w.r = nil
		return n, nil
	}
	return n, err
}

func (w *wsRWC) Write(p []byte) (int, error) {
	w.wm.Lock()
	defer w.wm.Unlock()
	if err := w.ws.WriteMessage(websocket.TextMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *wsRWC) Close() error { return w.ws.Close() }

// stdioRWC 子进程 stdin/stdout 组合。
type stdioRWC struct {
	reader io.Reader
	writer io.Writer
	closer io.Closer
}

func (s stdioRWC) Read(p []byte) (int, error)  { return s.reader.Read(p) }
func (s stdioRWC) Write(p []byte) (int, error) { return s.writer.Write(p) }
func (s stdioRWC) Close() error                { return s.closer.Close() }

// syncBuffer 线程安全的截断缓冲（子进程 stderr 诊断用）。
type syncBuffer struct {
	mu    sync.Mutex
	buf   []byte
	limit int
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.buf) < b.limit {
		remain := b.limit - len(b.buf)
		if len(p) > remain {
			b.buf = append(b.buf, p[:remain]...)
		} else {
			b.buf = append(b.buf, p...)
		}
	}
	return len(p), nil
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
