package dispatcher

import (
	"fmt"
	"testing"
	"time"

	"xiaoman/internal/config"
)

// TestScheduledLLMTimeouts 验证定时任务独享更充裕的单次 HTTP 调用超时与整轮预算，
// 且两者的 HTTP client 超时值确实生效（eino 在 HTTPClient 非空时忽略 ChatModelConfig.Timeout）。
func TestScheduledLLMTimeouts(t *testing.T) {
	if defaultLLMTimeout >= scheduledLLMTimeout {
		t.Fatalf("scheduled timeout must exceed default: %v vs %v", scheduledLLMTimeout, defaultLLMTimeout)
	}
	if defaultRunTimeout >= scheduledRunTimeout {
		t.Fatalf("scheduled run timeout must exceed default: %v vs %v", scheduledRunTimeout, defaultRunTimeout)
	}
	if scheduledLLMTimeout > scheduledRunTimeout {
		t.Fatalf("single call timeout must not exceed run timeout")
	}
	cfg := &config.Config{LLMAPIKey: "test-key", LLMModel: "test-model"}
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		want    time.Duration
	}{
		{"default", defaultLLMTimeout, 120 * time.Second},
		{"scheduled", scheduledLLMTimeout, 300 * time.Second},
	} {
		client, err := cfg.NewLLMHTTPClient(tc.timeout)
		if err != nil || client.Timeout != tc.want {
			t.Fatalf("%s client timeout: got %v, err %v, want %v", tc.name, client.Timeout, err, tc.want)
		}
	}
}

// TestScheduledHistoryCap 验证定时任务注入的跨轮历史被封顶，普通事件维持配置值。
func TestScheduledHistoryCap(t *testing.T) {
	cfg := &config.Config{HistoryAutoContextEnabled: true, HistoryAutoContextMaxMessages: 30}
	d := newOmpTestDispatcher(t, cfg)
	for i := 0; i < 30; i++ {
		if _, err := d.database.InsertMessage("default", "user", nil, fmt.Sprintf("msg-%d", i), "web"); err != nil {
			t.Fatal(err)
		}
	}
	// buildInput 读 maxHistory+1 条以容忍排除本轮消息，excludeMessageID 为 nil 时全量带入。
	normal := d.buildInput("default", "now", nil, nil, false)
	if len(normal) != cfg.HistoryAutoContextMaxMessages+1 {
		t.Fatalf("normal input messages = %d, want %d", len(normal), cfg.HistoryAutoContextMaxMessages+1)
	}
	scheduled := d.buildInput("default", "now", nil, nil, true)
	if len(scheduled) != scheduledHistoryMaxMessages+2 {
		t.Fatalf("scheduled input messages = %d, want %d", len(scheduled), scheduledHistoryMaxMessages+2)
	}
	if got := scheduled[len(scheduled)-1].Content; got != "now" {
		t.Fatalf("last message = %q, want current user text", got)
	}
}
