// Package events 事件总线：Go channel + 单 worker goroutine（对应 app/events.py 的 asyncio.Queue + _worker）。
package events

import (
	"context"
	"fmt"
	"log"
	"strings"

	"xiaoman/internal/outputclean"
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
			p["exit_code"], durationMs/1000, sessionPart, strAny(p, "task"),
			// 展示层清洗：调度员看到的是剔掉 [acp][tool] / [notify:] 等协议噪音后的
			// 正文节选；完整原始 tail 仍在事件载荷 output/output_tail 里供落账与诊断。
			outputclean.Clean(strAny(p, "agent"), strAny(p, "output_tail"),
				outputclean.DefaultMaxChars))
		if failure := strAny(p, "error"); failure != "" {
			out += "\n错误信息：" + failure
		}
		if qd := strAny(p, "quota_delta"); qd != "" {
			out += "\n本次用量增量：" + qd
		}
		return out
	case TypeEmail:
		// 批次摘要事件（独立邮件程序 mailpoll 一轮多封聚合，经 /api/events
		// 回调时 payload 嵌套在 payload.payload 下，两种位置都识别）：
		// 批次文本已由投递方拼装完整，直接透传给调度员统一判断。
		if isBatchEmailPayload(p) {
			return e.Content
		}
		// 邮件事件（后台轮询/外部推送）：发件人、时间、主题、附件清单、正文摘要
		// 一次带全，调度员据此判断是否回复/归档/转办。
		out := fmt.Sprintf("[输入事件: 邮件]\n发件人：%s\n时间：%s\n主题：%s",
			strAny(p, "from"), strAny(p, "date"), strAny(p, "subject"))
		if uid := strAny(p, "uid"); uid != "" {
			out += fmt.Sprintf("\nUID：%s（读完整正文用 mail_read，回复用 mail_send）", uid)
		}
		if mailbox := strAny(p, "mailbox"); mailbox != "" {
			out += "\n文件夹：" + mailbox
		}
		if atts := strSliceAny(p, "attachments"); len(atts) > 0 {
			out += "\n附件：" + strings.Join(atts, "、")
		} else {
			out += "\n附件：无"
		}
		out += "\n正文摘要：\n" + truncateRunes(strAny(p, "body"), 2000)
		out += "\n（收到新邮件：可询问用户是否需要回复 / 归档 / 转办；无需打扰用户时可自行判断处理。）"
		return out
	default: // system
		head := fmt.Sprintf("事件「%s」（渠道 %s", strAny(p, "event_name"), strAny(p, "channel"))
		if src := strAny(p, "source"); src != "" {
			head += "，来源 " + src
		}
		// 源头会话 id 随描述带出（codex hook 等事件）：调度员据此可续接该 CLI 会话
		if sid := strAny(p, "cli_session_id"); sid != "" {
			head += "，会话 [session: " + sid + "]"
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

// isBatchEmailPayload 是否邮件批次事件：batch 标志在事件载荷顶层，或（经
// /api/events 外部回调时）嵌套在 payload.payload 里。
func isBatchEmailPayload(p map[string]any) bool {
	if b, _ := p["batch"].(bool); b {
		return true
	}
	inner, ok := p["payload"].(map[string]any)
	if !ok {
		return false
	}
	b, _ := inner["batch"].(bool)
	return b
}

// strSliceAny 取字符串切片载荷（兼容 []string 与 []any 两种编码）。
func strSliceAny(p map[string]any, key string) []string {
	if p == nil {
		return nil
	}
	switch v := p[key].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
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
