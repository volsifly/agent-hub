// Package dingtalk 钉钉机器人适配层（对应 app/dingtalk.py）。
//
// 入站：钉钉机器人消息（Stream 回调 / 可选 HTTP 回调）→ 归入共享会话
// config.SharedSessionID，调用 taskqueue.CreateTask(..., channel="dingtalk")
// 投进现有任务队列；每一条 user/assistant 消息都带 messages.channel='dingtalk'
// 标识来源，完全复用既有调度链路。
//
// 出站：出站推送器按 session 增量轮询 messages 表，推送共享会话里的**全部
// assistant 回复**（所有渠道完全共享）；支持单聊 oToMessages / 群聊
// groupMessages 的 markdown 与纯文本；回复以 [静默] 开头的不推送。
//
// 配置缺失（DINGTALK_APP_KEY / APP_SECRET / ROBOT_CODE 任一为空）时通道自动禁用。
package dingtalk

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
	"xiaoman/internal/taskqueue"
)

const (
	SilentMark      = "[静默]"
	TopicRobot      = "/v1.0/im/bot/messages/get"
	defaultTokenTTL = 7000 // 官方 7200s，提前 200s 刷新
)

var downloadCodeKeys = []string{
	"downloadCode", "download_code", "pictureDownloadCode",
	"picDownloadCode", "mediaDownloadCode", "fileDownloadCode",
}
var urlKeys = []string{
	"picPath", "picture", "imageUrl", "mediaUrl", "downloadUrl",
	"url", "picUrl", "picURL", "photoUrl",
}
var mimeExt = map[string]string{
	"image/jpeg": ".jpg", "image/png": ".png", "image/gif": ".gif",
	"image/webp": ".webp", "image/bmp": ".bmp", "image/tiff": ".tiff",
	"image/svg+xml": ".svg", "audio/amr": ".amr", "audio/mpeg": ".mp3",
	"video/mp4": ".mp4", "application/pdf": ".pdf",
}

func logf(format string, args ...any) {
	log.Printf("[dingtalk] "+format, args...)
}

// SanitizeMediaError 附件下载异常转安全提示：去 URL/凭据、限长。
func SanitizeMediaError(err error) string {
	msg := err.Error()
	urlRe := regexp.MustCompile(`https?://\S+`)
	msg = urlRe.ReplaceAllString(msg, "<url>")
	tokRe := regexp.MustCompile(`(?i)((access[_-]?token|x-acs[^\s=:]*)[=: ]+)(\S+)`)
	msg = tokRe.ReplaceAllString(msg, "$1<masked>")
	r := []rune(msg)
	if len(r) > 200 {
		msg = string(r[:200])
	}
	return msg
}

// IsSilent 回复是否以 [静默] 开头（不推送）。
func IsSilent(text string) bool {
	return strings.TrimSpace(text) == "" || strings.HasPrefix(strings.TrimSpace(text), SilentMark)
}

func asContentDict(value any) map[string]any {
	m, ok := value.(map[string]any)
	if ok {
		return m
	}
	if s, ok := value.(string); ok && strings.HasPrefix(strings.TrimLeft(s, " "), "{") {
		var out map[string]any
		if json.Unmarshal([]byte(s), &out) == nil {
			return out
		}
	}
	return nil
}

func ensureExt(name, mimeType string) string {
	if filepath.Ext(name) != "" {
		return name
	}
	base := strings.ToLower(strings.SplitN(mimeType, ";", 2)[0])
	ext := mimeExt[base]
	if ext == "" && strings.Contains(base, "/") {
		sub := strings.Split(strings.SplitN(base, "/", 2)[1], "+")[0]
		if isAlnum(sub) {
			ext = "." + firstN(sub, 5)
		}
	}
	if ext == "" {
		ext = ".bin"
	}
	return name + ext
}

func isAlnum(s string) bool {
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') {
			return false
		}
	}
	return len(s) > 0
}

func firstN(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

var markdownMarks = []string{"```", "**", "###", "\n- ", "\n* ", "](", "\n> "}

func looksLikeMarkdown(text string) bool {
	t := strings.TrimLeft(text, " \t")
	if strings.HasPrefix(t, ">") {
		return true
	}
	for _, m := range markdownMarks {
		if strings.Contains(text, m) {
			return true
		}
	}
	return false
}

var (
	titleMDRe   = regexp.MustCompile(`^\s*(?:#{1,6}\s*|[-+*]\s+|\d+[.)]\s+)`)
	titleImgRe  = regexp.MustCompile(`!\[[^\]]*\]\([^)]*\)`)
	titleLinkRe = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	titleCharRe = regexp.MustCompile("[`*_~]")
	titleSentRe = regexp.MustCompile("[。！？!?；;]")
)

// TitleOf 从回复正文首个有效行提取标题，过滤引用、代码块和常见 Markdown。
func TitleOf(cfg *config.Config, text string) string {
	limit := cfg.DingtalkTitleMaxChars
	if limit < 1 {
		limit = 1
	}
	inCode := false
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			inCode = !inCode
			continue
		}
		if inCode || line == "" || strings.HasPrefix(line, ">") {
			continue
		}
		line = titleMDRe.ReplaceAllString(line, "")
		line = titleImgRe.ReplaceAllString(line, "")
		line = titleLinkRe.ReplaceAllString(line, "$1")
		line = strings.TrimSpace(titleCharRe.ReplaceAllString(line, ""))
		if line == "" {
			continue
		}
		sentence := strings.TrimSpace(titleSentRe.Split(line, 2)[0])
		if sentence == "" {
			continue
		}
		r := []rune(sentence)
		if len(r) <= limit {
			return sentence
		}
		return strings.TrimRight(string(r[:maxInt(1, limit-1)]), " ") + "…"
	}
	title := cfg.DingtalkReplyTitle
	if title == "" {
		title = "小满"
	}
	return firstN(title, limit)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// StripAtPrefix 去掉钉钉 @机器人 的前缀（"@机器人 xx" / "@xxx　xx"）。
