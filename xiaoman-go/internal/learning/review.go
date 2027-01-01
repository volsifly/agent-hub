package learning

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"
)

type Count struct {
	Month, Kind string
	Total       int
}
type Window struct {
	Days, Checks, Passed, Corrections, Accepted, ReusedTasks, Published, Recurring int
}
type Report struct {
	Windows []Window
	At      string
	Counts  []Count
	Advice  []string
}

func (s Store) Report() (Report, error) {
	t := time.Now()
	result := Report{At: now(), Advice: []string{}}
	rows, e := s.DB.Query(`SELECT substr(created,1,7),kind,count(*) FROM learning_events WHERE created>=? GROUP BY 1,2 ORDER BY 1 DESC,2`, t.AddDate(0, 0, 1-t.Day()).AddDate(0, -1, 0).Format("2006-01"))
	result.Counts, e = collect(rows, e, func(r *sql.Rows, c *Count) error { return r.Scan(&c.Month, &c.Kind, &c.Total) })
	if e != nil {
		return result, e
	}
	// Count distinct tasks independently of the number of model/tool rounds.
	for _, days := range []int{7, 30} {
		w := Window{Days: days}
		since := t.AddDate(0, 0, -days).Format("2006-01-02T15:04:05")
		e = s.DB.QueryRow(`SELECT
 count(*) FILTER(WHERE kind='check'),
 count(*) FILTER(WHERE kind='check' AND detail='pass'),
 count(*) FILTER(WHERE kind='correction'),
 count(*) FILTER(WHERE kind='accepted'),
 count(DISTINCT task) FILTER(WHERE kind='check' AND task<>''),
 count(*) FILTER(WHERE kind='publish'),
 (SELECT count(*) FROM (SELECT version FROM learning_events WHERE kind='correction' AND created>=? GROUP BY version HAVING count(*)>1))
 FROM learning_events WHERE created>=?`, since, since).Scan(&w.Checks, &w.Passed, &w.Corrections, &w.Accepted, &w.ReusedTasks, &w.Published, &w.Recurring)
		if e != nil {
			return result, e
		}
		result.Windows = append(result.Windows, w)
	}
	vv, e := versions(s.DB, "WHERE state IN ('live','pending')")
	if e != nil {
		return result, e
	}
	triggers := map[string]int64{}
	for _, v := range vv {
		if v.State == "live" {
			cases, err := samplesFor(s.DB, v.Spec.Name)
			if err != nil {
				return result, err
			}
			for _, sample := range cases {
				if v.Spec.Replay([]Case{sample.Case}) != nil {
					result.Advice = append(result.Advice, fmt.Sprintf("#%d 未通过独立案例 #%d，请检查规则或停用", v.ID, sample.ID))
				}
			}
		}
		if v.State == "pending" {
			if v.Created < t.AddDate(0, 0, -7).Format("2006-01-02") {
				result.Advice = append(result.Advice, fmt.Sprintf("#%d 已等待一周，请核对来源或驳回", v.ID))
			}
			continue
		}
		for _, word := range v.Spec.When {
			key := v.Spec.Scope + "\n" + strings.ToLower(word)
			if other, ok := triggers[key]; ok {
				result.Advice = append(result.Advice, fmt.Sprintf("#%d 与 #%d 共享触发词 %s，检查冲突或合并共同步骤", v.ID, other, word))
			}
			triggers[key] = v.ID
		}
		var bad, uses int
		e = s.DB.QueryRow(`SELECT count(*) FILTER(WHERE kind='correction'),count(*) FILTER(WHERE kind='check') FROM learning_events WHERE version=? AND created>=?`, v.ID, t.AddDate(0, 0, -30).Format("2006-01-02")).Scan(&bad, &uses)
		if e != nil {
			return result, e
		}
		if bad > 0 {
			result.Advice = append(result.Advice, fmt.Sprintf("#%d 近 30 天收到 %d 次纠偏，请补反例后重构", v.ID, bad))
		}
		if uses == 0 && v.Published < t.AddDate(0, 0, -30).Format("2006-01-02") {
			result.Advice = append(result.Advice, fmt.Sprintf("#%d 近 30 天未调用，请复核适用性，保留低频安全规则", v.ID))
		}
	}
	return result, nil
}
func (s Store) Sleep() error {
	report, e := s.Report()
	if e != nil {
		return e
	}
	raw, e := json.Marshal(report)
	if e != nil {
		return e
	}
	_, e = s.DB.Exec("INSERT OR REPLACE INTO learning_reviews VALUES(?,?)", report.At[:10], string(raw))
	return e
}
func (s Store) Daily(ctx context.Context) {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		var exists int
		e := s.DB.QueryRow("SELECT count(*) FROM learning_reviews WHERE day=?", now()[:10]).Scan(&exists)
		if e == nil && exists == 0 {
			e = s.Sleep()
		}
		if e != nil {
			log.Printf("[learning] 整理失败: %v", e)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
