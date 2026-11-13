// ilink.go 微信 ilink / ClawBot 协议直连（对应 app/wechat_ilink.py）。
//
// 来源与依据：`@tencent-weixin/openclaw-weixin@2.4.10`（Tencent，MIT）的协议层源码：
//   - DEFAULT_BASE_URL = https://ilinkai.weixin.qq.com
//   - CDN_BASE_URL     = https://novac2c.cdn.weixin.qq.com/c2c
//   - ilink_appid = "bot"；bot_type = "3"
//   - 接口：ilink/bot/get_bot_qrcode / get_qrcode_status / getupdates /
//     sendmessage / getuploadurl / msg/notifystart|notifystop
//   - 鉴权：AuthorizationType: ilink_bot_token，Authorization: Bearer <bot_token>
//   - 每条入站消息带 context_token，出站必须原样回传
//   - 媒体在 CDN 上是 AES-128-ECB(PKCS7) 加密，密钥来自 aeskey(hex) 或 aes_key(base64)
//   - errcode/ret == -14 表示 bot_token 失效，需暂停并重新扫码
//
// ⚠️ 验证状态：协议按插件源码逐段移植，未用真实微信凭据联调（标记「未真实验证」）。
package wechat

import (
	"bytes"
	"crypto/aes"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"xiaoman/internal/config"
)

func logf(format string, args ...any) {
	logfGlobal(format, args...)
}

// clientVersion iLink-App-ClientVersion: uint32 = major<<16 | minor<<8 | patch。
func clientVersion(version string) int {
	parts := strings.SplitN(strings.SplitN(version, "-", 2)[0], ".", 3)
	for len(parts) < 3 {
		parts = append(parts, "0")
	}
	major, minor, patch := 0, 0, 0
	fmt.Sscanf(parts[0], "%d", &major)
	fmt.Sscanf(parts[1], "%d", &minor)
	fmt.Sscanf(parts[2], "%d", &patch)
	return (major & 0xFF << 16) | (minor & 0xFF << 8) | (patch & 0xFF)
}

func baseInfo(cfg *IlinkConfig) map[string]any {
	return map[string]any{
		"channel_version": cfg.AppVersion,
		"bot_agent":       cfg.BotAgent,
	}
}

// wechatUin X-WECHAT-UIN：随机 uint32 的十进制字符串再 base64。
func wechatUin() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	return base64.StdEncoding.EncodeToString([]byte(fmt.Sprintf("%d", v)))
}

