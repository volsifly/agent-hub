package server

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"

	"xiaoman/internal/learning"
	"xiaoman/internal/notebook"
)

func (s *Server) learningView(w http.ResponseWriter, r *http.Request) {
	store := learning.Store{DB: s.database.SQL()}
	q := r.URL.Query()
	result := map[string]any{}
	var e error
	switch {
	case q.Has("version"):
		id, _ := strconv.ParseInt(q.Get("version"), 10, 64)
		result["Sources"], e = store.Sources(id)
	case q.Has("topic"):
		key := q.Get("topic")
		if key != notebook.SanitizeKey(key) {
			errJSON(w, 400, "主题无效")
			return
		}
		_, body, err := s.notebookStore().Get(key)
		if err != nil {
			errJSON(w, 404, "找不到主题")
			return
		}
		result["Body"] = body
		records, _ := s.buildNotebookRelations(key)
		rows, err := s.database.SQL().Query(`SELECT l.message,coalesce(m.content,''),l.task FROM learning_links l LEFT JOIN messages m ON m.id=l.message AND m.session_id=l.session WHERE topic=? ORDER BY l.message`, key)
		if err != nil {
			errJSON(w, 500, err.Error())
			return
		}
		type link struct {
			ID         int64
			Text, Task string
		}
		links := []link{}
		for rows.Next() {
			var l link
			if e = rows.Scan(&l.ID, &l.Text, &l.Task); e != nil {
				break
			}
			links = append(links, l)
		}
		if e == nil {
			e = rows.Err()
		}
		rows.Close()
		seen := map[string]bool{}
		for _, r := range records {
			seen[r.TaskID] = true
		}
		for _, l := range links {
			if l.Task != "" && !seen[l.Task] {
				seen[l.Task] = true
				if rec := s.database.ResolveNotebookTaskRef(l.Task); rec.TaskID == l.Task {
					records = append(records, rec)
				}
			}
		}
		result["Records"] = records
		result["Messages"] = links
	default:
		result["Active"], e = s.notebookStore().List(q.Get("q"), math.MaxInt)
		if e == nil {
			result["Archived"], e = s.notebookStore().ListArchived(q.Get("q"), math.MaxInt)
		}
		if e == nil {
			result["Goals"], e = store.Goals()
			if e == nil {
				result["Samples"], e = store.Samples()
			}
		}
		if e == nil {
			result["Versions"], e = store.Versions()
		}
		if e == nil {
			result["Events"], e = store.Events()
		}
		if e == nil {
			result["Report"], e = store.Report()
		}
	}
	if e != nil {
		errJSON(w, 500, e.Error())
		return
	}
	writeJSON(w, 200, result)
}

type learningAction struct {
	Action, Topic, Phase, Next, Detail, Task string
	ID                                       int64
	Spec                                     learning.Spec
	Case                                     learning.Case
}

func (s *Server) learningAction(w http.ResponseWriter, r *http.Request) {
	if strings.Split(r.Header.Get("Content-Type"), ";")[0] != "application/json" {
		errJSON(w, 415, "需要 JSON")
		return
	}
	var a learningAction
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&a); err != nil {
		errJSON(w, 400, err.Error())
		return
	}
	store := learning.Store{DB: s.database.SQL()}
	var e error
	out := map[string]any{"ok": true}
	switch a.Action {
	case "propose", "track", "archive", "restore":
		if a.Topic != notebook.SanitizeKey(a.Topic) {
			errJSON(w, 400, "主题无效")
			return
		}
		n := s.notebookStore()
		t, body, err := n.Get(a.Topic)
		if err != nil {
			errJSON(w, 404, "主题不存在")
			return
		}
		switch a.Action {
		case "propose":
			if a.Spec.Scope == "" {
				a.Spec.Scope = a.Topic
			}
			out["ID"], e = store.Propose(a.Topic, body, a.Spec, a.ID)
		case "track":
			if t.Archived {
				e = errors.New("请先恢复主题")
				break
			}
			if len(a.Next) > 3000 {
				e = errors.New("下一步过长")
				break
			}
			if a.Phase == "done" || a.Phase == "error" || a.Phase == "in_progress" || a.Phase == "mine" || a.Phase == "blocked" || a.Phase == "review" || a.Phase == "waiting" {
				phase := a.Phase
				if phase != "done" && phase != "error" {
					phase = "in_progress"
				}
				if t.Status != phase {
					_, e = n.SetStatus(a.Topic, phase)
				}
				if e == nil {
					e = store.Track(learning.Goal{Topic: a.Topic, Phase: a.Phase, Next: a.Next}, "", 0, "")
				}
			} else {
				e = errors.New("未知状态")
			}
		case "archive":
			_, e = n.Archive(a.Topic)
		case "restore":
			_, e = n.Restore(a.Topic)
		}
	case "publish", "rollback", "reject", "retire":
		e = store.Review(a.ID, a.Action)
	case "accepted", "correction":
		if strings.TrimSpace(a.Detail) == "" {
			e = errors.New("请填写验收依据或纠偏原因")
		} else {
			e = store.Log(a.ID, a.Action, a.Task, a.Detail)
		}
	case "replay":
		if e = a.Spec.Validate(); e == nil {
			out["Result"] = a.Spec.Run(a.Case.Text, a.Case.Evidence)
		}
	case "sample":
		e = store.AddSample(a.ID, a.Case, a.Detail)
	case "unsample":
		e = store.RemoveSample(a.ID)
	case "sleep":
		e = store.Sleep()
	default:
		e = errors.New("未知操作")
	}
	if e != nil {
		errJSON(w, 400, e.Error())
		return
	}
	writeJSON(w, 200, out)
}
