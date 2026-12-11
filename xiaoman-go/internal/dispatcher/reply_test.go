package dispatcher

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/cloudwego/eino-ext/components/model/openai"
)

func TestAgentSelectsReplyReference(t *testing.T) {
	d := newOmpTestDispatcher(t, nil)
	id, err := d.database.InsertMessage("test", "user", nil, "原始问题", "dingtalk")
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	d.model, err = openai.NewChatModel(t.Context(), &openai.ChatModelConfig{
		Model: "test",
		HTTPClient: &http.Client{Transport: modelTransportFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			reason := "stop"
			msg := `{"role":"assistant","content":"这是正文"}`
			if calls == 1 {
				body, err := io.ReadAll(req.Body)
				if err != nil {
					return nil, err
				}
				if !strings.Contains(string(body), fmt.Sprintf("message_id=%d", id)) {
					t.Fatal("the model did not receive the source message ID")
				}
				reason = "tool_calls"
				msg = fmt.Sprintf(`{"role":"assistant","tool_calls":[{"id":"quote","type":"function","function":{"name":"set_reply_reference","arguments":%q}}]}`,
					fmt.Sprintf(`{"message_id":%d}`, id))
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"choices":[{"index":0,"message":%s,"finish_reason":%q}]}`, msg, reason))),
			}, nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := d.Handle(t.Context(), HandleRequest{SessionID: "test", MessageID: &id, UserText: "原始问题"})
	if err != nil || reply.Text != "这是正文" || reply.ReplyToMessageID != id {
		t.Fatalf("reply=%+v, err=%v", reply, err)
	}
	announcement, err := d.Handle(t.Context(), HandleRequest{SessionID: "test", UserText: "独立事件通知"})
	if err != nil || announcement.ReplyToMessageID != 0 {
		t.Fatalf("reference leaked into an unrelated turn: %+v, err=%v", announcement, err)
	}
}