// aesECBDecrypt CDN 媒体 AES-128-ECB + PKCS7 解密。
// Go 标准库不提供 ECB 模式，按块手动解密（AES-128 每块 16 字节）。
func aesECBDecrypt(data, key []byte) ([]byte, error) {
	if len(key) != 16 {
		return nil, fmt.Errorf("AES key 必须是 16 字节，实际 %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || len(data)%block.BlockSize() != 0 {
		return nil, fmt.Errorf("密文长度不合法：%d", len(data))
	}
	out := make([]byte, len(data))
	for i := 0; i < len(data); i += block.BlockSize() {
		block.Decrypt(out[i:i+block.BlockSize()], data[i:i+block.BlockSize()])
	}
	return pkcs7Unpad(out), nil
}

// aesECBEncrypt CDN 媒体 AES-128-ECB + PKCS7 加密（出站上传用）。
func aesECBEncrypt(data, key []byte) ([]byte, error) {
	if len(key) != 16 {
		return nil, fmt.Errorf("AES key 必须是 16 字节，实际 %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	padded := pkcs7Pad(data, block.BlockSize())
	out := make([]byte, len(padded))
	for i := 0; i < len(padded); i += block.BlockSize() {
		block.Encrypt(out[i:i+block.BlockSize()], padded[i:i+block.BlockSize()])
	}
	return out, nil
}

// pkcs7PaddedSize AES-128-ECB PKCS7 密文长度。
func pkcs7PaddedSize(plaintextSize int) int {
	return ((plaintextSize + 1) + 15) / 16 * 16
}

// parseAESKey 从 image_item.aeskey(hex) 或 media.aes_key(base64/hex-in-base64) 取 16 字节密钥。
func parseAESKey(item map[string]any) []byte {
	if hk, _ := item["aeskey"].(string); hk != "" {
		if key, err := hex.DecodeString(hk); err == nil && len(key) == 16 {
			return key
		}
	}
	media, _ := item["media"].(map[string]any)
	if media != nil {
		if b64, _ := media["aes_key"].(string); b64 != "" {
			decoded, err := base64.StdEncoding.DecodeString(b64)
			if err == nil {
				if len(decoded) == 16 {
					return decoded
				}
				// 插件兼容形态：base64 里装的是 32 字符 hex 字符串
				if len(decoded) == 32 {
					if key, err := hex.DecodeString(string(decoded)); err == nil && len(key) == 16 {
						return key
					}
				}
			}
		}
	}
	return nil
}

// cdnURL 优先用服务端下发的 full_url，否则按 encrypt_query_param 拼接。
func cdnURL(media map[string]any, cdnBaseURL string) string {
	if full, _ := media["full_url"].(string); strings.HasPrefix(full, "http") {
		return full
	}
	param, _ := media["encrypt_query_param"].(string)
	return fmt.Sprintf("%s/download?encrypted_query_param=%s",
		strings.TrimRight(cdnBaseURL, "/"), url.QueryEscape(param))
}

var magicMimes = []struct {
	magic []byte
	mime  string
	ext   string
}{
	{[]byte("\x89PNG\r\n\x1a\n"), "image/png", ".png"},
	{[]byte("\xff\xd8\xff"), "image/jpeg", ".jpg"},
	{[]byte("GIF87a"), "image/gif", ".gif"},
	{[]byte("GIF89a"), "image/gif", ".gif"},
	{[]byte("RIFF"), "image/webp", ".webp"},
	{[]byte("%PDF"), "application/pdf", ".pdf"},
}

func guessMime(data []byte, fallback string) (string, string) {
	for _, m := range magicMimes {
		if bytes.HasPrefix(data, m.magic) {
			return m.mime, m.ext
		}
	}
	if fallback == "" {
		return "application/octet-stream", ""
	}
	return fallback, ""
}

// IlinkConfig ilink 配置（从 config.Config 摘取）。
type IlinkConfig struct {
	BaseURL      string
	CDNBaseURL   string
	AppID        string
	AppVersion   string
	BotType      string
	BotAgent     string
	StateDir     string
	LongPollMS   int
	APITimeoutMS int
	QRTimeoutMS  int
	LoginTTLS    int
	StalePauseS  int
	MediaDir     string
}

func ilinkConfigFrom(cfg *config.Config) *IlinkConfig {
	return &IlinkConfig{
		BaseURL:    strings.TrimRight(cfg.WechatILinkBaseURL, "/"),
		CDNBaseURL: strings.TrimRight(cfg.WechatILinkCDNBaseURL, "/"),
		AppID:      cfg.WechatILinkAppID, AppVersion: cfg.WechatILinkAppVersion,
		BotType: cfg.WechatILinkBotType, BotAgent: cfg.WechatILinkBotAgent,
		StateDir:   cfg.WechatILinkStateDir,
		LongPollMS: cfg.WechatILinkLongPollMS, APITimeoutMS: cfg.WechatILinkAPITimeoutMS,
		QRTimeoutMS: cfg.WechatILinkQRTimeoutMS, LoginTTLS: cfg.WechatILinkLoginTTLS,
		StalePauseS: cfg.WechatILinkStalePauseS, MediaDir: cfg.WechatMediaDir,
	}
}

// IlinkClient 微信 ilink HTTP 协议客户端（只做协议收发，不持有状态）。
type IlinkClient struct {
	cfg   *IlinkConfig
	http  *httpClient
	Token string
}

// NewIlinkClient 构造协议客户端。
func NewIlinkClient(cfg *IlinkConfig) *IlinkClient {
	return &IlinkClient{cfg: cfg, http: newHTTPClient(45 * time.Second)}
}

func (c *IlinkClient) commonHeaders() map[string]string {
	return map[string]string{
		"iLink-App-Id":            c.cfg.AppID,
		"iLink-App-ClientVersion": fmt.Sprintf("%d", clientVersion(c.cfg.AppVersion)),
	}
}

func (c *IlinkClient) postJSON(endpoint string, body map[string]any, token string,
	timeout time.Duration) (map[string]any, error) {
	headers := map[string]string{
		"Content-Type":      "application/json",
		"AuthorizationType": "ilink_bot_token",
		"X-WECHAT-UIN":      wechatUin(),
	}
	for k, v := range c.commonHeaders() {
		headers[k] = v
	}
	tok := token
	if tok == "" {
		tok = c.Token
	}
	if strings.TrimSpace(tok) != "" {
		headers["Authorization"] = "Bearer " + strings.TrimSpace(tok)
	}
	return c.http.PostJSON(c.cfg.BaseURL+"/"+strings.TrimLeft(endpoint, "/"), body, headers)
}

func (c *IlinkClient) getJSON(endpoint string, headers map[string]string,
	timeout time.Duration) (map[string]any, error) {
	if headers == nil {
		headers = c.commonHeaders()
	}
	return c.http.GetJSON(c.cfg.BaseURL+"/"+strings.TrimLeft(endpoint, "/"), headers)
}

// FetchQRCode POST ilink/bot/get_bot_qrcode → {qrcode, qrcode_img_content}。
func (c *IlinkClient) FetchQRCode() (map[string]any, error) {
	return c.postJSON(fmt.Sprintf("ilink/bot/get_bot_qrcode?bot_type=%s", c.cfg.BotType),
		map[string]any{"local_token_list": []any{}}, "",
		time.Duration(c.cfg.APITimeoutMS)*time.Millisecond)
}

// PollQRStatus GET ilink/bot/get_qrcode_status（长轮询）→ 登录状态机。
func (c *IlinkClient) PollQRStatus(qrcode, baseURL string) (map[string]any, error) {
	endpoint := fmt.Sprintf("ilink/bot/get_qrcode_status?qrcode=%s", url.QueryEscape(qrcode))
	host := c.cfg.BaseURL
	if baseURL != "" {
		host = strings.TrimRight(baseURL, "/")
	}
	out, err := c.http.GetJSON(host+"/"+endpoint, c.commonHeaders(),
		time.Duration(c.cfg.QRTimeoutMS)*time.Millisecond+5*time.Second)
	if err != nil {
		// 网络/网关超时按 wait 处理
		return map[string]any{"status": "wait"}, nil
	}
	return out, nil
}

// GetUpdates POST ilink/bot/getupdates（长轮询）→ {msgs, get_updates_buf, ...}。
func (c *IlinkClient) GetUpdates(buf string) (map[string]any, error) {
	body := map[string]any{
		"get_updates_buf": buf,
		"base_info":       baseInfo(c.cfg),
	}
	return c.postJSON("ilink/bot/getupdates", body, "",
		time.Duration(c.cfg.LongPollMS)*time.Millisecond+5*time.Second)
}

// SendMessage POST ilink/bot/sendmessage；context_token 必须原样回传。
func (c *IlinkClient) SendMessage(to, text, contextToken string) (map[string]any, error) {
	item := map[string]any{"type": ItemText, "text_item": map[string]any{"text": text}}
	return c.SendMediaItem(to, item, contextToken)
}

// SendMediaItem 发送单个结构化消息项（text/image/file/video，item_list 只放一项）。
func (c *IlinkClient) SendMediaItem(to string, item map[string]any, contextToken string) (map[string]any, error) {
	clientID := "xiaoman-go-" + randHex(16)
	var ct any
	if contextToken != "" {
		ct = contextToken
	}
	body := map[string]any{
		"msg": map[string]any{
			"from_user_id": "", "to_user_id": to, "client_id": clientID,
			"message_type": MessageTypeBot, "message_state": MessageStateFinish,
			"item_list": []any{item}, "context_token": ct,
		},
		"base_info": baseInfo(c.cfg),
	}
	resp, err := c.postJSON("ilink/bot/sendmessage", body, "",
		time.Duration(c.cfg.APITimeoutMS)*time.Millisecond)
	if err != nil {
		return nil, err
	}
	ret, hasRet := resp["ret"]
	if hasRet && ret != float64(0) && ret != nil {
		retCode := -1
		if f, ok := ret.(float64); ok {
			retCode = int(f)
		}
		errmsg, _ := resp["errmsg"].(string)
		rc := retCode
		return nil, &IlinkAPIError{
			Msg: fmt.Sprintf("sendmessage ret=%v errmsg=%s", ret, errmsg), Ret: &rc,
		}
	}
	return resp, nil
}

// GetUploadURL POST ilink/bot/getuploadurl → CDN 预签名上传地址。
// 媒体类型：1=image 2=video 3=file 4=voice。
func (c *IlinkClient) GetUploadURL(filekey string, mediaType int, toUserID string,
	rawsize int, rawfilemd5 string, filesize int, aeskeyHex string) (map[string]any, error) {
	body := map[string]any{
		"filekey": filekey, "media_type": mediaType, "to_user_id": toUserID,
		"rawsize": rawsize, "rawfilemd5": rawfilemd5, "filesize": filesize,
		"no_need_thumb": true, "aeskey": aeskeyHex,
		"base_info": baseInfo(c.cfg),
	}
	return c.postJSON("ilink/bot/getuploadurl", body, "",
		time.Duration(c.cfg.APITimeoutMS)*time.Millisecond)
}

// Notify best-effort：通知服务端通道启动/停止。
func (c *IlinkClient) Notify(start bool) {
	suffix := "start"
	if !start {
		suffix = "stop"
	}
	_, _ = c.postJSON("ilink/bot/msg/notify"+suffix,
		map[string]any{"base_info": baseInfo(c.cfg)}, "",
		time.Duration(c.cfg.APITimeoutMS)*time.Millisecond)
}

// DownloadMedia 返回 (明文字节, 建议文件名, mime)。失败返回 error。
func (c *IlinkClient) DownloadMedia(item map[string]any, kind int) ([]byte, string, string, error) {
	media, _ := item["media"].(map[string]any)
	key := parseAESKey(item)
	if key == nil {
		return nil, "", "", fmt.Errorf("媒体缺少可用的 AES 密钥（aeskey / media.aes_key）")
	}
	dlURL := cdnURL(media, c.cfg.CDNBaseURL)
	encrypted, err := c.http.GetRaw(dlURL, nil,
		time.Duration(c.cfg.APITimeoutMS)*time.Millisecond)
	if err != nil {
		return nil, "", "", err
	}
	// 有些媒体未加密（encrypt_type=0 只加密 fileid），解密失败按明文回落
	plain, err := aesECBDecrypt(encrypted, key)
	if err != nil {
		plain = encrypted
	}
	mimeType, ext := guessMime(plain, "application/octet-stream")
	var name string
	switch kind {
	case ItemFile:
		name, _ = item["file_name"].(string)
		if name == "" {
			if ext != "" {
				name = "wechat_file" + ext
			} else {
				name = "wechat_file.bin"
			}
		}
	case ItemVoice:
		name = fmt.Sprintf("wechat_voice_%d.silk", time.Now().UnixMilli())
		mimeType = "audio/silk"
	case ItemVideo:
		name = fmt.Sprintf("wechat_video_%d.mp4", time.Now().UnixMilli())
		mimeType = "video/mp4"
	default:
		if ext == "" {
			ext = ".jpg"
		}
		name = fmt.Sprintf("wechat_image_%d%s", time.Now().UnixMilli(), ext)
	}
	return plain, name, mimeType, nil
}

// NormalizeMessage getUpdates 的 WeixinMessage → 通用通道层 payload 契约。
func NormalizeMessage(msg map[string]any, sharedSessionID string) map[string]any {
	items, _ := msg["item_list"].([]any)
	var texts []string
	var mediaItems []map[string]any
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		itype, _ := item["type"].(float64)
		switch int(itype) {
		case ItemText:
			if ti, ok := item["text_item"].(map[string]any); ok {
				if t, _ := ti["text"].(string); t != "" {
					texts = append(texts, t)
				}
			}
		case ItemVoice:
			if vi, ok := item["voice_item"].(map[string]any); ok {
				if t, _ := vi["text"].(string); t != "" {
					texts = append(texts, t)
				} else {
					texts = append(texts, "[微信语音消息（未转写）]")
				}
			} else {
				texts = append(texts, "[微信语音消息（未转写）]")
			}
		case ItemImage, ItemFile, ItemVideo:
			sub := map[int]string{ItemImage: "image_item", ItemFile: "file_item",
				ItemVideo: "video_item"}[int(itype)]
			detail, _ := item[sub].(map[string]any)
			typeName := map[int]string{ItemImage: "image", ItemFile: "file",
				ItemVideo: "video"}[int(itype)]
			mediaItems = append(mediaItems, map[string]any{
				"item": detail, "kind": int(itype), "type": typeName,
			})
		}
	}
	fromUser, _ := msg["from_user_id"].(string)
	msgID, _ := msg["message_id"].(string)
	if msgID == "" {
		for _, raw := range items {
			if item, ok := raw.(map[string]any); ok {
				if id, _ := item["msg_id"].(string); id != "" {
					msgID = id
					break
				}
			}
		}
	}
	if msgID == "" {
		msgID = "ilink-" + randHex(16)
	}
	msgType := "text"
	for _, m := range mediaItems {
		if m["kind"] == ItemImage {
			msgType = "image"
			break
		}
	}
	var createAt any
	if v, ok := msg["create_time_ms"]; ok {
		createAt = v
	}
	content := strings.Join(texts, "")
	return map[string]any{
		"msg_id": msgID, "from": fromUser,
		"to": strOr(msg, "to_user_id"), "msg_type": msgType,
		"content": content, "media": mediaItems,
		"context_token": strOr(msg, "context_token"), "timestamp": createAt,
		// 所有渠道共享同一会话，不再按 from_user_id 分 session。
		"session_id": sharedSessionID,
	}
}

func strOr(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// IlinkTransport 把官方 ilink 协议接进现有 WechatChannel。
type IlinkTransport struct {
	cfg    *IlinkConfig
	client *IlinkClient

	mu              sync.Mutex
	onMessage       func(map[string]any)
	contextTokens   map[string]string
	stopCh          chan struct{}
	stopOnce        sync.Once
	wg              sync.WaitGroup
	qrcode          string
	qrURL           string
	loginStatus     string // idle/waiting/scanned/connected/expired/error
	connected       bool
	lastError       string
	account         map[string]any
	pollRunning     bool
	loginRunning    bool
	loginRetryAt    time.Time
	loginRetryCount int
}

// NewIlinkTransport 构造 ilink 接入层。
func NewIlinkTransport(cfg *config.Config) *IlinkTransport {
	ic := ilinkConfigFrom(cfg)
	return &IlinkTransport{
		cfg: ic, client: NewIlinkClient(ic),
		contextTokens: map[string]string{},
		stopCh:        make(chan struct{}),
		loginStatus:   "idle",
	}
}

// Name 接入层名。
func (t *IlinkTransport) Name() string { return "ilink" }

// Available 协议直连无需宿主；缺 token 时会自动进入扫码流程。
func (t *IlinkTransport) Available() (bool, string) { return true, "" }

func (t *IlinkTransport) statePath(name string) string {
	return filepath.Join(t.cfg.StateDir, name)
}

func readJSONFile(path string) map[string]any {
	b, err := os.ReadFile(path)
	if err != nil {
		return map[string]any{}
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m == nil {
		return map[string]any{}
	}
	return m
}

func (t *IlinkTransport) writeSecret(path string, data map[string]any) {
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	b, _ := json.MarshalIndent(data, "", "  ")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return
	}
	_ = os.Chmod(path, 0o600)
}

func (t *IlinkTransport) loadAccount() {
	acc := readJSONFile(t.statePath("account.json"))
	if token, _ := acc["bot_token"].(string); token != "" {
		t.account = acc
		t.client.Token = token
		if base, _ := acc["base_url"].(string); base != "" {
			t.client.cfg.BaseURL = strings.TrimRight(base, "/")
		}
	}
}

func (t *IlinkTransport) saveAccount(data map[string]any) {
	t.writeSecret(t.statePath("account.json"), data)
	t.account = data
}

func (t *IlinkTransport) loadSync() string {
	buf, _ := readJSONFile(t.statePath("sync.json"))["get_updates_buf"].(string)
	return buf
}

func (t *IlinkTransport) saveSync(buf string) {
	if buf == "" {
		return
	}
	_ = os.MkdirAll(t.cfg.StateDir, 0o700)
	b, _ := json.Marshal(map[string]string{"get_updates_buf": buf})
	_ = os.WriteFile(t.statePath("sync.json"), b, 0o600)
}

// Start 建立连接：有 token 直接长轮询；无 token 生成二维码等待扫码。
func (t *IlinkTransport) Start(onMessage func(map[string]any)) error {
	t.mu.Lock()
	t.onMessage = onMessage
	t.stopCh = make(chan struct{})
	t.loadAccount()
	hasToken := t.client.Token != ""
	if hasToken {
		t.loginStatus = "connecting"
		t.connected = false
		t.mu.Unlock()
		t.startPollLoop()
		t.client.Notify(true)
		return nil
	}
	t.mu.Unlock()
	t.startLogin()
	return nil
}

// Stop 断开。
func (t *IlinkTransport) Stop() {
	t.stopOnce.Do(func() { close(t.stopCh) })
	t.wg.Wait()
	if t.client.Token != "" {
		t.client.Notify(false)
	}
	t.mu.Lock()
	t.connected = false
	t.pollRunning = false
	t.mu.Unlock()
}

// Connected 登录态。
func (t *IlinkTransport) Connected() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.connected
}

// EnsureConnected 恢复意外结束的长轮询；登录失效必须重新扫码。
func (t *IlinkTransport) EnsureConnected() bool {
	t.mu.Lock()
	hasToken := t.client.Token != ""
	expired := t.loginStatus == "expired"
	pollRunning := t.pollRunning
	t.mu.Unlock()
	if !hasToken || expired {
		// 没有有效凭证时可重试获取二维码，但登录仍需用户扫码。
		now := time.Now()
		t.mu.Lock()
		activeLogin := t.loginRunning
		retryAt := t.loginRetryAt
		t.mu.Unlock()
		if !activeLogin && now.After(retryAt) {
			logf("channel=wechat 尝试恢复登录二维码")
			if hasToken && expired {
				t.RefreshQR()
			} else {
				t.startLogin()
			}
			t.mu.Lock()
			if t.loginStatus == "waiting" {
				t.loginRetryCount = 0
			} else {
				delays := []int{1, 2, 5, 10, 30, 60}
				delay := delays[minInt(t.loginRetryCount, len(delays)-1)]
				t.loginRetryCount++
				t.loginRetryAt = time.Now().Add(time.Duration(delay) * time.Second)
				t.mu.Unlock()
				logf("channel=wechat 登录恢复失败，%ds 后重试", delay)
				return false
			}
			t.mu.Unlock()
		}
		return false
	}
	if !pollRunning {
		logf("channel=wechat 长轮询已停止，尝试重连")
		t.mu.Lock()
		t.connected = false
		t.mu.Unlock()
		t.startPollLoop()
	}
	return t.Connected()
}

// MarkDisconnected 发送失败：等长轮询恢复连接。
func (t *IlinkTransport) MarkDisconnected() {
	t.mu.Lock()
	if t.connected {
		logf("channel=wechat 发送失败，等待长轮询恢复连接")
	}
	t.connected = false
	t.mu.Unlock()
}

// OnInbound 记录 from_user_id → context_token，供出站 send_text 回传。
func (t *IlinkTransport) OnInbound(payload map[string]any) {
	to, _ := payload["from"].(string)
	token, _ := payload["context_token"].(string)
	if to != "" && token != "" {
		t.mu.Lock()
		t.contextTokens[to] = token
		t.mu.Unlock()
	}
}

func (t *IlinkTransport) contextToken(to string) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.contextTokens[to]
}

// SendText 出站文本（sendmessage；context_token 原样回传）。
func (t *IlinkTransport) SendText(to, text string) error {
	if t.client.Token == "" {
		return &IlinkAPIError{Msg: "尚未扫码登录（无 bot_token），无法发送"}
	}
	_, err := t.client.SendMessage(to, text, t.contextToken(to))
	return err
}

// SendImage 出站图片（走文件上传链路）。
func (t *IlinkTransport) SendImage(to, path, filename string) error {
	return t.SendFile(to, path, filename, "")
}

// SendFile 出站附件直发微信：getuploadurl → CDN AES-ECB 加密上传 → sendmessage。
// 协议与官方插件 cdn/upload.ts + messaging/send-media.ts 一致。
func (t *IlinkTransport) SendFile(to, path, filename, mimeType string) error {
	if t.client.Token == "" {
		return &IlinkAPIError{Msg: "尚未扫码登录（无 bot_token），无法发送"}
	}
	plaintext, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	rawsize := len(plaintext)
	if rawsize <= 0 {
		return &IlinkAPIError{Msg: fmt.Sprintf("文件为空，无法发送：%s", path)}
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	mediaType := 3
	if strings.HasPrefix(mimeType, "image/") {
		mediaType = 1
	} else if strings.HasPrefix(mimeType, "video/") {
		mediaType = 2
	}
	keyBytes := make([]byte, 16)
	if _, err := rand.Read(keyBytes); err != nil {
		return err
	}
	filekey := hex.EncodeToString(keyBytes)
	aeskey := make([]byte, 16)
	if _, err := rand.Read(aeskey); err != nil {
		return err
	}
	rawfilemd5 := fmt.Sprintf("%x", md5.Sum(plaintext))
	resp, err := t.client.GetUploadURL(filekey, mediaType, to, rawsize, rawfilemd5,
		pkcs7PaddedSize(rawsize), hex.EncodeToString(aeskey))
	if err != nil {
		return err
	}
	uploadFullURL, _ := resp["upload_full_url"].(string)
	uploadParam, _ := resp["upload_param"].(string)
	uploadFullURL = strings.TrimSpace(uploadFullURL)
	uploadParam = strings.TrimSpace(uploadParam)
	if uploadFullURL == "" && uploadParam == "" {
		return &IlinkAPIError{Msg: fmt.Sprintf("getuploadurl 未返回上传地址（响应: %.200v）", resp)}
	}
	cdnUploadURL := uploadFullURL
	if cdnUploadURL == "" {
		cdnUploadURL = fmt.Sprintf("%s/upload?encrypted_query_param=%s&filekey=%s",
			t.client.cfg.CDNBaseURL, url.QueryEscape(uploadParam), url.QueryEscape(filekey))
	}
	ciphertext, err := aesECBEncrypt(plaintext, aeskey)
	if err != nil {
		return err
	}
	downloadParam, err := t.uploadToCDN(cdnUploadURL, ciphertext)
	if err != nil {
		return err
	}
	media := map[string]any{
		"encrypt_query_param": downloadParam,
		"aes_key":             base64.StdEncoding.EncodeToString(aeskey),
		"encrypt_type":        1,
	}
	var item map[string]any
	switch mediaType {
	case 1:
		item = map[string]any{"type": ItemImage,
			"image_item": map[string]any{"media": media, "mid_size": len(ciphertext)}}
	case 2:
		item = map[string]any{"type": ItemVideo,
			"video_item": map[string]any{"media": media, "video_size": len(ciphertext)}}
	default:
		if filename == "" {
			filename = filepath.Base(path)
		}
		item = map[string]any{"type": ItemFile,
			"file_item": map[string]any{"media": media, "file_name": filename,
				"len": fmt.Sprintf("%d", rawsize)}}
	}
	_, err = t.client.SendMediaItem(to, item, t.contextToken(to))
	return err
}

// uploadToCDN POST 密文到微信 CDN，返回响应头 x-encrypted-param（下载参数）。
// 4xx 客户端错误立即失败；5xx/网络错误重试至 maxAttempts 次。
func (t *IlinkTransport) uploadToCDN(cdnUploadURL string, ciphertext []byte) (string, error) {
	const maxAttempts = 3
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		code, header, err := t.client.http.PostRaw(cdnUploadURL, ciphertext,
			map[string]string{"Content-Type": "application/octet-stream"},
			time.Duration(t.client.cfg.APITimeoutMS)*time.Millisecond+10*time.Second)
		if err != nil {
			lastErr = err
		} else {
			errHint := header.Get("x-error-message")
			switch {
			case code >= 400 && code < 500:
				return "", &IlinkAPIError{
					Msg: fmt.Sprintf("CDN 上传客户端错误 %d: %s", code,
						orDefaultStr(errHint, "（无详细信息）"))}
			case code != 200:
				lastErr = &IlinkAPIError{
					Msg: fmt.Sprintf("CDN 上传服务端错误 %d: %s", code, errHint)}
			default:
				downloadParam := header.Get("x-encrypted-param")
				if downloadParam == "" {
					return "", &IlinkAPIError{Msg: "CDN 上传响应缺少 x-encrypted-param 头"}
				}
				return downloadParam, nil
			}
		}
		if attempt < maxAttempts {
			time.Sleep(time.Duration(minInt(1<<(attempt-1), 5)) * time.Second)
		}
	}
	if lastErr == nil {
		lastErr = &IlinkAPIError{Msg: "CDN 上传失败（未知原因）"}
	}
	return "", lastErr
}

// ExtraStatus 附加状态（二维码 / 登录态等）。
func (t *IlinkTransport) ExtraStatus() map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	var botID any
	if v, _ := t.account["bot_id"].(string); v != "" {
		botID = v
	}
	var note any
	if t.lastError != "" {
		note = t.lastError
	}
	var qr any
	if t.qrURL != "" {
		qr = t.qrURL
	}
	return map[string]any{
		"qr_url": qr, "login_status": t.loginStatus,
		"ilink_connected": t.connected, "bot_id": botID,
		"state_dir":           t.cfg.StateDir,
		"context_token_ready": len(t.contextTokens) > 0,
		"note":                note,
	}
}

