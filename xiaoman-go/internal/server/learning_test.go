package server

import (
	"net/http"

	"path/filepath"
	"testing"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
	"xiaoman/internal/learning"
)

func learningFixture(t *testing.T) (http.Handler, learning.Store) {
	t.Helper()
	t.Setenv("AGENT_HUB_ADMIN_TOKEN", "")
	dir := t.TempDir()
	d, e := db.Open(filepath.Join(dir, "test.db"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { d.Close() })
	for range 2 {
		if e = d.InitSchema(); e != nil {
			t.Fatal(e)
		}
	}
	s := &Server{cfg: &config.Config{StaticDir: "../../../static", NotebookDir: filepath.Join(dir, "notes")}, database: d}
	_, e = s.notebookStore().Append("release", "发布验收", "构建通过，尚未核对镜像")
	if e != nil {
		t.Fatal(e)
	}
	return s.Handler(), learning.Store{DB: d.SQL()}
}
func TestLearningFlow(t *testing.T) {
	h, s := learningFixture(t)
	const path = "/admin/api/learning"
	call := func(a learningAction, want int) map[string]any {
		t.Helper()
		code, m := notebookDo(t, h, "POST", path, a)
		if code != want {
			t.Fatalf("%s: %d %v", a.Action, code, m)
		}
		return m
	}
	call(learningAction{Action: "track", Topic: "release", Phase: "review", Next: "核对镜像"}, 200)
	p := learning.Spec{Name: "交付", Scope: "*", Kind: "规则", When: []string{"部署"}, Except: []string{"草稿"}, Lesson: "分阶段", Method: "查镜像", Require: []string{"镜像"}, Cases: []learning.Case{{Text: "部署", Want: "missing"}, {Text: "部署", Want: "pass", Evidence: []string{"镜像"}}, {Text: "部署草稿", Want: "skip"}}}
	a := learningAction{Action: "propose", Topic: "release", Spec: p}
	id := int64(call(a, 200)["ID"].(float64))
	if call(a, 200)["ID"].(float64) != float64(id) {
		t.Fatal("duplicate")
	}
	match := func(n int) {
		t.Helper()
		v, e := s.Match("other", "部署")
		if e != nil || len(v) != n {
			t.Fatal(v, e)
		}
	}
	match(0)
	call(learningAction{Action: "publish", ID: id}, 200)
	match(1)
	call(learningAction{Action: "correction", ID: id, Detail: "补充反例"}, 200)
	call(learningAction{Action: "sleep"}, 200)
	call(learningAction{Action: "track", Topic: "release", Phase: "done"}, 200)
	call(learningAction{Action: "archive", Topic: "release"}, 200)
	for _, url := range []string{path, path + "?topic=release", path + "?version=1"} {
		code, m := notebookDo(t, h, "GET", url, nil)
		if code != 200 {
			t.Fatal(code, m)
		}
	}
	src, e := s.Sources(id)
	if e != nil || len(src) != 1 {
		t.Fatal(src, e)
	}
	a.Spec.Except = nil
	call(a, 400)
	a.Spec.Cases[2].Text = "其他"
	a.ID = id
	bad := int64(call(a, 200)["ID"].(float64))
	call(learningAction{Action: "publish", ID: bad}, 400)
	match(1)
	a.Spec = p
	a.Spec.Method = "改进"
	a.ID = 0
	stale := int64(call(a, 200)["ID"].(float64))
	call(learningAction{Action: "publish", ID: stale}, 400)
	call(learningAction{Action: "sample", ID: id, Detail: "独立纠偏", Case: learning.Case{Text: "新环境", Want: "missing"}}, 200)
	call(learningAction{Action: "retire", ID: id}, 200)
	call(learningAction{Action: "rollback", ID: id}, 400)
	call(learningAction{Action: "unsample", ID: 1}, 200)
	match(0)
	call(learningAction{Action: "rollback", ID: id}, 200)
	match(1)
	call(learningAction{Action: "restore", Topic: "release"}, 200)
	t.Setenv("AGENT_HUB_ADMIN_TOKEN", "test")
	call(a, 401)
}
