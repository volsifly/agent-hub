package dispatcher

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/cloudwego/eino/components/tool"
	"xiaoman/internal/learning"
	"xiaoman/internal/notebook"
)

// Each dispatch has a private scope. Never infer a project from the last chat.
type memoryTurn struct {
	mu                sync.RWMutex
	store             learning.Store
	topic, text, task string
}

func (m *memoryTurn) matching() ([]learning.Version, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.store.Match(m.topic, m.text)
}

type guardedTool struct {
	tool.InvokableTool
	turn *memoryTurn
	name string
}

func (t guardedTool) InvokableRun(ctx context.Context, args string, opts ...tool.Option) (string, error) {
	vv, e := t.turn.matching()
	if e != nil {
		return "", e
	}
	for _, v := range vv {
		if slices.Contains(v.Spec.Deny, t.name) {
			_ = t.turn.store.Log(v.ID, "blocked", t.turn.task, t.name)
			return fmt.Sprintf("能力 #%d 禁止使用 %s，请停止该操作并说明原因。", v.ID, t.name), nil
		}
	}
	return t.InvokableTool.InvokableRun(ctx, args, opts...)
}

type checkArgs struct {
	ID       int64    `json:"id" jsonschema:"当前命中能力编号"`
	Evidence []string `json:"evidence" jsonschema:"已实际核实的证据名称列表，禁止猜测"`
}

func (m *memoryTurn) check(_ context.Context, a checkArgs) (string, error) {
	vv, e := m.matching()
	if e != nil {
		return "", e
	}
	for _, v := range vv {
		if v.ID == a.ID {
			result := v.Spec.Run(m.text, a.Evidence)
			if e = m.store.Log(v.ID, "check", m.task, result.Status); e != nil {
				return "", e
			}
			return toJSON(result)
		}
	}
	return "能力未命中或已停用", nil
}

type proposeArgs struct {
	Base    int64         `json:"base,omitempty" jsonschema:"改进已有能力时传现行编号"`
	Program learning.Spec `json:"program"`
}

func (m *memoryTurn) propose(dir string) func(context.Context, proposeArgs) (string, error) {
	return func(_ context.Context, a proposeArgs) (string, error) {
		m.mu.RLock()
		topic := m.topic
		m.mu.RUnlock()
		if topic == "" {
			return "请先完成 notebook_write，绑定本轮来源主题", nil
		}
		_, body, e := notebook.NewStore(dir).Get(topic)
		if e != nil {
			return "", e
		}
		if a.Program.Scope == "" {
			a.Program.Scope = topic
		}
		id, e := m.store.Propose(topic, body, a.Program, a.Base)
		if e != nil {
			return "提案未保存：" + e.Error(), nil
		}
		return fmt.Sprintf("已记录能力 #%d 的证据，未经审核的新版本不会生效", id), nil
	}
}
func (d *Dispatcher) trackNotebook(req HandleRequest) func(context.Context, notebookWriteArgs) (string, error) {
	return func(ctx context.Context, a notebookWriteArgs) (string, error) {
		out, e := d.notebookWrite(ctx, a)
		if e != nil || !strings.HasPrefix(out, "已记入") || req.memory == nil {
			return out, e
		}
		key := notebook.SanitizeKey(a.TopicKey)
		phase := notebook.NormalizeStatus(a.Status)
		if phase == "" {
			phase = "in_progress"
		}
		if phase == "in_progress" && a.Phase != "" && a.Phase != "done" {
			phase = a.Phase
		}
		var id int64
		if req.MessageID != nil {
			id = *req.MessageID
		}
		m := req.memory
		if e = m.store.Track(learning.Goal{Topic: key, Phase: phase, Next: a.Next}, req.SessionID, id, req.TaskID); e != nil {
			return out + "；关联失败：" + e.Error(), nil
		}
		m.mu.Lock()
		m.topic = key
		m.mu.Unlock()
		vv, e := m.store.Match(key, m.text)
		if e != nil {
			return out, e
		}
		vv = slices.DeleteFunc(vv, func(v learning.Version) bool { return v.Spec.Scope == "*" })
		if phase == "done" || phase == "error" {
			out += "\n复盘：下次如何少走弯路？有可复用教训时调用 propose_capability，无新知识不提案。"
		}
		return out + m.store.Prompt(vv, m.task), nil
	}
}