// RefreshQR 手动刷新二维码（管理页/接口调用）。
func (t *IlinkTransport) RefreshQR() map[string]any {
	t.mu.Lock()
	loggedIn := t.client.Token != "" && t.loginStatus != "expired"
	t.mu.Unlock()
	if loggedIn {
		return map[string]any{"ok": false, "message": "已登录，无需二维码"}
	}
	t.mu.Lock()
	if t.loginStatus == "expired" {
		// 失效凭证不可用于发送；停止旧轮询，等待用户重新扫码。
		t.client.Token = ""
		t.connected = false
		t.pollRunning = false
	}
	t.mu.Unlock()
	t.startLogin()
	t.mu.Lock()
	defer t.mu.Unlock()
	return map[string]any{"ok": true, "qr_url": t.qrURL, "status": t.loginStatus}
}

// startLogin 获取二维码并后台轮询扫码状态。
func (t *IlinkTransport) startLogin() {
	t.mu.Lock()
	if t.loginRunning {
		t.mu.Unlock()
		return
	}
	t.loginRunning = true
	t.mu.Unlock()
	r, err := t.client.FetchQRCode()
	if err != nil {
		t.mu.Lock()
		t.loginStatus = "error"
		t.lastError = fmt.Sprintf("获取二维码失败: %v", err)
		t.loginRunning = false
		t.mu.Unlock()
		return
	}
	t.mu.Lock()
	t.qrcode, _ = r["qrcode"].(string)
	t.qrURL, _ = r["qrcode_img_content"].(string)
	t.loginStatus = "waiting"
	t.mu.Unlock()
	t.writeSecret(t.statePath("qrcode.json"), map[string]any{
		"qrcode": t.qrcode, "qrcode_img_content": t.qrURL,
		"started_at": float64(time.Now().UnixMilli()) / 1000,
	})
	t.wg.Add(1)
	go t.waitLoginLoop()
}

