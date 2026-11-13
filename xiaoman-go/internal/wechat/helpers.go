// helpers.go wechat 包内部小工具：HTTP 客户端、multipart、共享会话注入等。
package wechat

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"xiaoman/internal/db"
	"xiaoman/internal/iolayers"
)

func logfGlobal(format string, args ...any) {
	log.Printf("[wechat] "+format, args...)
}

var sharedSession func() string

// SetSharedSession 注入共享会话 id（main 调用）。
func SetSharedSession(fn func() string) { sharedSession = fn }

func sharedSessionID() string {
	if sharedSession != nil {
		return sharedSession()
	}
	return "default"
}

var mediaDir func() string

// SetMediaDir 注入微信媒体落盘目录（main 调用）。
func SetMediaDir(fn func() string) { mediaDir = fn }

// saveUploadMedia 落盘媒体到统一附件表（ilink 接入层用）。
func saveUploadMedia(cfg *IlinkConfig, data []byte, name, mimeType string) (*iolayers.Attachment, error) {
	dir := cfg.MediaDir
	if mediaDir != nil {
		dir = mediaDir()
	}
	return iolayers.SaveUpload(databaseForUpload(), data, name, "wechat", mimeType, dir)
}

var uploadDB *db.DB

// SetUploadDB 注入附件落库用的 DB（main 调用）。
func SetUploadDB(d *db.DB) { uploadDB = d }

func databaseForUpload() *db.DB { return uploadDB }

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func orDefaultStr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func baseName(p string) string {
	if idx := strings.LastIndex(p, "/"); idx >= 0 {
		return p[idx+1:]
	}
	return p
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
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

func sleepChan(stop <-chan struct{}, d time.Duration) bool {
	select {
	case <-stop:
		return false
	case <-time.After(d):
		return true
	}
}

// httpClient 带超时与简单错误包装的 HTTP 客户端。
type httpClient struct{ client *http.Client }

func newHTTPClient(timeout time.Duration) *httpClient {
	return &httpClient{client: &http.Client{Timeout: timeout}}
}

// PostJSON POST JSON 并解析应答；非 2xx 返回错误。
func (h *httpClient) PostJSON(rawURL string, body map[string]any,
	headers map[string]string) (map[string]any, error) {
	b, _ := json.Marshal(body)
	req, err := http.NewRequest("POST", rawURL, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if headers["Content-Type"] == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("POST %s HTTP %d: %.200s", rawURL, resp.StatusCode, raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("POST %s 返回非 JSON: %v", rawURL, err)
	}
	return out, nil
}

// GetJSON GET JSON。
func (h *httpClient) GetJSON(rawURL string, headers map[string]string,
	timeout ...time.Duration) (map[string]any, error) {
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := h.client
	if len(timeout) > 0 {
		client = &http.Client{Timeout: timeout[0]}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("GET %s HTTP %d: %.200s", rawURL, resp.StatusCode, raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("GET %s 返回非 JSON: %v", rawURL, err)
	}
	return out, nil
}

// GetRaw GET 字节。
func (h *httpClient) GetRaw(rawURL string, headers map[string]string,
	timeout time.Duration) ([]byte, error) {
	req, err := http.NewRequest("GET", rawURL, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("GET %s HTTP %d", rawURL, resp.StatusCode)
	}
	return raw, nil
}

// PostRaw POST 字节，返回 (状态码, 响应头, 错误)。
func (h *httpClient) PostRaw(rawURL string, body []byte, headers map[string]string,
	timeout time.Duration) (int, http.Header, error) {
	req, err := http.NewRequest("POST", rawURL, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, resp.Header, nil
}

// DownloadTo 下载 URL 到内存。
func (h *httpClient) DownloadTo(rawURL string) ([]byte, string, error) {
	resp, err := h.client.Get(rawURL)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("下载 HTTP %d", resp.StatusCode)
	}
	ctype := strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	return raw, ctype, nil
}

var _ = os.Getenv
var _ = filepath.Join
