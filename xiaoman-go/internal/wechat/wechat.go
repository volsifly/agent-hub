// Package wechat 微信渠道适配层（对应 app/wechat.py + app/wechat_ilink.py）。
//
// 可插拔接入层：ilink（官方 ClawBot/ilink 协议 Python→Go 直连，默认）、
// webhook（通用 HTTP 桥接）、openclaw（骨架，不可用）。
// 入站统一进现有任务队列（channel="wechat"），出站由 transport.send_text 发回微信。
//
// 出站投递策略（对应 2026-11-12 诊断报告）：
//   - 只推「用户刚在微信说话后的即时回复」（channel='wechat' 的 assistant 回复）；
//   - sendmessage ret=-2（context_token 配额耗尽）按退避序列暂停出站
//     （1m→5m→15m→1h 封顶），收到新的微信入站消息立即复位恢复；
//   - 待发即时回复超保鲜期直接放弃并记录；积压达到阈值合并为一条发送。
package wechat

import (
	"fmt"
	"strings"
	"time"

	"xiaoman/internal/config"
)

// SilentMark 静默标记（不推送）。
const SilentMark = "[静默]"

// ImmediateReplyChannel 仅该渠道的 assistant 回复才推微信（推送类事件抑制）。
const ImmediateReplyChannel = "wechat"

// 协议常量（与官方插件源码一致）。
const (
	MessageTypeUser    = 1
	MessageTypeBot     = 2
	MessageStateFinish = 2
	ItemText           = 1
	ItemImage          = 2
	ItemVoice          = 3
	ItemFile           = 4
	ItemVideo          = 5
	StaleTokenErrcode  = -14
	QuotaErrcode       = -2
)

// IlinkAPIError ilink 接口错误（携带协议 ret 码）。
type IlinkAPIError struct {
	Msg string
	Ret *int
}

func (e *IlinkAPIError) Error() string { return e.Msg }

// QuotaExhausted 异常是否为 sendmessage ret=-2（配额耗尽）。
func QuotaExhausted(err error) bool {
	if e, ok := err.(*IlinkAPIError); ok {
		return e.Ret != nil && *e.Ret == QuotaErrcode
	}
	// 兼容只有消息文本的形态（正则解析 ret=-2）
	idx := strings.Index(err.Error(), "ret=-")
	if idx < 0 {
		return false
	}
	var code int
	if _, err2 := fmt.Sscanf(err.Error()[idx+4:], "%d", &code); err2 == nil {
		return code == QuotaErrcode
	}
	return false
}

// Transport 微信接入层接口（Strategy）。
type Transport interface {
	Name() string
	Available() (bool, string)
	Start(onMessage func(map[string]any)) error
	Stop()
	SendText(to, text string) error
	SendImage(to, path, filename string) error
	SendFile(to, path, filename, mimeType string) error
	OnInbound(payload map[string]any)
	ExtraStatus() map[string]any
	RefreshQR() map[string]any
	Connected() bool
	EnsureConnected() bool
	MarkDisconnected()
}

// WebhookTransport 通用 HTTP 桥接接入层。
type WebhookTransport struct {
	cfg  *config.Config
	http *httpClient
}

// NewWebhookTransport 构造 webhook 接入层。
func NewWebhookTransport(cfg *config.Config) *WebhookTransport {
	return &WebhookTransport{cfg: cfg, http: newHTTPClient(15 * time.Second)}
}

// Name 接入层名。
func (t *WebhookTransport) Name() string { return "webhook" }

// Available webhook 接入层需要配置出站目标。
func (t *WebhookTransport) Available() (bool, string) {
	if t.cfg.WechatWebhookURL == "" {
		return false, "WECHAT_WEBHOOK_URL 未配置（webhook 接入层没有出站目标）"
	}
	return true, ""
}

// Start 建立（webhook 型无需连接，空实现）。
func (t *WebhookTransport) Start(onMessage func(map[string]any)) error {
	logfGlobal("WebhookTransport 就绪，出站目标已配置（入站走 /api/wechat/callback）")
	return nil
}

// Stop 断开。
func (t *WebhookTransport) Stop() {}

// Connected 恒为 true（无连接态）。
func (t *WebhookTransport) Connected() bool { return true }

// EnsureConnected 恒为 true。
func (t *WebhookTransport) EnsureConnected() bool { return true }

// MarkDisconnected 无连接态，空实现。
func (t *WebhookTransport) MarkDisconnected() {}

