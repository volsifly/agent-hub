package learning

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

type Sample struct {
	ID           int64
	Name, Reason string
	Case         Case
}

func (s Store) AddSample(version int64, c Case, reason string) error {
	if strings.TrimSpace(c.Text) == "" || strings.TrimSpace(reason) == "" || (c.Want != "pass" && c.Want != "missing" && c.Want != "skip") {
		return errors.New("需要案例、预期和依据")
	}
	b, _ := json.Marshal(c)
	res, e := s.DB.Exec("INSERT INTO learning_samples(name,sample,reason,created) SELECT name,?,?,? FROM learning_versions WHERE id=?", string(b), reason, now(), version)
	if e == nil {
		if n, _ := res.RowsAffected(); n != 1 {
			return errors.New("版本不存在")
		}
	}
	return e
}
func samplesFor(q reader, name string) ([]Sample, error) {
	rows, e := q.Query("SELECT id,name,sample,reason FROM learning_samples WHERE name=? OR ?='' ORDER BY id DESC", name, name)
	return collect(rows, e, func(r *sql.Rows, x *Sample) error {
		var b string
		if e := r.Scan(&x.ID, &x.Name, &b, &x.Reason); e != nil {
			return e
		}
		return json.Unmarshal([]byte(b), &x.Case)
	})
}
func (s Store) Samples() ([]Sample, error) { return samplesFor(s.DB, "") }
func (s Store) RemoveSample(id int64) error {
	_, e := s.DB.Exec("DELETE FROM learning_samples WHERE id=?", id)
	return e
}
