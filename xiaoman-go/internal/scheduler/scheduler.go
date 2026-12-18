// Package scheduler 定时任务调度器（对应 app/scheduler.py）：
// 按 cron 表达式或固定间隔触发，支持两类任务。
//
//   - command：直接执行一条 shell 命令（记录 stdout/stderr/退出码/耗时，超时强杀）；
//   - agent：把任务 payload 包装成一条"来源=scheduled"的用户消息事件，投入既有
//     任务队列（task_queue → pipeline），由调度员按正常流程判断并派发 CLI agent。
//
// 持久化：scheduled_jobs / scheduled_job_runs 两张表，服务重启后 Start() 自动把
// enabled=1 的任务重新注册。时区统一 Asia/Shanghai。
// 调度实现：内置逐分钟扫描（等价 Python 版无 APScheduler 时的降级实现，
// 精度秒级、cron 支持标准 5 段子集 */x -,），无需额外依赖。
package scheduler

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
	"xiaoman/internal/taskqueue"
)

// 常量（与 Python 版一致）。
const (
	TZName             = "Asia/Shanghai"
	MinIntervalSeconds = 10
	DefaultTimeoutSecs = 300
	MaxStdoutChars     = 10000
	MaxStderrChars     = 5000
)

func logf(format string, args ...any) {
	log.Printf("[scheduler] "+format, args...)
}

func now() string { return db.Now() }

var loc = time.FixedZone("CST", 8*3600) // Asia/Shanghai（+08:00，无夏令时）

func nowTZ() time.Time { return time.Now().In(loc) }

// ---------- 触发规则解析 ----------

