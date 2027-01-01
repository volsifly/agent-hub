package dispatcher

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/tool"
	"xiaoman/internal/config"
	"xiaoman/internal/db"
	"xiaoman/internal/learning"
	"xiaoman/internal/notebook"
)

func TestLearningToolsAndSleep(t *testing.T) {
	dir := t.TempDir()
	database, e := db.Open(filepath.Join(dir, "d.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer database.Close()
	if e = database.InitSchema(); e != nil {
		t.Fatal(e)
	}
	d := &Dispatcher{cfg: &config.Config{DataDir: dir, NotebookDir: filepath.Join(dir, "notebook"), MemoryPath: filepath.Join(dir, "memory.md")}, database: database}
	s := learning.Store{DB: database.SQL()}
	turn := &memoryTurn{store: s, text: "只改文档", task: "task1"}
	req := HandleRequest{SessionID: "s", TaskID: "task1", memory: turn}
	tools, names := d.buildTools(req)
	invoke := func(name, args string) string {
		t.Helper()
		for i, n := range names {
			if n == name {
				out, e := tools[i].(tool.InvokableTool).InvokableRun(t.Context(), args)
				if e != nil {
					t.Fatal(e)
				}
				return out
			}
		}
		t.Fatal(name)
		return ""
	}
	if _, e = notebook.NewStore(d.cfg.NotebookDir).Append("docs", "文档", "只改文档"); e != nil {
		t.Fatal(e)
	}
	out := invoke("notebook_write", `{"topic_key":"docs","summary":"只改文档","status":"done","mode":"append"}`)
	if !strings.Contains(out, "复盘") {
		t.Fatal(out)
	}
	count := 0
	generate := func(ctx context.Context, in string) (string, error) {
		count++
		return `{"program":{"Name":"范围","Kind":"规则","Lesson":"只改文档","Method":"核对","When":["文档"],"Cases":[{"Text":"文档","Want":"pass"},{"Text":"别的","Want":"skip"}]}}`, nil
	}
	for range 2 {
		if e = d.reflectCompleted(t.Context(), generate); e != nil {
			t.Fatal(e)
		}
	}
	if count != 1 {
		t.Fatal(count)
	}
	vv, e := s.Versions()
	if e != nil || len(vv) != 1 || vv[0].State != "pending" {
		t.Fatal(vv, e)
	}
	if e = s.Review(vv[0].ID, "publish"); e != nil {
		t.Fatal(e)
	}
	if v, e := s.Match("other", turn.text); e != nil || len(v) != 0 {
		t.Fatal(v, e)
	}
	if out = invoke("capability_check", `{"id":1,"evidence":[]}`); !strings.Contains(out, "pass") {
		t.Fatal(out)
	}
	out = invoke("propose_capability", `{"base":1,"program":{"Name":"范围","Kind":"规则","Lesson":"只改文档","Method":"核对","When":["文档"],"Deny":["write_memory"],"Cases":[{"Text":"文档","Want":"pass"},{"Text":"别的","Want":"skip"}]}}`)
	if !strings.Contains(out, "#2") {
		t.Fatal(out)
	}
	if e = s.Review(2, "publish"); e != nil {
		t.Fatal(e)
	}
	if out = invoke("write_memory", "{}"); !strings.Contains(out, "禁止") {
		t.Fatal(out)
	}
}
