// Package learning turns notebook outcomes into reviewed, replayable capabilities.
package learning

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const Schema = `
CREATE TABLE IF NOT EXISTS learning_goals(
 topic TEXT PRIMARY KEY, phase TEXT NOT NULL, next TEXT NOT NULL, updated TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS learning_links(
 topic TEXT, session TEXT, message INTEGER, task TEXT, PRIMARY KEY(topic,session,message,task));
CREATE TABLE IF NOT EXISTS learning_versions(
 id INTEGER PRIMARY KEY, name TEXT NOT NULL, base INTEGER NOT NULL, state TEXT NOT NULL,
 spec TEXT NOT NULL, created TEXT NOT NULL, published TEXT);
CREATE UNIQUE INDEX IF NOT EXISTS learning_live ON learning_versions(name) WHERE state='live';
CREATE TABLE IF NOT EXISTS learning_sources(
 version INTEGER, topic TEXT, body TEXT NOT NULL, created TEXT NOT NULL, PRIMARY KEY(version,topic,body));
CREATE TABLE IF NOT EXISTS learning_events(
 id INTEGER PRIMARY KEY, version INTEGER, kind TEXT, task TEXT, detail TEXT, created TEXT);
CREATE INDEX IF NOT EXISTS learning_by_version ON learning_events(version,kind);
CREATE TABLE IF NOT EXISTS learning_samples(
 id INTEGER PRIMARY KEY, name TEXT NOT NULL, sample TEXT NOT NULL, reason TEXT NOT NULL, created TEXT NOT NULL, UNIQUE(name,sample));
CREATE TABLE IF NOT EXISTS learning_processed(
 topic TEXT PRIMARY KEY, digest TEXT NOT NULL, outcome TEXT NOT NULL, created TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS learning_reviews(
 day TEXT PRIMARY KEY, report TEXT NOT NULL);
`

type Store struct{ DB *sql.DB }
type Goal struct{ Topic, Phase, Next, Updated string }
type Version struct {
	ID, Base                  int64
	State, Created, Published string
	Spec                      Spec
	Topics                    []string
}
type Event struct {
	Version                     int64
	Kind, Task, Detail, Created string
}
type Source struct{ Topic, Body, Created string }

func now() string { return time.Now().Format("2006-01-02T15:04:05") }
func (s Store) Track(g Goal, session string, message int64, task string) error {
	switch g.Phase {
	case "in_progress", "waiting", "review", "blocked", "mine", "done", "error":
	default:
		return errors.New("未知任务状态")
	}
	if g.Topic == "" || len(g.Next) > 3000 {
		return errors.New("主题为空或下一步过长")
	}
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	_, e = tx.Exec(`INSERT INTO learning_goals VALUES(?,?,?,?) ON CONFLICT(topic) DO UPDATE SET phase=excluded.phase,next=excluded.next,updated=excluded.updated`, g.Topic, g.Phase, g.Next, now())
	if e != nil {
		return e
	}
	if session != "" {
		_, e = tx.Exec("INSERT OR IGNORE INTO learning_links VALUES(?,?,?,?)", g.Topic, session, message, task)
		if e != nil {
			return e
		}
	}
	return tx.Commit()
}

