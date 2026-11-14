// Package events 事件总线：Go channel + 单 worker goroutine（对应 app/events.py 的 asyncio.Queue + _worker）。
package events

import (
	"context"
	"fmt"
	"log"
	"strings"
)

// 事件类型常量（对应 events.py 的 USER_MESSAGE / TASK_COMPLETED / EMAIL / SYSTEM）。
const (
	TypeUserMessage   = "user_message"
	TypeTaskCompleted = "task_completed"
	TypeEmail         = "email"
	TypeSystem        = "system"
)

// Event 内部事件（payload 摊平为结构化字段，语义与 events.Event.payload 一致）。
type Event struct {
	Type      string         // user_message | task_completed | email | system
	SessionID string         // 共享会话（config.SharedSessionID）
	Name      string         // 事件名（外部事件的 event_name；内部事件可为空）
	Channel   string         // 来源渠道 web/dingtalk/wechat/api…
	Source    string         // 更细来源
	Content   string         // 事件内容
	EventID   int64          // event_logs.id（外部事件落库 id）
	Payload   map[string]any // 原始 payload（hook 完成通知等）
	Metadata  map[string]any
}

// Describe 事件的人类可读描述（对应 events.Event.describe，供调度员输入）。
func (e Event) Describe() string {
	p := e.Payload
	switch e.Type {
	case TypeUserMessage:
		channel := strAny(p, "channel")
		if channel == "" {
			channel = "unknown"
		}
		return fmt.Sprintf("[输入事件: 用户消息 | 渠道: %s]\n用户说：%s", channel, strAny(p, "content"))
	case TypeTaskCompleted:
		durationMs := 0.0
		if v, ok := p["duration_ms"].(float64); ok {
			durationMs = v
		}
		// 事件文本直接带会话归属：同一 CLI session 的多次事件可据此归组
		sessionPart := ""
		if sid := strAny(p, "cli_session_id"); sid != "" {
			sessionPart = fmt.Sprintf("，会话 [session: %s]", sid)
		}
		out := fmt.Sprintf(
			"[输入事件: 任务完成钩子]\n任务 %s 已执行结束（agent=%s，状态=%s，退出码=%v，耗时 %.1fs%s）。\n"+
				"原始任务：%s\n执行输出节选：\n%s",
			strAny(p, "task_id"), strAny(p, "agent"), strAny(p, "status"),
			p["exit_code"], durationMs/1000, sessionPart, strAny(p, "task"), strAny(p, "output_tail"))
		if qd := strAny(p, "quota_delta"); qd != "" {
			out += "\n本次用量增量：" + qd
		}
		return out
	case TypeEmail:
		return fmt.Sprintf("[输入事件: 邮件]\n发件人：%s\n主题：%s\n正文：%s",
			strAny(p, "from"), strAny(p, "subject"), truncateRunes(strAny(p, "body"), 2000))
	default: // system
		head := fmt.Sprintf("事件「%s」（渠道 %s", strAny(p, "event_name"), strAny(p, "channel"))
		if src := strAny(p, "source"); src != "" {
			head += "，来源 " + src
		}
		content := truncateRunes(strAny(p, "content"), 4000)
		return fmt.Sprintf("[输入事件: 系统事件]\n%s）\n内容：%s", head, content)
	}
}

func strAny(p map[string]any, key string) string {
	if p == nil {
		return ""
	}
	switch v := p[key].(type) {
	case string:
		return v
	case nil:
		return ""
	default:
		return fmt.Sprintf("%v", v)
	}
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// Handler 事件处理器（pipeline.handle_event 的对应物）。
type Handler func(ctx context.Context, e Event)

// Bus 事件总线。
type Bus struct {
	ch      chan Event
	handler Handler
	cancel  context.CancelFunc
	done    chan struct{}
}

// NewBus 创建总线，buf 为队列容量（Python 版 asyncio.Queue 无界，这里给出界 + 满时阻塞语义）。
func NewBus(buf int) *Bus {
	if buf <= 0 {
		buf = 256
	}
	return &Bus{ch: make(chan Event, buf), done: make(chan struct{})}
}

// Start 启动 worker。
func (b *Bus) Start(handler Handler) {
	if b.handler != nil {
		return
	}
	b.handler = handler
	ctx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	go func() {
		defer close(b.done)
		for {
			select {
			case <-ctx.Done():
				return
			case e := <-b.ch:
				// 消费者不许挂：任何 panic 都吞掉并记日志（对应 events._worker 的 recover 语义）
				func() {
					defer func() {
						if r := recover(); r != nil {
							log.Printf("[events] 事件处理 panic %s: %v", e.Type, r)
						}
					}()
					func() {
						defer func() {
							if r := recover(); r != nil {
								log.Printf("[events] 事件处理异常 %s: %v", e.Type, r)
							}
						}()
						log.Printf("[events] 开始处理事件: %s session=%s", e.Type, e.SessionID)
						b.handler(ctx, e)
						log.Printf("[events] 事件处理完成: %s session=%s", e.Type, e.SessionID)
					}()
				}()
			}
		}
	}()
	log.Printf("[events] 事件总线已启动")
}

// Stop 停止 worker（等待退出）。
func (b *Bus) Stop() {
	if b.cancel != nil {
		b.cancel()
		<-b.done
	}
}

// Emit 投递事件（对应 events.emit；队列满时阻塞，保证不丢）。
func (b *Bus) Emit(e Event) error {
	if b.handler == nil {
		return fmt.Errorf("事件总线未启动")
	}
	e.Channel = strings.TrimSpace(e.Channel)
	b.ch <- e
	log.Printf("[events] 事件入队: %s session=%s", e.Type, e.SessionID)
	return nil
}
