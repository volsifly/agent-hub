package scheduler

import (
	"path/filepath"
	"testing"
	"time"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
)

func TestParseTrigger(t *testing.T) {
	// cron 显式前缀
	trig, err := ParseTrigger("cron:0 9 * * 1-5")
	if err != nil || trig.TriggerType != "cron" || trig.Cron != "0 9 * * 1-5" {
		t.Fatalf("cron prefix: %+v err=%v", trig, err)
	}
	// 裸 5 段
	trig, err = ParseTrigger("*/10 * * * *")
	if err != nil || trig.TriggerType != "cron" {
		t.Fatalf("bare cron: %+v err=%v", trig, err)
	}
	// interval 秒
	trig, err = ParseTrigger("interval:300")
	if err != nil || trig.TriggerType != "interval" || *trig.IntervalSeconds != 300 {
		t.Fatalf("interval 300: %+v err=%v", trig, err)
	}
	// interval 分/时
	trig, _ = ParseTrigger("interval:5m")
	if *trig.IntervalSeconds != 300 {
		t.Fatalf("interval 5m: %+v", trig)
	}
	trig, _ = ParseTrigger("interval:1h")
	if *trig.IntervalSeconds != 3600 {
		t.Fatalf("interval 1h: %+v", trig)
	}
	// 最小间隔
	if _, err := ParseTrigger("interval:5"); err == nil {
		t.Fatalf("interval below minimum should fail")
	}
	// 非法
	if _, err := ParseTrigger("每五分钟"); err == nil {
		t.Fatalf("invalid trigger should fail")
	}
	if _, err := ParseTrigger(""); err == nil {
		t.Fatalf("empty trigger should fail")
	}
	// cron 越界
	if _, err := ParseTrigger("99 * * * *"); err == nil {
		t.Fatalf("minute out of range should fail")
	}
}

func TestCronMatching(t *testing.T) {
	// 2026-11-13 是周五
	base := timeAt(2026, 11, 13, 10, 30, 0)
	if nf := NextCronTime("41 10 * * *", base); nf == nil ||
		nf.Format("2006-01-02 15:04") != "2026-11-13 10:41" {
		t.Fatalf("next minute: %v", nf)
	}
	// 周字段 0/7=周日、1=周一：下周一 9 点
	if nf := NextCronTime("0 9 * * 1", base); nf == nil ||
		nf.Format("2006-01-02 15:04") != "2026-11-16 09:00" {
		t.Fatalf("next monday: %v", nf)
	}
	// 周字段 7 视同周日：下一个周日是 2026-11-15
	if nf := NextCronTime("0 9 * * 7", base); nf == nil ||
		nf.Format("2006-01-02 15:04") != "2026-11-15 09:00" {
		t.Fatalf("sunday as 7: %v", nf)
	}
	// 步进
	if nf := NextCronTime("*/15 * * * *", base); nf == nil ||
		nf.Format("2006-01-02 15:04") != "2026-11-13 10:45" {
		t.Fatalf("step: %v", nf)
	}
	// 日字段不存在（2 月 30）
	if nf := NextCronTime("0 0 30 2 *", base); nf != nil {
		t.Fatalf("impossible date should be nil, got %v", nf)
	}
}

func TestValidateCron(t *testing.T) {
	valid := []string{"0 9 * * 1-5", "*/5 * * * *", "0 0 1 1 *", "0 9 * * mon"}
	for _, expr := range valid {
		if err := validateCron(expr); err != nil {
			t.Fatalf("%q should be valid: %v", expr, err)
		}
	}
	invalid := []string{"* * * *", "* * * * * *", "60 * * * *", "* 25 * * *", "* * 32 * *", "* * * 13 *", "* * * * 8"}
	for _, expr := range invalid {
		if err := validateCron(expr); err == nil {
			t.Fatalf("%q should be invalid", expr)
		}
	}
}

func timeAt(y, mo, d, h, mi, s int) time.Time {
	return time.Date(y, time.Month(mo), d, h, mi, s, 0, loc)
}

func TestCommandJobRunsWithoutTaskQueue(t *testing.T) {
	dir := t.TempDir()
	database, err := db.Open(filepath.Join(dir, "scheduler.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}
	s := New(&config.Config{BaseDir: dir}, database)
	job, err := s.CreateJob("fixed-command", "command", "cron:0 9 * * *", "printf 'command output'", "", 5)
	if err != nil {
		t.Fatal(err)
	}
	result := s.RunJobOnce(job.ID, false)
	if result["status"] != "ok" || result["task_id"] != nil {
		t.Fatalf("固定命令应直接执行且不创建调度任务: %v", result)
	}
	runs, err := s.ListJobRuns(job.ID, 1)
	if err != nil || len(runs) != 1 || runs[0].Stdout != "command output" {
		t.Fatalf("应记录固定命令的输出: runs=%+v err=%v", runs, err)
	}
}
