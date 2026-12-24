package agycli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type cliServerInfo struct {
	Port      int    `json:"port"`
	CSRFToken string `json:"csrfToken"`
}

// deriveTitle 从任务 prompt 中提取一个简洁的中文会话标题（最多 32 个字符）。
// 若 prompt 被 <task>...</task> 等 XML 标签包裹，优先提取标签内部的首行正文，
// 避免把 "<task>" 当成标题。
func deriveTitle(task string) string {
	src := task
	if start := strings.Index(src, "<task>"); start >= 0 {
		inner := src[start+len("<task>"):]
		if end := strings.Index(inner, "</task>"); end >= 0 {
			inner = inner[:end]
		}
		if strings.TrimSpace(inner) != "" {
			src = inner
		}
	}
	for _, line := range strings.Split(src, "\n") {
		s := strings.TrimSpace(line)
		// 跳过纯标签行（如 <context>、</task> 等）
		if strings.HasPrefix(s, "<") && strings.HasSuffix(s, ">") && !strings.Contains(s, " ") {
			continue
		}
		s = strings.TrimLeft(s, "#-*>` \t")
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		// 压缩连续空白为单个空格
		s = strings.Join(strings.Fields(s), " ")
		runes := []rune(s)
		if len(runes) > 32 {
			return string(runes[:32]) + "…"
		}
		return s
	}
	return ""
}

// loadServerEndpoint 优先从环境变量读取 agy 语言服务地址和 CSRF Token，
// 未设置时回退读取 ~/.gemini/antigravity-cli/daemon/cli-server.json。
func loadServerEndpoint() (addr, csrf string, ok bool) {
	addr = strings.TrimSpace(os.Getenv("ANTIGRAVITY_LS_ADDRESS"))
	csrf = strings.TrimSpace(os.Getenv("ANTIGRAVITY_CSRF_TOKEN"))
	if addr != "" && csrf != "" {
		return addr, csrf, true
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", "", false
	}
	raw, err := os.ReadFile(filepath.Join(home, ".gemini", "antigravity-cli", "daemon", "cli-server.json"))
	if err != nil {
		return "", "", false
	}
	var info cliServerInfo
	if err := json.Unmarshal(raw, &info); err != nil || info.Port <= 0 || info.CSRFToken == "" {
		return "", "", false
	}
	return fmt.Sprintf("127.0.0.1:%d", info.Port), info.CSRFToken, true
}

// setConversationTitle 调用本机 ConversationService/UpdateConversation
// 为指定会话设置自定义标题（annotations.title），覆盖后台自动生成的英文摘要。
func setConversationTitle(conversationID, title string) error {
	if conversationID == "" || title == "" {
		return nil
	}
	addr, csrf, ok := loadServerEndpoint()
	if !ok {
		return fmt.Errorf("未找到运行中的 agy cli-server")
	}
	body, err := json.Marshal(map[string]any{
		"conversationId": conversationID,
		"annotations": map[string]any{
			"title": title,
		},
	})
	if err != nil {
		return err
	}
	url := fmt.Sprintf("http://%s/product.v1.ConversationService/UpdateConversation", addr)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("x-antigravity-csrf-token", csrf)

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}