// waitLoginLoop 扫码状态机：waiting → scanned → confirmed（token 落盘 + 启动长轮询）。
func (t *IlinkTransport) waitLoginLoop() {
	defer t.wg.Done()
	defer func() {
		t.mu.Lock()
		t.loginRunning = false
		t.mu.Unlock()
	}()
	ttl := time.Duration(maxInt(t.cfg.LoginTTLS, 60)) * time.Second
	deadline := time.Now().Add(ttl)
	pollBase := t.client.cfg.BaseURL
	for {
		select {
		case <-t.stopCh:
			return
		default:
		}
		if time.Now().After(deadline) {
			break
		}
		r, err := t.client.PollQRStatus(t.qrcode, pollBase)
		if err != nil {
			t.mu.Lock()
			t.lastError = fmt.Sprintf("扫码状态轮询异常: %v", err)
			t.mu.Unlock()
			time.Sleep(2 * time.Second)
			continue
		}
		status, _ := r["status"].(string)
		if status == "" {
			status = "wait"
		}
		switch status {
		case "scaned":
			t.mu.Lock()
			t.loginStatus = "scanned"
			t.mu.Unlock()
		case "scaned_but_redirect":
			if host, _ := r["redirect_host"].(string); host != "" {
				pollBase = "https://" + host
			}
		case "confirmed":
			token, _ := r["bot_token"].(string)
			botID, _ := r["ilink_bot_id"].(string)
			if token == "" {
				t.mu.Lock()
				t.loginStatus = "error"
				t.lastError = "登录已确认但服务器未返回 bot_token"
				t.mu.Unlock()
				return
			}
			baseURL, _ := r["baseurl"].(string)
			if baseURL == "" {
				baseURL = t.client.cfg.BaseURL
			}
			t.saveAccount(map[string]any{
				"bot_token": token, "bot_id": botID,
				"base_url":     strings.TrimRight(baseURL, "/"),
				"user_id":      strOr(r, "ilink_user_id"),
				"connected_at": float64(time.Now().UnixMilli()) / 1000,
			})
			t.client.Token = token
			t.client.cfg.BaseURL = strings.TrimRight(baseURL, "/")
			t.mu.Lock()
			t.loginStatus = "connected"
			t.connected = true
			t.qrURL = ""
			t.mu.Unlock()
			t.startPollLoop()
			t.client.Notify(true)
			return
		case "expired":
			t.mu.Lock()
			t.loginStatus = "expired"
			t.mu.Unlock()
			// 重新生成二维码（插件行为）
			nr, err := t.client.FetchQRCode()
			if err != nil {
				t.mu.Lock()
				t.lastError = fmt.Sprintf("刷新二维码失败: %v", err)
				t.mu.Unlock()
			} else {
				t.mu.Lock()
				t.qrcode, _ = nr["qrcode"].(string)
				t.qrURL, _ = nr["qrcode_img_content"].(string)
				t.loginStatus = "waiting"
				t.mu.Unlock()
				deadline = time.Now().Add(ttl)
			}
		case "need_verifycode", "verify_code_blocked", "binded_redirect":
			msg, _ := r["message"].(string)
			t.mu.Lock()
			t.lastError = fmt.Sprintf("扫码状态 %s：%s", status, orDefaultStr(msg, "需人工处理"))
			t.loginStatus = "error"
			t.mu.Unlock()
			return
		}
		time.Sleep(1 * time.Second)
	}
	t.mu.Lock()
	if t.loginStatus != "connected" && t.loginStatus != "error" {
		t.loginStatus = "expired"
		t.lastError = "二维码已过期，请调用刷新接口重新生成"
	}
	t.mu.Unlock()
}