func collect[T any](rows *sql.Rows, err error, scan func(*sql.Rows, *T) error) ([]T, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []T{}
	for rows.Next() {
		var x T
		if err = scan(rows, &x); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}
func (s Store) Goals() ([]Goal, error) {
	r, e := s.DB.Query("SELECT * FROM learning_goals ORDER BY updated DESC")
	return collect(r, e, func(r *sql.Rows, g *Goal) error { return r.Scan(&g.Topic, &g.Phase, &g.Next, &g.Updated) })
}

type reader interface {
	Query(string, ...any) (*sql.Rows, error)
}

func versions(q reader, filter string, args ...any) ([]Version, error) {
	r, e := q.Query(`SELECT v.id,base,state,spec,v.created,coalesce(published,''), (SELECT json_group_array(DISTINCT topic) FROM learning_sources WHERE version=v.id) FROM learning_versions v `+filter+" ORDER BY v.id DESC", args...)
	return collect(r, e, func(r *sql.Rows, v *Version) error {
		var spec, topics string
		if e := r.Scan(&v.ID, &v.Base, &v.State, &spec, &v.Created, &v.Published, &topics); e != nil {
			return e
		}
		if e := json.Unmarshal([]byte(spec), &v.Spec); e != nil {
			return e
		}
		return json.Unmarshal([]byte(topics), &v.Topics)
	})
}
func (s Store) Versions() ([]Version, error) { return versions(s.DB, "") }
func (s Store) Sources(id int64) ([]Source, error) {
	r, e := s.DB.Query("SELECT topic,body,created FROM learning_sources WHERE version=?", id)
	return collect(r, e, func(r *sql.Rows, x *Source) error { return r.Scan(&x.Topic, &x.Body, &x.Created) })
}
func (s Store) Propose(topic, body string, spec Spec, base int64) (int64, error) {
	if topic == "" || strings.TrimSpace(body) == "" {
		return 0, errors.New("缺少来源")
	}
	if e := spec.Validate(); e != nil {
		return 0, e
	}
	if spec.Scope != "*" && spec.Scope != topic {
		return 0, errors.New("范围必须是来源主题或 *")
	}
	b, _ := json.Marshal(spec)
	tx, e := s.DB.Begin()
	if e != nil {
		return 0, e
	}
	defer tx.Rollback()
	var id int64
	e = tx.QueryRow("SELECT id FROM learning_versions WHERE spec=? AND (state='live' OR (state='pending' AND base=?)) ORDER BY state LIMIT 1", string(b), base).Scan(&id)
	if errors.Is(e, sql.ErrNoRows) {
		res, err := tx.Exec("INSERT INTO learning_versions(name,base,state,spec,created) VALUES(?,?,'pending',?,?)", spec.Name, base, string(b), now())
		if err != nil {
			return 0, err
		}
		id, e = res.LastInsertId()
	}
	if e != nil {
		return 0, e
	}
	if _, e = tx.Exec("INSERT OR IGNORE INTO learning_sources VALUES(?,?,?,?)", id, topic, body, now()); e != nil {
		return 0, e
	}
	return id, tx.Commit()
}
func (s Store) Review(id int64, action string) error {
	tx, e := s.DB.Begin()
	if e != nil {
		return e
	}
	defer tx.Rollback()
	vv, e := versions(tx, "WHERE id=?", id)
	if e != nil {
		return e
	}
	if len(vv) != 1 {
		return errors.New("版本不存在")
	}
	v := vv[0]
	switch action {
	case "reject", "retire":
		expected, to := "pending", "rejected"
		if action == "retire" {
			expected, to = "live", "retired"
		}
		if v.State != expected {
			return errors.New("版本状态已变化")
		}
		_, e = tx.Exec("UPDATE learning_versions SET state=? WHERE id=?", to, id)
	case "publish", "rollback":
		if action == "publish" && v.State != "pending" || action == "rollback" && v.State != "retired" {
			return errors.New("请刷新版本")
		}
		history, err := versions(tx, "WHERE name=? AND published IS NOT NULL", v.Spec.Name)
		if err != nil {
			return err
		}
		var current int64
		for _, old := range history {
			if old.State == "live" {
				current = old.ID
			}
			if action == "publish" {
				if err = v.Spec.Replay(old.Spec.Cases); err != nil {
					return fmt.Errorf("历史版本 #%d 回放失败: %w", old.ID, err)
				}
			}
		}
		if action == "publish" && current != v.Base {
			return errors.New("基线变化，请合并现行版本后重新提案")
		}
		samples, err := samplesFor(tx, v.Spec.Name)
		if err != nil {
			return err
		}
		for _, sample := range samples {
			if err = v.Spec.Replay([]Case{sample.Case}); err != nil {
				return fmt.Errorf("独立案例 #%d 未通过: %w", sample.ID, err)
			}
		}
		if e = v.Spec.Validate(); e != nil {
			return e
		}
		if _, e = tx.Exec("UPDATE learning_versions SET state='retired' WHERE id=?", current); e != nil {
			return e
		}
		_, e = tx.Exec("UPDATE learning_versions SET state='live',published=? WHERE id=?", now(), id)
	default:
		return errors.New("未知审核操作")
	}
	if e != nil {
		return e
	}
	if _, e = tx.Exec("INSERT INTO learning_events(version,kind,created) VALUES(?,?,?)", id, action, now()); e != nil {
		return e
	}
	return tx.Commit()
}
func (s Store) Log(id int64, kind, task, detail string) error {
	res, e := s.DB.Exec("INSERT INTO learning_events(version,kind,task,detail,created) SELECT id,?,?,?,? FROM learning_versions WHERE id=?", kind, task, detail, now(), id)
	if e == nil {
		if n, _ := res.RowsAffected(); n == 0 {
			return errors.New("版本不存在")
		}
	}
	return e
}
func (s Store) Events() ([]Event, error) {
	r, e := s.DB.Query("SELECT version,kind,coalesce(task,''),coalesce(detail,''),created FROM learning_events ORDER BY id DESC LIMIT 300")
	return collect(r, e, func(r *sql.Rows, x *Event) error { return r.Scan(&x.Version, &x.Kind, &x.Task, &x.Detail, &x.Created) })
}
