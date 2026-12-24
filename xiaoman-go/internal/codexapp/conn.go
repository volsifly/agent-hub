// Package codexapp Codex App Server 接入层。
//
// 用常驻 app-server 子进程（或共享 daemon 连接）+ stdio JSON-RPC 2.0 替代
// 一次性 `codex exec` 子进程：
//   - initialize 握手 → thread/start / thread/resume（可接外部 rollout 的 session uuid）
//     → turn/start；
//   - 流式收集通知：assistant 文本（item/agentMessage/delta）、todo/plan
//     （item/plan/delta）、命令输出（item/commandExecution/outputDelta）、
//     item 生命周期（item/started|completed）、turn 结果（turn/completed）；
//   - 审批请求（execCommandApproval / applyPatchApproval /
//     item/commandExecution/requestApproval / item/fileChange/requestApproval 等）
//     按可配置策略处理：默认只读/白名单命令自动放行，其余拒绝并上报。
//
// 协议事实（codex-cli 0.167.1 实测，schema 由 `codex app-server generate-json-schema`
// 生成）：创建轮次的方法名是 `turn/start`（不是 turn/create）。
package codexapp

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
)

// RPCError JSON-RPC 2.0 error 对象。
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if len(e.Data) > 0 {
		return fmt.Sprintf("rpc error %d: %s (%s)", e.Code, e.Message, string(e.Data))
	}
	return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message)
}

// Message JSON-RPC 2.0 消息（请求 / 响应 / 通知通用形状）。
type Message struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// ServerHandler server → client 请求（审批等）处理器：返回 result 或 error。
type ServerHandler interface {
	HandleServerRequest(ctx context.Context, method string, params json.RawMessage) (any, error)
}

// conn 一条 app-server JSON-RPC 连接（stdio / unix / ws 统一按行 JSON 帧处理）。
// 并发安全：call 可多 goroutine 并发；通知经 onNotify 广播；server 请求交给 handler。
type conn struct {
	rwc      io_ReadWriteCloser
	handler  ServerHandler
	onNotify func(method string, params json.RawMessage)
	onDeath  func(err error)

	writeMu sync.Mutex
	mu      sync.Mutex
	pending map[string]chan *Message
	nextID  int64
	done    chan struct{}
	once    sync.Once
	readErr error
}

// io_ReadWriteCloser 便于在本包内引用而不额外命名冲突。
type io_ReadWriteCloser interface {
	Read(p []byte) (int, error)
	Write(p []byte) (int, error)
	Close() error
}

func newConn(rwc io_ReadWriteCloser, handler ServerHandler,
	onNotify func(string, json.RawMessage), onDeath func(error)) *conn {
	c := &conn{
		rwc:      rwc,
		handler:  handler,
		onNotify: onNotify,
		onDeath:  onDeath,
		pending:  map[string]chan *Message{},
		done:     make(chan struct{}),
	}
	go c.readLoop()
	return c
}

// alive 连接是否仍在（reader 未退出）。
func (c *conn) alive() bool {
	select {
	case <-c.done:
		return false
	default:
		return true
	}
}

// closed 返回连接关闭信号通道。
func (c *conn) closed() <-chan struct{} { return c.done }

// readErr 返回 reader 退出原因（连接已死时）。
func (c *conn) deathErr() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.readErr
}

func (c *conn) close() error {
	var err error
	c.once.Do(func() {
		err = c.rwc.Close()
	})
	return err
}

func marshalParams(params any) json.RawMessage {
	if params == nil {
		return nil
	}
	b, err := json.Marshal(params)
	if err != nil {
		return nil
	}
	return b
}

func (c *conn) write(msg *Message) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.rwc.Write(b)
	return err
}

// call 发送请求并等待响应。
func (c *conn) call(ctx context.Context, method string, params any, result any) error {
	if !c.alive() {
		return fmt.Errorf("app-server 连接已关闭: %w", c.deathErr())
	}
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan *Message, 1)
	key := fmt.Sprintf("%d", id)
	c.pending[key] = ch
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.pending, key)
		c.mu.Unlock()
	}()

	req := &Message{JSONRPC: "2.0", ID: json.RawMessage(key), Method: method, Params: marshalParams(params)}
	if err := c.write(req); err != nil {
		return fmt.Errorf("发送 %s 请求失败: %w", method, err)
	}
	var resp *Message
	select {
	case resp = <-ch:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		// 服务端发送响应后立即断开时，优先消费已收到的结果，避免误报续接失败。
		select {
		case resp = <-ch:
		default:
			return fmt.Errorf("app-server 连接已关闭: %w", c.deathErr())
		}
	}
	if resp.Error != nil {
		return resp.Error
	}
	if result != nil && len(resp.Result) > 0 {
		if err := json.Unmarshal(resp.Result, result); err != nil {
			return fmt.Errorf("解析 %s 响应失败: %w", method, err)
		}
	}
	return nil
}

// notify 发送通知（无 id，无响应）。
func (c *conn) notify(method string, params any) error {
	return c.write(&Message{JSONRPC: "2.0", Method: method, Params: marshalParams(params)})
}

// readLoop 逐条读取 JSON 消息并分发：响应 / server 请求 / 通知。
func (c *conn) readLoop() {
	dec := json.NewDecoder(c.rwc)
	var readErr error
	for {
		var msg Message
		if err := dec.Decode(&msg); err != nil {
			readErr = err
			break
		}
		c.dispatch(&msg)
	}
	c.mu.Lock()
	c.readErr = readErr
	pending := c.pending
	c.pending = map[string]chan *Message{}
	c.mu.Unlock()
	close(c.done)
	// 唤醒所有等待者
	for _, ch := range pending {
		select {
		case ch <- &Message{Error: &RPCError{Code: -32000, Message: "app-server 连接已关闭"}}:
		default:
		}
	}
	if c.onDeath != nil {
		c.onDeath(readErr)
	}
}

func (c *conn) dispatch(msg *Message) {
	switch {
	case len(msg.ID) > 0 && msg.Method == "" && (len(msg.Result) > 0 || msg.Error != nil):
		// 响应
		c.mu.Lock()
		ch, ok := c.pending[string(msg.ID)]
		c.mu.Unlock()
		if ok {
			select {
			case ch <- msg:
			default:
			}
		}
	case len(msg.ID) > 0 && msg.Method != "":
		// server → client 请求（审批等），必须回包
		var result any
		var rpcErr *RPCError
		func() {
			defer func() {
				if r := recover(); r != nil {
					result = nil
					rpcErr = &RPCError{Code: -32603, Message: fmt.Sprintf("handler panic: %v", r)}
				}
			}()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if c.handler == nil {
				rpcErr = &RPCError{Code: -32601, Message: "method not supported: " + msg.Method}
				return
			}
			res, err := c.handler.HandleServerRequest(ctx, msg.Method, msg.Params)
			if err != nil {
				rpcErr = &RPCError{Code: -32000, Message: err.Error()}
				return
			}
			result = res
		}()
		resp := &Message{JSONRPC: "2.0", ID: msg.ID}
		if rpcErr != nil {
			resp.Error = rpcErr
		} else {
			resp.Result = marshalParams(result)
		}
		_ = c.write(resp)
	case msg.Method != "":
		// 通知
		if c.onNotify != nil {
			c.onNotify(msg.Method, msg.Params)
		}
	}
}