// startPollLoop getUpdates 长轮询（幂等：已在跑则不再起）。
func (t *IlinkTransport) startPollLoop() {
	t.mu.Lock()
	if t.pollRunning {
		t.mu.Unlock()
		return
	}
	t.pollRunning = true
	t.mu.Unlock()
	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		defer func() {
			t.mu.Lock()
			t.pollRunning = false
			t.mu.Unlock()
		}()
		t.pollLoop()
	}()
}

// pollLoop getUpdates 长轮询（游标续传；-14 token 失效暂停重扫码）。
func (t *IlinkTransport) pollLoop() {
	buf := t.loadSync()
	failures := 0
	for {
		select {
		case <-t.stopCh:
			return
		default:
		}
		resp, err := t.client.GetUpdates(buf)
		if err != nil {
			failures++
			t.mu.Lock()
			t.lastError = fmt.Sprintf("getUpdates 异常: %v", err)
			t.mu.Unlock()
			t.MarkDisconnected()
			delays := []int{1, 2, 5, 10, 30, 60}
			delay := delays[minInt(failures-1, len(delays)-1)]
			logf("channel=wechat 长轮询异常，%ds 后重连: %v", delay, err)
			if !sleepChan(t.stopCh, time.Duration(delay)*time.Second) {
				return
			}
			continue
		}
		code, hasCode := resp["errcode"].(float64)
		ret, hasRet := resp["ret"].(float64)
		badCode := hasCode && code != 0
		badRet := hasRet && ret != 0
		if badCode || badRet {
			var codeI, retI int
			if hasCode {
				codeI = int(code)
			}
			if hasRet {
				retI = int(ret)
			}
			if codeI == StaleTokenErrcode || retI == StaleTokenErrcode {
				t.mu.Lock()
				t.lastError = "bot_token 已失效（-14），需重新扫码"
				t.loginStatus = "expired"
				t.connected = false
				t.mu.Unlock()
				logf("channel=wechat 登录已失效，需要重新扫码")
				if !sleepChan(t.stopCh, time.Duration(t.cfg.StalePauseS)*time.Second) {
					return
				}
			} else {
				failures++
				errmsg, _ := resp["errmsg"].(string)
				t.mu.Lock()
				t.lastError = fmt.Sprintf("getUpdates 失败 ret=%d errcode=%d errmsg=%s",
					retI, codeI, errmsg)
				t.mu.Unlock()
				t.MarkDisconnected()
				delays := []int{1, 2, 5, 10, 30, 60}
				delay := delays[minInt(failures-1, len(delays)-1)]
				logf("channel=wechat 长轮询失败，%ds 后重连: %s", delay, t.lastError)
				if !sleepChan(t.stopCh, time.Duration(delay)*time.Second) {
					return
				}
			}
			continue
		}
		failures = 0
		t.mu.Lock()
		if !t.connected {
			logf("channel=wechat 连接建立/重连成功")
		}
		t.connected = true
		t.loginStatus = "connected"
		t.lastError = ""
		t.mu.Unlock()
		if newBuf, _ := resp["get_updates_buf"].(string); newBuf != "" {
			buf = newBuf
			t.saveSync(buf)
		}
		if msgs, ok := resp["msgs"].([]any); ok {
			for _, raw := range msgs {
				msg, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				func() {
					defer func() {
						if r := recover(); r != nil {
							t.mu.Lock()
							t.lastError = fmt.Sprintf("入站消息处理失败: %v", r)
							t.mu.Unlock()
						}
					}()
					t.deliver(msg)
				}()
			}
		}
	}
}