func StripAtPrefix(text string) string {
	t := strings.TrimLeft(text, " \t")
	if strings.HasPrefix(t, "@") {
		parts := strings.SplitN(t, " ", 2)
		if len(parts) > 1 {
			t = parts[1]
		} else {
			t = ""
		}
	}
	return strings.TrimSpace(t)
}

// ---------- 会话绑定（持久化到 data/dingtalk_bindings.json） ----------

func bindingsPath(cfg *config.Config) string {
	return filepath.Join(cfg.DataDir, "dingtalk_bindings.json")
}

func saveBindings(cfg *config.Config, data map[string]map[string]any) {
	b, err := json.Marshal(data)
	if err != nil {
		return
	}
	if err := os.WriteFile(bindingsPath(cfg), b, 0o644); err != nil {
		logf("会话绑定持久化失败（忽略）: %v", err)
	}
}

func loadBindings(cfg *config.Config) map[string]map[string]any {
	b, err := os.ReadFile(bindingsPath(cfg))
	if err != nil {
		return map[string]map[string]any{}
	}
	var out map[string]map[string]any
	if json.Unmarshal(b, &out) != nil || out == nil {
		return map[string]map[string]any{}
	}
	return out
}

// ---------- 回调加解密（HTTP 回调模式，aesKey 加解密） ----------

func aesKeyBytes(cfg *config.Config) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(cfg.DingtalkCallbackAESKey + "=")
	return raw, err
}

// CallbackSignature HMAC-SHA256(token, timestamp) → base64。
func CallbackSignature(timestamp, token string) string {
	mac := hmac.New(sha256.New, []byte(token))
	mac.Write([]byte(timestamp))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	pad := blockSize - len(data)%blockSize
	return append(data, bytes.Repeat([]byte{byte(pad)}, pad)...)
}

func pkcs7Unpad(data []byte) []byte {
	if len(data) == 0 {
		return data
	}
	pad := int(data[len(data)-1])
	if pad <= 0 || pad > len(data) {
		return data
	}
	return data[:len(data)-pad]
}

// CallbackEncrypt 加密应答（AES-CBC，IV=key[:16]；随机 16B + len + msg + robotCode）。
func CallbackEncrypt(cfg *config.Config, plain string) (string, error) {
	key, err := aesKeyBytes(cfg)
	if err != nil || len(key) < 32 {
		return "", fmt.Errorf("aesKey 不合法")
	}
	msg := []byte(plain)
	lenBuf := make([]byte, 4)
	binary.BigEndian.PutUint32(lenBuf, uint32(len(msg)))
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	data := append(append(random, lenBuf...), msg...)
	data = append(data, []byte(cfg.DingtalkRobotCode)...)
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	enc := cipher.NewCBCEncrypter(block, key[:16])
	padded := pkcs7Pad(data, block.BlockSize())
	out := make([]byte, len(padded))
	enc.CryptBlocks(out, padded)
	return base64.StdEncoding.EncodeToString(out), nil
}

// CallbackDecrypt 解密回调。
func CallbackDecrypt(cfg *config.Config, encryptB64 string) (string, error) {
	key, err := aesKeyBytes(cfg)
	if err != nil || len(key) < 32 {
		return "", fmt.Errorf("aesKey 不合法")
	}
	raw, err := base64.StdEncoding.DecodeString(encryptB64)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	if len(raw)%block.BlockSize() != 0 || len(raw) == 0 {
		return "", fmt.Errorf("密文长度不合法")
	}
	out := make([]byte, len(raw))
	dec := cipher.NewCBCDecrypter(block, key[:16])
	dec.CryptBlocks(out, raw)
	data := pkcs7Unpad(out)
	if len(data) < 20 {
		return "", fmt.Errorf("解密数据过短")
	}
	data = data[16:] // 去掉前 16 字节随机串
	msgLen := binary.BigEndian.Uint32(data[:4])
	if int(msgLen)+4 > len(data) {
		return "", fmt.Errorf("消息长度越界")
	}
	return string(data[4 : 4+msgLen]), nil
}

// ---------- 通道 ----------

