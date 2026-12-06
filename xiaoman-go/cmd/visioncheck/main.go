// visioncheck 直连主模型（LLM_* 配置，如 deepseek-flash）验证图片识别能力：
// 把本地图片 base64 成 data:image/...;base64,... 塞进 OpenAI 兼容
// /chat/completions 的 user 消息 content 数组，交由主模型直接识图，
// 不依赖任何 VISION_* 配置（等价于 pipeline 内联路径的线协议格式）。
//
// 用法（在 xiaoman-go 目录下）：
//
//	AGENT_HUB_ENV_FILE=/path/to/agent-hub/.env \
//	  go run ./cmd/visioncheck -img /path/to/img.jpg \
//	    [-prompt "..."] [-expect "21.76,2026/11/02"] [-timeout 120]
//
// 退出码：0=成功（若指定 -expect 则要求全部命中），1=失败。
package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

const defaultPrompt = "请用中文识别这张图片里的全部关键信息。" +
	"如果是交易明细/账单/截图，请逐行列出日期、时间、交易类型与金额等要素，" +
	"不要遗漏任何数字。"

func loadEnv() {
	candidates := []string{}
	if v := strings.TrimSpace(os.Getenv("AGENT_HUB_ENV_FILE")); v != "" {
		candidates = append(candidates, v)
	}
	candidates = append(candidates, ".env", "../.env", "../../.env")
	for _, f := range candidates {
		if _, err := os.Stat(f); err == nil {
			_ = godotenv.Load(f)
			fmt.Fprintf(os.Stderr, "[visioncheck] 已加载 env 文件: %s\n", f)
			return
		}
	}
	fmt.Fprintln(os.Stderr, "[visioncheck] 未找到 .env，仅使用当前环境变量")
}

func effectiveBaseURL() string {
	provider := strings.ToLower(strings.TrimSpace(os.Getenv("LLM_PROVIDER")))
	base := strings.TrimSpace(os.Getenv("LLM_BASE_URL"))
	if base != "" {
		return base
	}
	switch provider {
	case "deepseek":
		return "https://api.deepseek.com"
	case "dashscope":
		return "https://dashscope.aliyuncs.com/compatible-mode/v1"
	default:
		return ""
	}
}

func sniffMime(path string, head []byte) string {
	switch {
	case len(head) >= 3 && head[0] == 0xff && head[1] == 0xd8 && head[2] == 0xff:
		return "image/jpeg"
	case len(head) >= 8 && head[0] == 0x89 && head[1] == 'P':
		return "image/png"
	case len(head) >= 6 && (string(head[:3]) == "GIF"):
		return "image/gif"
	case len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WEBP":
		return "image/webp"
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".bmp":
		return "image/bmp"
	}
	return "image/jpeg"
}

func main() {
	img := flag.String("img", "", "待识别图片路径（必填）")
	prompt := flag.String("prompt", defaultPrompt, "随图片发给主模型的文本提示")
	expect := flag.String("expect", "", "逗号分隔的期望关键词（命中判定做了 $/- /. 分隔符归一）")
	timeout := flag.Int("timeout", 120, "HTTP 超时秒数")
	maxMB := flag.Float64("max-mb", 20, "图片大小上限 MB（超限直接拒绝，不截断）")
	flag.Parse()

	if *img == "" {
		fmt.Fprintln(os.Stderr, "缺少 -img 参数")
		os.Exit(1)
	}
	loadEnv()
	apiKey := strings.TrimSpace(os.Getenv("LLM_API_KEY"))
	model := strings.TrimSpace(os.Getenv("LLM_MODEL"))
	base := effectiveBaseURL()
	if apiKey == "" || model == "" || base == "" {
		fmt.Fprintf(os.Stderr, "主模型配置缺失：LLM_API_KEY=%v LLM_MODEL=%q LLM_BASE_URL=%q\n",
			apiKey != "", model, base)
		os.Exit(1)
	}

	// 读图片 + base64（与 pipeline/vision.InlineImages 相同的线协议格式）
	st, err := os.Stat(*img)
	if err != nil {
		fmt.Fprintf(os.Stderr, "图片不可读: %v\n", err)
		os.Exit(1)
	}
	if st.Size() > int64(*maxMB*1024*1024) {
		fmt.Fprintf(os.Stderr, "图片 %.2fMB 超过上限 %gMB\n", float64(st.Size())/1048576, *maxMB)
		os.Exit(1)
	}
	data, err := os.ReadFile(*img)
	if err != nil {
		fmt.Fprintf(os.Stderr, "读取图片失败: %v\n", err)
		os.Exit(1)
	}
	head := data
	if len(head) > 16 {
		head = head[:16]
	}
	mimeType := sniffMime(*img, head)
	dataURL := "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data)
	fmt.Fprintf(os.Stderr, "[visioncheck] 图片=%s（%d 字节，%s）model=%s base=%s\n",
		filepath.Base(*img), len(data), mimeType, model, base)

	// OpenAI 兼容多模态请求：同一条 user 消息的 content 数组 = [text, image_url]
	payload := map[string]any{
		"model": model,
		"messages": []map[string]any{{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": *prompt},
				{"type": "image_url", "image_url": map[string]string{"url": dataURL}},
			},
		}},
		"max_tokens": 2000,
	}
	body, _ := json.Marshal(payload)
	url := strings.TrimRight(base, "/")
	if !strings.HasSuffix(url, "/chat/completions") {
		url += "/chat/completions"
	}
	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		fmt.Fprintf(os.Stderr, "构造请求失败: %v\n", err)
		os.Exit(1)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: time.Duration(*timeout) * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "请求失败: %v\n", err)
		os.Exit(1)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		fmt.Fprintf(os.Stderr, "HTTP %d: %.500s\n", resp.StatusCode, string(raw))
		os.Exit(1)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content any `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Choices) == 0 {
		fmt.Fprintf(os.Stderr, "响应解析失败: %v\n%.500s\n", err, string(raw))
		os.Exit(1)
	}
	var text string
	switch c := out.Choices[0].Message.Content.(type) {
	case string:
		text = c
	case []any:
		var parts []string
		for _, p := range c {
			if m, ok := p.(map[string]any); ok {
				if t, _ := m["text"].(string); t != "" {
					parts = append(parts, t)
				}
			}
		}
		text = strings.Join(parts, "\n")
	}
	fmt.Println("========== 主模型返回 ==========")
	fmt.Println(strings.TrimSpace(text))
	fmt.Println("================================")

	// 关键要素命中判定（$ 与 -/. 分隔符归一，兼容 2026-11-02 / 2026.11.02 等写法）
	if *expect == "" {
		return
	}
	norm := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		s = strings.ReplaceAll(s, "$", "")
		s = strings.ReplaceAll(s, "-", "/")
		s = strings.ReplaceAll(s, ".", "/")
		return s
	}
	hay := norm(text)
	var missing []string
	for _, tok := range strings.Split(*expect, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		if !strings.Contains(hay, norm(tok)) {
			missing = append(missing, tok)
		}
	}
	if len(missing) > 0 {
		fmt.Fprintf(os.Stderr, "[visioncheck] FAIL：未命中关键词 %v\n", missing)
		os.Exit(1)
	}
	fmt.Println("[visioncheck] PASS：全部期望关键词命中，主模型识图成功（未依赖 VISION_* 配置）")
}