// deliver 单条入站消息：媒体下载落盘 → 归一化 → 回调通道层。
func (t *IlinkTransport) deliver(msg map[string]any) {
	// 入站可观测性：先落一条原始消息摘要，便于排查“收不到消息”。
	if raw, err := json.Marshal(msg); err == nil {
		logf("channel=wechat 收到入站消息: %.500s", string(raw))
	}
	payload := NormalizeMessage(msg, sharedSessionID())
	var resolved []map[string]any
	var notes []string
	if media, ok := payload["media"].([]map[string]any); ok {
		for _, m := range media {
			item, _ := m["item"].(map[string]any)
			kind, _ := m["kind"].(int)
			typeName, _ := m["type"].(string)
			data, name, mimeType, err := t.client.DownloadMedia(item, kind)
			if err != nil {
				notes = append(notes, fmt.Sprintf("[%s未能接收：%v]", typeName, err))
				continue
			}
			att, serr := saveUploadMedia(t.cfg, data, name, mimeType)
			if serr != nil {
				notes = append(notes, fmt.Sprintf("[%s未能接收：%v]", typeName, serr))
				continue
			}
			resolved = append(resolved, map[string]any{
				"local_path": att.LocalPath, "name": att.OrigName,
				"type": typeName, "mime": mimeType,
			})
		}
	}
	payload["media"] = resolved
	if len(notes) > 0 {
		content, _ := payload["content"].(string)
		payload["content"] = strings.TrimSpace(content + "\n" + strings.Join(notes, "；"))
	}
	t.mu.Lock()
	onMsg := t.onMessage
	t.mu.Unlock()
	if onMsg != nil {
		onMsg(payload)
	}
}

// RSA 公钥（协议预留，暂未使用；保留以对齐依赖清单）。
var _ = rsa.PublicKey{}

var _ = io.EOF

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