// Channel 钉钉通道。
type Channel struct {
	cfg      *config.Config
	database *db.DB
	queue    *taskqueue.Queue

	mu            sync.Mutex
	bindings      map[string]map[string]any // session_id -> binding
	seenMsgIDs    []string
	seenMsgIDSet  map[string]bool
	lastMessageID map[string]int64     // session -> 已推送的最大消息 id
	pushCooldown  map[string]time.Time // session -> 推送失败后的冷却截止时间（防刷屏）
	token         string
	tokenExpireAt time.Time
	http          *http.Client
	stopCh        chan struct{}
	stopOnce      sync.Once
	wg            sync.WaitGroup
	started       bool
	Enabled       bool
	Connected     bool
	LastError     string
}

// NewChannel 构造通道（queue 可后置 SetQueue）。
func NewChannel(cfg *config.Config, database *db.DB) *Channel {
	return &Channel{
		cfg: cfg, database: database,
		bindings:      map[string]map[string]any{},
		seenMsgIDSet:  map[string]bool{},
		lastMessageID: map[string]int64{},
		pushCooldown:  map[string]time.Time{},
		http:          &http.Client{Timeout: 15 * time.Second},
		stopCh:        make(chan struct{}),
		Enabled:       cfg.DingtalkChannelEnabled(),
	}
}

// SetQueue 注入任务队列。
func (c *Channel) SetQueue(q *taskqueue.Queue) {
	c.mu.Lock()
	c.queue = q
	c.mu.Unlock()
}

// ResetEnabled 配置变更后重置启用态（settings 保存后调用）。
func (c *Channel) ResetEnabled() {
	c.Enabled = c.cfg.DingtalkChannelEnabled()
}

func (c *Channel) sleep(d time.Duration) bool {
	select {
	case <-c.stopCh:
		return false
	case <-time.After(d):
		return true
	}
}

// Start 启动通道（幂等；未配置时内部禁用）。
func (c *Channel) Start() error {
	if !c.Enabled {
		logf("凭据未配置（DINGTALK_APP_KEY/APP_SECRET/ROBOT_CODE），通道已禁用")
		return nil
	}
	c.mu.Lock()
	if c.started {
		c.mu.Unlock()
		return nil
	}
	c.started = true
	c.stopCh = make(chan struct{})
	// 恢复上次持久化的会话绑定；水位直接推到当前最新消息，
	// 避免重启后把历史回复全部重推
	for sid, binding := range loadBindings(c.cfg) {
		c.bindings[sid] = binding
		if maxID, err := c.database.GetMaxMessageID(sid); err == nil {
			c.lastMessageID[sid] = maxID
		}
	}
	queue := c.queue
	c.mu.Unlock()
	if queue != nil {
		_ = queue.Start() // 幂等
	}
	c.wg.Add(2)
	go c.streamLoop()
	go c.outboundLoop()
	logf("通道已启动（robotCode=%s）", c.cfg.DingtalkRobotCode)
	return nil
}

// Stop 停止通道。
func (c *Channel) Stop() {
	c.stopOnce.Do(func() { close(c.stopCh) })
	c.wg.Wait()
	c.mu.Lock()
	c.started = false
	c.Connected = false
	c.mu.Unlock()
	logf("通道已停止")
}

// Status 通道状态。
func (c *Channel) Status() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	sessions := make([]string, 0, len(c.bindings))
	for sid := range c.bindings {
		sessions = append(sessions, sid)
	}
	var lastErr any
	if c.LastError != "" {
		lastErr = c.LastError
	}
	return map[string]any{
		"enabled":             c.Enabled,
		"configured":          c.cfg.DingtalkConfigured(),
		"callback_configured": c.cfg.DingtalkCallbackToken != "" && c.cfg.DingtalkCallbackAESKey != "",
		"connected":           c.Connected,
		"robot_code":          orNil(c.cfg.DingtalkRobotCode),
		"sessions":            sessions,
		"last_error":          lastErr,
	}
}

func orNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ---- API 凭据 ----

func (c *Channel) accessToken(force bool) (string, error) {
	c.mu.Lock()
	if !force && c.token != "" && time.Now().Before(c.tokenExpireAt) {
		t := c.token
		c.mu.Unlock()
		return t, nil
	}
	c.mu.Unlock()
	cfg := c.cfg
	req, _ := http.NewRequest("GET",
		cfg.DingtalkOAPIBase+"/gettoken?appkey="+url.QueryEscape(cfg.DingtalkAppKey)+
			"&appsecret="+url.QueryEscape(cfg.DingtalkAppSecret), nil)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	var data map[string]any
	_ = json.Unmarshal(body, &data)
	token, _ := data["access_token"].(string)
	if resp.StatusCode != 200 || token == "" {
		return "", fmt.Errorf("gettoken 失败: %d %.200s", resp.StatusCode, string(body))
	}
	expiresIn := defaultTokenTTL
	if f, ok := data["expires_in"].(float64); ok && f > 200 {
		expiresIn = int(f)
	}
	c.mu.Lock()
	c.token = token
	c.tokenExpireAt = time.Now().Add(time.Duration(expiresIn-200) * time.Second)
	c.mu.Unlock()
	return token, nil
}
