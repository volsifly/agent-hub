package dispatcher

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/compose"

	"xiaoman/internal/config"
)

type modelTransportFunc func(*http.Request) (*http.Response, error)

func (f modelTransportFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestDispatcherStepLimit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		maxSteps int
		rounds   int
		wantErr  bool
	}{
		{name: "old limit", maxSteps: 30, rounds: 20, wantErr: true},
		{name: "new default", rounds: 20},
		{name: "default still bounded", rounds: 120, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newOmpTestDispatcher(t, &config.Config{DispatcherMaxSteps: tc.maxSteps})
			calls := 0
			model, err := openai.NewChatModel(t.Context(), &openai.ChatModelConfig{
				Model: "test",
				HTTPClient: &http.Client{Transport: modelTransportFunc(func(*http.Request) (*http.Response, error) {
					calls++
					reason := "stop"
					msg := `{"role":"assistant","content":"完成"}`
					if calls <= tc.rounds {
						reason = "tool_calls"
						msg = fmt.Sprintf(`{"role":"assistant","tool_calls":[{"id":"call-%d","type":"function","function":{"name":"read_memory","arguments":"{}"}}]}`, calls)
					}
					body := fmt.Sprintf(`{"choices":[{"index":0,"message":%s,"finish_reason":%q}]}`, msg, reason)
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				})},
			})
			if err != nil {
				t.Fatal(err)
			}
			d.model = model
			reply, err := d.Handle(t.Context(), HandleRequest{SessionID: "test", UserText: "执行长链路"})
			if tc.wantErr {
				// 迁移到 adk.ChatModelAgent 后，迭代上限由 adk 抛出 ErrExceedMaxIterations；
				// 保留对旧 compose.ErrExceedMaxSteps 的兼容判断以防回退测试。
				if !errors.Is(err, adk.ErrExceedMaxIterations) && !errors.Is(err, compose.ErrExceedMaxSteps) {
					t.Fatalf("应达到步数/迭代上限，调用 %d 次，得到 %v", calls, err)
				}
			} else if err != nil || reply.Text != "完成" || calls != tc.rounds+1 {
				t.Fatalf("长链路应完整执行，调用 %d 次，回复 %q，错误 %v", calls, reply.Text, err)
			}
		})
	}
}