var intervalRe = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*([smh]?)$`)

// ParseIntervalValue "300" / "300s" / "5m" / "1h" → 秒。
func ParseIntervalValue(raw string) (float64, error) {
	m := intervalRe.FindStringSubmatch(strings.TrimSpace(raw))
	if m == nil {
		return 0, fmt.Errorf("interval 数值不合法：%q（示例：300 / 300s / 5m / 1h）", raw)
	}
	v, _ := strconv.ParseFloat(m[1], 64)
	switch strings.ToLower(m[2]) {
	case "m":
		return v * 60, nil
	case "h":
		return v * 3600, nil
	default:
		return v, nil
	}
}

// Trigger 解析后的触发规则。
type Trigger struct {
	TriggerType     string // cron | interval
	Cron            string
	IntervalSeconds *int64
	Describe        string
}

// ParseTrigger 解析触发规则字符串（三种写法，对应 scheduler.parse_trigger）。
func ParseTrigger(trigger string) (*Trigger, error) {
	raw := strings.TrimSpace(trigger)
	if raw == "" {
		return nil, fmt.Errorf("trigger 不能为空")
	}
	low := strings.ToLower(raw)
	if strings.HasPrefix(low, "cron:") {
		expr := strings.TrimSpace(raw[5:])
		if err := validateCron(expr); err != nil {
			return nil, err
		}
		return &Trigger{TriggerType: "cron", Cron: expr, Describe: "cron " + expr}, nil
	}
	if strings.HasPrefix(low, "interval:") {
		seconds, err := ParseIntervalValue(raw[9:])
		if err != nil {
			return nil, err
		}
		if seconds < MinIntervalSeconds {
			return nil, fmt.Errorf("interval 间隔不能小于 %d 秒（当前 %gs）", MinIntervalSeconds, seconds)
		}
		s := int64(seconds)
		return &Trigger{TriggerType: "interval", IntervalSeconds: &s,
			Describe: fmt.Sprintf("每 %d 秒", s)}, nil
	}
	if len(strings.Fields(raw)) == 5 {
		if err := validateCron(raw); err != nil {
			return nil, err
		}
		return &Trigger{TriggerType: "cron", Cron: raw, Describe: "cron " + raw}, nil
	}
	return nil, fmt.Errorf("trigger 不合法：用 cron 表达式（如 \"0 9 * * 1-5\"）或固定间隔（如 \"interval:300\"）")
}

var cronRanges = [][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}

// validateCron cron 合法性校验：5 段、每段在取值范围内（*/x 与区间都支持）。
func validateCron(expr string) error {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return fmt.Errorf("cron 表达式必须是 5 段（分 时 日 月 周）：%q", expr)
	}
	for i, field := range fields {
		lo, hi := cronRanges[i][0], cronRanges[i][1]
		if i == 4 {
			field = translateDowName(field)
		}
		for _, part := range strings.Split(field, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				return fmt.Errorf("cron 字段不合法：%q", field)
			}
			base := strings.TrimLeft(part, "*/")
			if base == "" {
				base = "*"
			}
			endpoints := []string{base}
			if strings.Contains(base, "-") {
				endpoints = strings.SplitN(base, "-", 2)
			}
			for _, e := range endpoints {
				if e != "*" && e != "" {
					if n, err := strconv.Atoi(e); err != nil || n < lo || n > hi {
						return fmt.Errorf("cron 字段不合法：%q（应在 %d-%d）", field, lo, hi)
					}
				}
			}
		}
	}
	return nil
}

// cronFieldMatches 判断 cron 单段（含 * , - / 步进）是否命中 value；周字段 7 视同 0。
func cronFieldMatches(part string, value, lo, hi int, wrap7 bool) bool {
	if wrap7 && value == 0 {
		for _, p := range strings.Split(part, ",") {
			if cronPartHit(p, 7, 0, 7) {
				return true
			}
		}
	}
	for _, p := range strings.Split(part, ",") {
		if cronPartHit(p, value, lo, hi) {
			return true
		}
	}
	return false
}

// cronDowNames 周字段英文名 → 数字（mon=1 … sun=0/7）。
var cronDowNames = map[string]int{
	"mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6, "sun": 0,
	"monday": 1, "tuesday": 2, "wednesday": 3, "thursday": 4,
	"friday": 5, "saturday": 6, "sunday": 0,
}

// translateDowName 周字段 token 中的英文名转数字（"mon-fri" → "1-5"，"sun" → "0"）。
func translateDowName(p string) string {
	lower := strings.ToLower(p)
	for name, num := range cronDowNames {
		if lower == name {
			return strconv.Itoa(num)
		}
	}
	// 处理 "mon-fri" / "mon,Wed" 等复合形态
	out := lower
	for name, num := range cronDowNames {
		out = strings.ReplaceAll(out, name, strconv.Itoa(num))
	}
	return out
}

func cronPartHit(p string, value, lo, hi int) bool {
	step := 1
	if strings.Contains(p, "/") {
		parts := strings.SplitN(p, "/", 2)
		p = parts[0]
		s, err := strconv.Atoi(parts[1])
		if err != nil || s < 1 {
			return false
		}
		step = s
	}
	start, end := lo, hi
	p = translateDowName(p)
	switch {
	case p == "*" || p == "":
	case strings.Contains(p, "-"):
		ab := strings.SplitN(p, "-", 2)
		a, err1 := strconv.Atoi(ab[0])
		b, err2 := strconv.Atoi(ab[1])
		if err1 != nil || err2 != nil {
			return false
		}
		start, end = a, b
	default:
		n, err := strconv.Atoi(p)
		if err != nil {
			return false
		}
		start = n
		end = n
		if step > 1 {
			end = hi
		}
	}
	if start < lo || end > hi || start > end {
		return false
	}
	return start <= value && value <= end && (value-start)%step == 0
}

// NextCronTime 降级 cron：逐分钟向前扫描（最多 366 天），返回下一个命中时刻。
func NextCronTime(expr string, now time.Time) *time.Time {
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return nil
	}
	minuteF, hourF, domF, monF, dowF := fields[0], fields[1], fields[2], fields[3], fields[4]
	cand := now.In(loc).Truncate(time.Minute).Add(time.Minute)
	limit := cand.Add(366 * 24 * time.Hour)
	for cand.Before(limit) {
		dow := int(cand.Weekday()) // 0=周日
		stdDow := dow              // 标准 cron：0/7=周日
		if cronFieldMatches(monF, int(cand.Month()), 1, 12, false) &&
			cronFieldMatches(domF, cand.Day(), 1, 31, false) &&
			cronFieldMatches(dowF, stdDow, 0, 6, true) &&
			cronFieldMatches(hourF, cand.Hour(), 0, 23, false) &&
			cronFieldMatches(minuteF, cand.Minute(), 0, 59, false) {
			t := cand
			return &t
		}
		cand = cand.Add(time.Minute)
	}
	return nil
}

// NextFireText 计算下次触发时间（本地 ISO 字符串，展示与落库用）。
// 带 +08:00 偏移，与 Python 版 APScheduler 的 isoformat(timespec="seconds") 一致。
func NextFireText(triggerType, cron string, intervalSeconds *int64) string {
	const layout = "2006-01-02T15:04:05-07:00"
	now := nowTZ()
	if triggerType == "interval" {
		sec := int64(60)
		if intervalSeconds != nil {
			sec = *intervalSeconds
		}
		return now.Add(time.Duration(sec) * time.Second).Format(layout)
	}
	if nf := NextCronTime(cron, now); nf != nil {
		return nf.Format(layout)
	}
	return ""
}

// ---------- Scheduler 实例 ----------

// Scheduler 调度器。
type Scheduler struct {
	cfg      *config.Config
	database *db.DB
	queue    *taskqueue.Queue // agent 类任务注入调度员事件队列用

	mu              sync.Mutex
	nextAt          map[int64]time.Time
	running         map[int64]bool
	lastScheduleRun map[int64]time.Time
	cancel          context.CancelFunc
	done            chan struct{}
	wg              sync.WaitGroup
	loaded          bool
}

// New 构造调度器（queue 可后置 SetQueue）。
func New(cfg *config.Config, database *db.DB) *Scheduler {
	return &Scheduler{
		cfg:             cfg,
		database:        database,
		nextAt:          map[int64]time.Time{},
		running:         map[int64]bool{},
		lastScheduleRun: map[int64]time.Time{},
		done:            make(chan struct{}),
	}
}

// SetQueue 注入任务队列（agent 类任务）。
func (s *Scheduler) SetQueue(q *taskqueue.Queue) {
	s.mu.Lock()
	s.queue = q
	s.mu.Unlock()
}

// ---------- CRUD ----------

// CreateJob 创建定时任务并注册进运行中的调度器。返回任务行。
func (s *Scheduler) CreateJob(name, kind, trigger, payload, sessionKey string,
	timeoutSeconds int) (*db.ScheduledJob, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("name 不能为空")
	}
	if kind != "command" && kind != "agent" {
		return nil, fmt.Errorf("kind 必须是 command 或 agent（当前：%q）", kind)
	}
	if strings.TrimSpace(payload) == "" {
		return nil, fmt.Errorf("payload 不能为空（command=shell 命令；agent=给调度员的 prompt）")
	}
	trig, err := ParseTrigger(trigger)
	if err != nil {
		return nil, err
	}
	if timeoutSeconds == 0 {
		timeoutSeconds = DefaultTimeoutSecs
	}
	if timeoutSeconds < 1 {
		return nil, fmt.Errorf("timeout_seconds 必须为正整数")
	}
	var interval *int64
	var intervalArg any
	if trig.IntervalSeconds != nil {
		interval = trig.IntervalSeconds
		intervalArg = *trig.IntervalSeconds
	}
	jobID, err := s.database.InsertScheduledJob(name, kind, trig.TriggerType, trig.Cron,
		interval, strings.TrimSpace(payload), strings.TrimSpace(sessionKey),
		timeoutSeconds, NextFireText(trig.TriggerType, trig.Cron, trig.IntervalSeconds))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, fmt.Errorf("任务名「%s」已存在，请换一个名字或用 schedule_update 修改", name)
		}
		return nil, err
	}
	row, _ := s.database.GetJob(jobID)
	s.register(row)
	logf("任务已创建 id=%d name=%s kind=%s %s", jobID, name, kind, trig.Describe)
	_ = intervalArg
	return row, nil
}

// UpdateJob 按字段更新任务行；触发规则变了会重算 next_run_at 并重注册。
// 空串字段视为"不修改"。updates 的 key ∈ {name,kind,trigger,payload,session_key,timeout_seconds,enabled}。
func (s *Scheduler) UpdateJob(jobID int64, updates map[string]any) (*db.ScheduledJob, error) {
	return s.updateJob(jobID, updates, false)
}

// UpdateAgentJob allows dispatcher tools to edit periodic agent jobs only.
func (s *Scheduler) UpdateAgentJob(jobID int64, updates map[string]any) (*db.ScheduledJob, error) {
	return s.updateJob(jobID, updates, true)
}

func (s *Scheduler) updateJob(jobID int64, updates map[string]any, agentOnly bool) (*db.ScheduledJob, error) {
	row, err := s.database.GetJob(jobID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, fmt.Errorf("定时任务 %d 不存在", jobID)
	}
	if agentOnly && row.Kind != "agent" {
		return nil, fmt.Errorf("固定命令排程由管理端配置，只能在此暂停")
	}
	sets := []string{}
	args := []any{}
	newName := row.Name
	for key, val := range updates {
		switch key {
		case "enabled":
			enabled := truthy(val)
			e := 0
			if enabled {
				e = 1
			}
			sets = append(sets, "enabled = ?")
			args = append(args, e)
		case "name", "kind", "payload", "session_key":
			sval, _ := val.(string)
			sval = strings.TrimSpace(sval)
			if sval == "" {
				continue
			}
			if key == "kind" && sval != "agent" && (agentOnly || sval != "command") {
				return nil, fmt.Errorf("kind 必须是 command 或 agent")
			}
			col := map[string]string{"name": "name", "kind": "kind",
				"payload": "payload", "session_key": "session_key"}[key]
			sets = append(sets, col+" = ?")
			args = append(args, sval)
			if key == "name" {
				newName = sval
			}
		case "trigger":
			sval, _ := val.(string)
			sval = strings.TrimSpace(sval)
			if sval == "" {
				continue
			}
			trig, err := ParseTrigger(sval)
			if err != nil {
				return nil, err
			}
			sets = append(sets, "trigger_type = ?", "cron = ?", "interval_seconds = ?")
			args = append(args, trig.TriggerType, trig.Cron, trig.IntervalSeconds)
		case "timeout_seconds":
			switch v := val.(type) {
			case int:
				if v < 1 {
					return nil, fmt.Errorf("timeout_seconds 必须为正整数")
				}
				sets = append(sets, "timeout_seconds = ?")
				args = append(args, v)
			case string:
				n, err := strconv.Atoi(strings.TrimSpace(v))
				if err != nil || n < 1 {
					return nil, fmt.Errorf("timeout_seconds 必须为正整数")
				}
				sets = append(sets, "timeout_seconds = ?")
				args = append(args, n)
			}
		default:
			return nil, fmt.Errorf("不支持更新的字段: %v（可选：[enabled kind name payload session_key timeout_seconds trigger]）", key)
		}
	}
	if len(sets) == 0 {
		return row, nil // 没有有效字段，原样返回
	}
	fresh := *row
	for i, col := range sets {
		_ = col
		_ = args[i]
	}
	// 重算 next_run_at：把已更新的字段套用到行副本上
	for i, col := range sets {
		switch col {
		case "enabled = ?":
			if v, ok := args[i].(int); ok {
				fresh.Enabled = v == 1
			}
		case "trigger_type = ?":
			if v, ok := args[i].(string); ok {
				fresh.TriggerType = v
			}
		case "cron = ?":
			if v, ok := args[i].(string); ok {
				fresh.Cron = v
			}
		case "interval_seconds = ?":
			if v, ok := args[i].(*int64); ok {
				fresh.IntervalSeconds = v
			}
		}
	}
	if fresh.Enabled {
		sets = append(sets, "next_run_at = ?")
		args = append(args, nullIfEmpty(NextFireText(fresh.TriggerType, fresh.Cron, fresh.IntervalSeconds)))
	} else {
		sets = append(sets, "next_run_at = NULL")
	}
	write := s.database.UpdateJobFields
	if agentOnly {
		write = s.database.UpdateAgentJobFields
	}
	if err := write(jobID, sets, args); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, fmt.Errorf("任务名「%s」已存在", newName)
		}
		return nil, err
	}
	row, _ = s.database.GetJob(jobID)
	if row.Enabled {
		s.register(row)
	} else {
		s.unregister(jobID)
	}
	logf("任务已更新 id=%d", jobID)
	return row, nil
}

func truthy(v any) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		s := strings.ToLower(strings.TrimSpace(t))
		return s == "1" || s == "true" || s == "yes" || s == "on" || s == "启用"
	case float64:
		return t != 0
	}
	return false
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nilIfEmptyStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// DeleteJob 删除任务（连同执行历史）。
func (s *Scheduler) DeleteJob(jobID int64) (bool, error) {
	row, err := s.database.GetJob(jobID)
	if err != nil || row == nil {
		return false, err
	}
	if err := s.database.DeleteJob(jobID); err != nil {
		return false, err
	}
	s.unregister(jobID)
	logf("任务已删除 id=%d name=%s（含执行历史）", jobID, row.Name)
	return true, nil
}

// RunJobOnce 执行一次定时任务（调度触发与 schedule_run_now 手动触发共用）。
func (s *Scheduler) RunJobOnce(jobID int64, manual bool) map[string]any {
	s.mu.Lock()
	if s.running[jobID] {
		s.mu.Unlock()
		logf("任务 id=%d 仍在执行中，跳过本次重复触发（manual=%v）", jobID, manual)
		return map[string]any{"ok": false, "status": "skipped", "error": fmt.Sprintf("定时任务 %d 正在执行中，已跳过重复触发", jobID)}
	}
	if !manual {
		if last, ok := s.lastScheduleRun[jobID]; ok && time.Since(last) < 2*time.Minute {
			s.mu.Unlock()
			logf("任务 id=%d 2 分钟内已自动触发过，跳过防抖重复触发", jobID)
			return map[string]any{"ok": false, "status": "skipped", "error": fmt.Sprintf("定时任务 %d 2 分钟内已触发过，跳过重复执行", jobID)}
		}
		s.lastScheduleRun[jobID] = time.Now()
	}
	s.running[jobID] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.running, jobID)
		s.mu.Unlock()
	}()

	row, err := s.database.GetJob(jobID)
	if err != nil || row == nil {
		return map[string]any{"ok": false, "error": fmt.Sprintf("定时任务 %d 不存在", jobID)}
	}
	if !manual && !row.Enabled {
		return map[string]any{"ok": false, "error": fmt.Sprintf("任务「%s」已禁用，跳过本次触发", row.Name)}
	}
	triggerKind := "schedule"
	if manual {
		triggerKind = "manual"
	}
	runID, err := s.database.InsertJobRun(jobID, triggerKind)
	if err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	logf("触发任务 id=%d name=%s kind=%s trigger=%s run=%d", jobID, row.Name, row.Kind, triggerKind, runID)
	result := s.execJob(row)
	finishErr := s.database.FinishJobRun(runID, result.Status, result.ExitCode,
		truncateStr(result.Stdout, MaxStdoutChars), truncateStr(result.Stderr, MaxStderrChars),
		result.DurationMs, nilIfEmptyStr(result.Error))
	if finishErr != nil {
		logf("执行记录收尾失败（忽略）: %v", finishErr)
	}
	s.touchJobAfterRun(jobID, result.Status)
	logf("任务执行结束 id=%d run=%d status=%s 耗时 %dms", jobID, runID, result.Status, result.DurationMs)
	ok := result.Status == "ok" || result.Status == "dispatched"
	out := map[string]any{
		"ok": ok, "run_id": runID, "status": result.Status,
		"exit_code": result.ExitCode, "duration_ms": result.DurationMs,
	}
	if result.Error != "" {
		out["error"] = result.Error
	}
	if result.TaskID != "" {
		out["task_id"] = result.TaskID
	}
	return out
}

type jobResult struct {
	Status     string
	ExitCode   *int64
	Stdout     string
	Stderr     string
	DurationMs int64
	Error      string
	TaskID     string
}

// execJob 执行 command / agent 类任务。
func (s *Scheduler) execJob(row *db.ScheduledJob) jobResult {
	started := time.Now()
	if row.Kind == "command" {
		timeout := row.TimeoutSeconds
		if timeout <= 0 {
			timeout = DefaultTimeoutSecs
		}
		cmd := exec.Command("/bin/bash", "-c", row.Payload)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		cmd.Dir = s.cfg.BaseDir
		var outBuf, errBuf strings.Builder
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		if err := cmd.Start(); err != nil {
			return jobResult{Status: "failed", Stdout: "", Stderr: err.Error(),
				DurationMs: time.Since(started).Milliseconds(), Error: err.Error()}
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case err := <-done:
			durationMs := time.Since(started).Milliseconds()
			status := "failed"
			if err == nil {
				status = "ok"
			}
			var exitCode *int64
			if err == nil {
				c := int64(0)
				exitCode = &c
			} else if ee, ok := err.(*exec.ExitError); ok {
				c := int64(ee.ExitCode())
				exitCode = &c
			}
			return jobResult{Status: status, ExitCode: exitCode,
				Stdout: outBuf.String(), Stderr: errBuf.String(),
				DurationMs: durationMs}
		case <-time.After(time.Duration(timeout) * time.Second):
			// 超时强杀整个进程组
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
			errMsg := fmt.Sprintf("执行超时（>%ds），进程已被终止", timeout)
			return jobResult{Status: "timeout", Stdout: "", Stderr: "",
				DurationMs: time.Since(started).Milliseconds(), Error: errMsg}
		}
	}
	// agent 类：把 payload 作为一条"来源=scheduled"的用户消息投入任务队列
	s.mu.Lock()
	q := s.queue
	s.mu.Unlock()
	content := fmt.Sprintf("[定时任务「%s」触发 | 来源: scheduled | job_id=%d]\n%s",
		row.Name, row.ID, row.Payload)
	if strings.TrimSpace(row.SessionKey) != "" {
		content += fmt.Sprintf("\n[session_key:%s]", strings.TrimSpace(row.SessionKey))
	}
	if q == nil {
		return jobResult{Status: "failed", DurationMs: time.Since(started).Milliseconds(),
			Error: "任务队列未就绪"}
	}
	task, err := q.CreateTask(s.cfg.SharedSessionID, content, "", nil, "scheduled")
	if err != nil {
		return jobResult{Status: "failed", DurationMs: time.Since(started).Milliseconds(),
			Error: err.Error()}
	}
	return jobResult{Status: "dispatched", DurationMs: time.Since(started).Milliseconds(),
		Stdout: fmt.Sprintf("已注入调度员事件队列（task_id=%s），由调度员按正常流程判断并派发 CLI agent，"+
			"结果见任务完成钩子与 agent_runs 台账。", task.ID), TaskID: task.ID}
}

func truncateStr(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// touchJobAfterRun 执行收尾：刷新 last_run_at / last_status / next_run_at。
func (s *Scheduler) touchJobAfterRun(jobID int64, status string) {
	row, err := s.database.GetJob(jobID)
	if err != nil || row == nil {
		return
	}
	var nextAt any
	if row.Enabled {
		nextAt = nullIfEmpty(NextFireText(row.TriggerType, row.Cron, row.IntervalSeconds))
	}
	_ = s.database.UpdateJobFields(jobID,
		[]string{"last_run_at = ?", "last_status = ?", "next_run_at = ?"},
		[]any{now(), status, nextAt})
}

// ListJobRuns 某任务的执行历史（新→旧，最多 50 条）。
func (s *Scheduler) ListJobRuns(jobID int64, limit int) ([]db.ScheduledJobRun, error) {
	if limit < 1 {
		limit = 1
	}
	if limit > 50 {
		limit = 50
	}
	return s.database.ListJobRuns(jobID, limit)
}

// ---------- 调度循环 ----------

// register 把一条 scheduled_jobs 行注册进运行中的调度器（未启动时只落库）。
func (s *Scheduler) register(row *db.ScheduledJob) {
	if row == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		return
	}
	delete(s.nextAt, row.ID) // 下轮循环重算
}

func (s *Scheduler) unregister(jobID int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.nextAt, jobID)
}

// Running 调度器是否在跑。
func (s *Scheduler) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loaded
}

// BackendName 调度后端名（对齐 Python scheduler.backend_name）。
func BackendName() string { return "builtin-fallback" }

// Start 服务启动：初始化调度器并加载全部 enabled=1 的任务（重启自动恢复）。
func (s *Scheduler) Start() error {
	jobs, err := s.database.ListJobs(true)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	if s.cancel != nil {
		s.mu.Unlock()
		cancel()
		return nil
	}
	s.cancel = cancel
	s.loaded = true
	s.mu.Unlock()
	s.wg.Add(1)
	go s.loop(ctx)
	logf("定时任务调度器已启动（内置降级实现/%s）：加载 %d 个启用任务", TZName, len(jobs))
	return nil
}

// Stop 服务关闭。
func (s *Scheduler) Stop() {
	s.mu.Lock()
	cancel := s.cancel
	s.loaded = false
	s.mu.Unlock()
	if cancel != nil {
		cancel()
		s.wg.Wait()
		s.mu.Lock()
		s.cancel = nil
		s.nextAt = map[int64]time.Time{}
		s.mu.Unlock()
	}
	logf("定时任务调度器已停止")
}

// loop 每秒检查一遍所有注册任务该不该触发（精度 1s）。
func (s *Scheduler) loop(ctx context.Context) {
	defer s.wg.Done()
	nextAt := map[int64]time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.done:
			return
		default:
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					logf("降级调度循环异常（忽略）: %v", r)
				}
			}()
			nowT := nowTZ()
			jobs, err := s.database.ListJobs(true)
			if err != nil {
				return
			}
			for _, row := range jobs {
				due, ok := nextAt[row.ID]
				if !ok {
					if row.TriggerType == "interval" && row.IntervalSeconds != nil {
						nextAt[row.ID] = nowT.Add(time.Duration(*row.IntervalSeconds) * time.Second)
					} else {
						if nf := NextCronTime(row.Cron, nowT); nf != nil {
							nextAt[row.ID] = *nf
						} else {
							nextAt[row.ID] = nowT.Add(366 * 24 * time.Hour)
						}
					}
					continue
				}
				if nowT.After(due) || nowT.Equal(due) {
					go s.RunJobOnce(row.ID, false)
					if row.TriggerType == "interval" && row.IntervalSeconds != nil {
						nextAt[row.ID] = nowT.Add(time.Duration(*row.IntervalSeconds) * time.Second)
					} else {
						if nf := NextCronTime(row.Cron, nowT); nf != nil {
							nextAt[row.ID] = *nf
						} else {
							nextAt[row.ID] = nowT.Add(366 * 24 * time.Hour)
						}
					}
				}
			}
		}()
		select {
		case <-ctx.Done():
			return
		case <-s.done:
			return
		case <-time.After(1 * time.Second):
		}
	}
}

var _ = os.Getpid