// OnInbound 空实现。
func (t *WebhookTransport) OnInbound(payload map[string]any) {}

// ExtraStatus 无附加状态。
func (t *WebhookTransport) ExtraStatus() map[string]any { return map[string]any{} }

// RefreshQR 不支持。
func (t *WebhookTransport) RefreshQR() map[string]any {
	return map[string]any{"ok": false, "message": "当前接入层不支持二维码刷新"}
}

func (t *WebhookTransport) post(envelope map[string]any) error {
	if t.http == nil {
		return fmt.Errorf("WebhookTransport 未 start")
	}
	_, err := t.http.PostJSON(t.cfg.WechatWebhookURL, envelope, nil)
	return err
}

// SendText 出站文本。
func (t *WebhookTransport) SendText(to, text string) error {
	return t.post(map[string]any{"to": to, "msgtype": "text",
		"text": map[string]string{"content": text}})
}

// SendImage 出站图片（同机路径）。
func (t *WebhookTransport) SendImage(to, path, filename string) error {
	if filename == "" {
		filename = baseName(path)
	}
	return t.post(map[string]any{"to": to, "msgtype": "image",
		"image": map[string]string{"path": path, "filename": filename}})
}

// SendFile 出站文件。
func (t *WebhookTransport) SendFile(to, path, filename, mimeType string) error {
	if filename == "" {
		filename = baseName(path)
	}
	return t.post(map[string]any{"to": to, "msgtype": "file",
		"file": map[string]string{"path": path, "filename": filename, "mime": mimeType}})
}

// OpenclawTransport OpenClaw 网关接入层骨架（不可用：需宿主+扫码+重启）。
type OpenclawTransport struct{ cfg *config.Config }

// Name 接入层名。
func (t *OpenclawTransport) Name() string { return "openclaw" }

// Available 明确返回不可用（扫码/重启无法无人值守完成）。
func (t *OpenclawTransport) Available() (bool, string) {
	return false, ("未找到 openclaw 宿主。该 CLI 只是 OpenClaw 网关的微信插件安装器，" +
		"需先 `npm i -g openclaw`，再扫码 `openclaw channels login " +
		"--channel openclaw-weixin` 并 `openclaw gateway restart`。" +
		"扫码/重启无法无人值守完成，故本接入层默认禁用。")
}

// Start 不适用。
func (t *OpenclawTransport) Start(onMessage func(map[string]any)) error {
	return fmt.Errorf("openclaw 接入层不可用")
}

// Stop 空实现。
func (t *OpenclawTransport) Stop() {}

// SendText 未接线。
func (t *OpenclawTransport) SendText(to, text string) error {
	return fmt.Errorf("OpenclawTransport 未接线：需先完成宿主安装/扫码/网关重启")
}

// SendImage 未接线。
func (t *OpenclawTransport) SendImage(to, path, filename string) error {
	return fmt.Errorf("OpenclawTransport 未接线")
}

// SendFile 未接线。
func (t *OpenclawTransport) SendFile(to, path, filename, mimeType string) error {
	return fmt.Errorf("OpenclawTransport 未接线")
}

// OnInbound 空实现。
func (t *OpenclawTransport) OnInbound(payload map[string]any) {}

// ExtraStatus 空实现。
func (t *OpenclawTransport) ExtraStatus() map[string]any { return map[string]any{} }

// RefreshQR 不支持。
func (t *OpenclawTransport) RefreshQR() map[string]any {
	return map[string]any{"ok": false, "message": "当前接入层不支持二维码刷新"}
}

// Connected 恒 false。
func (t *OpenclawTransport) Connected() bool { return false }

// EnsureConnected 恒 false。
func (t *OpenclawTransport) EnsureConnected() bool { return false }

// MarkDisconnected 空实现。
func (t *OpenclawTransport) MarkDisconnected() {}

// BuildTransport 按配置构建接入层。
func BuildTransport(cfg *config.Config) (Transport, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.WechatTransport)) {
	case "ilink":
		return NewIlinkTransport(cfg), nil
	case "webhook":
		return NewWebhookTransport(cfg), nil
	case "openclaw":
		return &OpenclawTransport{cfg: cfg}, nil
	default:
		return nil, fmt.Errorf("未知微信接入层 WECHAT_TRANSPORT=%q（可选 webhook/ilink/openclaw）", cfg.WechatTransport)
	}
}
