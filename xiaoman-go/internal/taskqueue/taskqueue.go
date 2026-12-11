// Package taskqueue 异步任务队列（对应 app/task_queue.py）：
// 发起即返回 task_id，后台 worker 执行，结果落 DB，可选回调。
//
//   - 状态机：pending → running → done / failed / cancelled；失败可重试（retrying）
//   - 任务与结果完整落 SQLite（tasks 表），服务重启时未完成任务自动恢复/标记
//   - 钩子：完成/失败时打终端日志（task_id、耗时、状态）；配置了回调 URL 则 POST 结果
package taskqueue

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/cloudwego/eino/compose"

	"xiaoman/internal/breaker"
	"xiaoman/internal/cliagent"
	"xiaoman/internal/config"
	"xiaoman/internal/db"
)

// EmitFunc 任务执行过程中的进度事件（对应 task_queue._execute 的 emit）。
type EmitFunc func(event string, payload map[string]any)

// ExecuteFunc 任务执行器（pipeline.handle_user_message 的对应物，main 注入避免循环依赖）。
// 返回 (用户消息 id, 回执消息 id, err)。
type ExecuteFunc func(ctx context.Context, sessionID, content, taskID, channel string,
	attachmentTokens []string, emit EmitFunc) (int64, int64, error)

// Queue 任务队列。
type Queue struct {
	cfg      *config.Config
	database *db.DB
	engine   *cliagent.Engine
	executor ExecuteFunc

	queue   chan string
	wg      sync.WaitGroup
	mu      sync.Mutex
	running map[string]context.CancelFunc // task_id -> cancel
	timers  map[string]*time.Timer        // task_id -> retry timer
	client  *http.Client
	started bool
}

// New 构造队列（executor 可后置 SetExecutor）。
func New(cfg *config.Config, database *db.DB, engine *cliagent.Engine) *Queue {
	return &Queue{
		cfg:      cfg,
		database: database,
		engine:   engine,
		queue:    make(chan string, 4096),
		running:  map[string]context.CancelFunc{},
		timers:   map[string]*time.Timer{},
		client:   &http.Client{Timeout: 10 * time.Second},
	}
}

// SetExecutor 注入任务执行器（pipeline 就绪后调用）。
func (q *Queue) SetExecutor(fn ExecuteFunc) {
	q.mu.Lock()
	q.executor = fn
	q.mu.Unlock()
}

func logf(format string, args ...any) {
	log.Printf("[task-queue] "+format, args...)
}

// CreateTask 创建任务并立即入队（同步落库）。返回任务快照。
func (q *Queue) CreateTask(sessionID, content, callbackURL string,
	attachmentTokens []string, channel string) (db.Task, error) {
	maxAttempts := q.cfg.TaskMaxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	task, err := q.database.InsertTask(sessionID, content, maxAttempts, callbackURL, "", channel)
	if err != nil {
		return task, err
	}
	if len(attachmentTokens) > 0 {
		_ = q.database.BindAttachmentsToTask(attachmentTokens, task.ID)
	}
	q.enqueue(task.ID)
	msg := logf
	msg("任务已创建 task_id=%s session=%s attempts<=%d%s", task.ID, sessionID, maxAttempts,
		suffixIf(len(attachmentTokens) > 0, fmt.Sprintf(" attachments=%d", len(attachmentTokens))))
	return q.database.GetTask(task.ID)
}

func suffixIf(cond bool, s string) string {
	if cond {
		return s
	}
	return ""
}

func (q *Queue) enqueue(taskID string) {
	q.queue <- taskID
}

// QueueBacklog 当前排队积压数（队列未启动返回 -1）。
func (q *Queue) QueueBacklog() int {
	q.mu.Lock()
	started := q.started
	q.mu.Unlock()
	if !started {
		return -1
	}
	return len(q.queue)
}

// Start 服务启动：恢复中断任务 + 启动 worker。
func (q *Queue) Start() error {
	q.mu.Lock()
	if q.started {
		q.mu.Unlock()
		return nil
	}
	q.started = true
	q.mu.Unlock()

	rows, err := q.database.UnfinishedTasks("")
	if err != nil {
		return err
	}
	for _, row := range rows {
		taskID := row.ID
		if row.Status == "running" {
			// 上个进程中断的执行：结果未知，重新排队（attempts 已计入）
			logf("恢复中断任务 task_id=%s（原 running → pending）", taskID)
			st := "pending"
			_ = q.database.UpdateTask(taskID, db.TaskUpdate{Status: &st, ClearError: true})
		} else {
			logf("恢复排队任务 task_id=%s（原 %s）", taskID, row.Status)
		}
		q.enqueue(taskID)
	}
	workers := q.cfg.TaskWorkers
	if workers < 1 {
		workers = 1
	}
	for i := 0; i < workers; i++ {
		q.wg.Add(1)
		go q.worker(i)
	}
	logf("任务队列已启动：%d 个 worker", workers)
	return nil
}

// Stop 服务关闭：停 worker 与重试定时器，运行中的任务标记失败。
func (q *Queue) Stop() {
	q.mu.Lock()
	started := q.started
	q.started = false
	for _, cancel := range q.running {
		cancel()
	}
	taskIDs := make([]string, 0, len(q.running))
	for taskID := range q.running {
		taskIDs = append(taskIDs, taskID)
	}
	for _, t := range q.timers {
		t.Stop()
	}
	q.running = map[string]context.CancelFunc{}
	q.timers = map[string]*time.Timer{}
	q.mu.Unlock()
	if started {
		q.wg.Wait()
	}
	for _, taskID := range taskIDs {
		now := db.Now()
		st := "failed"
		errMsg := "服务关闭，任务中断"
		_ = q.database.UpdateTask(taskID, db.TaskUpdate{Status: &st, Error: &errMsg, FinishedAt: &now})
	}
}

// CancelTask 取消队列任务及其已提交的 CLI 执行（对应 task_queue.cancel_task）。
func (q *Queue) CancelTask(taskID string) (*db.Task, []int64, error) {
	row, err := q.database.GetTask(taskID)
	if err != nil {
		return nil, nil, err
	}
	if row.ID == "" {
		return nil, nil, nil
	}
	result := q.StopSessionTasks(row.SessionID, taskID)
	stoppingRuns, _ := result["stopping_runs"].([]int64)
	fresh, _ := q.database.GetTask(taskID)
	return &fresh, stoppingRuns, nil
}

// RetryTask 手动重试（管理页用）：终态任务重置为 pending 并重新入队。
func (q *Queue) RetryTask(taskID string) (*db.Task, error) {
	row, err := q.database.GetTask(taskID)
	if err != nil {
		return nil, err
	}
	if row.ID == "" {
		return nil, nil
	}
	if row.Status != "done" && row.Status != "failed" && row.Status != "cancelled" {
		return &row, nil
	}
	st := "pending"
	_ = q.database.UpdateTask(taskID, db.TaskUpdate{Status: &st, ClearError: true, ClearFinished: true})
	q.mu.Lock()
	started := q.started
	q.mu.Unlock()
	if started {
		q.enqueue(taskID)
	}
	logf("任务手动重试 task_id=%s（已重新入队）", taskID)
	fresh, _ := q.database.GetTask(taskID)
	return &fresh, nil
}

// StopSessionTasks 停止调度会话的任务、排队执行及正在运行的 CLI
// （对应 task_queue._stop_runs）。返回 {stopped_tasks, stopped_runs, stopping_runs}。
func (q *Queue) StopSessionTasks(sessionID string, taskID string) map[string]any {
	q.engine.CancelPendingDispatches(sessionID, taskID)
	var tasks []db.Task
	if taskID != "" {
		row, err := q.database.GetTask(taskID)
		if err == nil && row.ID != "" {
			tasks = []db.Task{row}
		}
	} else {
		rows, err := q.database.UnfinishedTasks(sessionID)
		if err == nil {
			tasks = rows
		}
	}
	stoppedTaskIDs := []string{}
	for _, row := range tasks {
		breaker.StopTask(row.ID)
		if q.cancelPendingTask(row) {
			stoppedTaskIDs = append(stoppedTaskIDs, row.ID)
		}
	}
	var taskMessageID *int64
	if taskID != "" && len(tasks) > 0 {
		taskMessageID = tasks[0].MessageID
	}
	stoppedRuns, stoppingRuns := []int64{}, []int64{}
	rows, err := q.database.GetRunsBySession(sessionID, "queued", "running", "stopping")
	if err == nil {
		sortRunsQueuedFirst(rows)
		// 先封住队列（queued 在前），再停止活进程；不触发该会话的其他排队项。
		for i := range rows {
			row := &rows[i]
			owner := q.engine.RunTaskID(row)
			if taskID != "" && owner != taskID &&
				(owner != "" || taskMessageID == nil || row.MessageID != *taskMessageID) {
				continue
			}
			breaker.StopTask(owner)
			if q.engine.StopRun(row, "用户停止") {
				stoppedRuns = append(stoppedRuns, row.ID)
			} else {
				stoppingRuns = append(stoppingRuns, row.ID)
			}
		}
	}
	logf("会话 %s 停止结果：任务 %v，已停止 run %v，未确认退出 run %v",
		sessionID, stoppedTaskIDs, stoppedRuns, stoppingRuns)
	return map[string]any{
		"stopped_tasks": stoppedTaskIDs,
		"stopped_runs":  stoppedRuns,
		"stopping_runs": stoppingRuns,
	}
}

func sortRunsQueuedFirst(rows []db.Run) {
	// 稳定排序：queued 在前（Python sorted(key=status != 'queued')）
	for i := 1; i < len(rows); i++ {
		for j := i; j > 0; j-- {
			a := rows[j-1].Status != "queued"
			b := rows[j].Status != "queued"
			if a && !b {
				rows[j-1], rows[j] = rows[j], rows[j-1]
			} else {
				break
			}
		}
	}
}

// cancelPendingTask 取消单个未终态任务（清重试定时器、取消执行协程）。
func (q *Queue) cancelPendingTask(row db.Task) bool {
	if row.Status == "done" || row.Status == "failed" || row.Status == "cancelled" {
		return false
	}
	taskID := row.ID
	q.mu.Lock()
	if t := q.timers[taskID]; t != nil {
		t.Stop()
		delete(q.timers, taskID)
	}
	if cancel := q.running[taskID]; cancel != nil {
		cancel()
	}
	q.mu.Unlock()
	now := db.Now()
	st := "cancelled"
	errMsg := "用户停止"
	_ = q.database.UpdateTask(taskID, db.TaskUpdate{Status: &st, Error: &errMsg, FinishedAt: &now})
	return true
}

// scheduleRetry 延迟后把 retrying 任务重新置 pending 入队。
func (q *Queue) scheduleRetry(taskID string, delay float64) {
	t := time.AfterFunc(time.Duration(delay*float64(time.Second)), func() {
		q.mu.Lock()
		delete(q.timers, taskID)
		q.mu.Unlock()
		row, err := q.database.GetTask(taskID)
		if err == nil && row.ID != "" && row.Status == "retrying" {
			st := "pending"
			_ = q.database.UpdateTask(taskID, db.TaskUpdate{Status: &st})
			q.enqueue(taskID)
			logf("任务重新入队 task_id=%s（退避 %.1fs 结束）", taskID, delay)
		}
	})
	q.mu.Lock()
	q.timers[taskID] = t
	q.mu.Unlock()
}

func (q *Queue) worker(workerID int) {
	defer q.wg.Done()
	for taskID := range q.queue {
		row, err := q.database.GetTask(taskID)
		if err != nil || row.ID == "" || row.Status != "pending" {
			continue // 已取消/已由其他路径处理
		}
		ctx, cancel := context.WithCancel(context.Background())
		q.mu.Lock()
		q.running[taskID] = cancel
		q.mu.Unlock()
		func() {
			defer func() {
				if r := recover(); r != nil {
					logf("worker-%d 执行 panic task_id=%s: %v", workerID, taskID, r)
				}
				cancel()
				q.mu.Lock()
				delete(q.running, taskID)
				q.mu.Unlock()
			}()
			q.execute(ctx, taskID, row)
		}()
	}
}

func (q *Queue) execute(ctx context.Context, taskID string, row db.Task) {
	started := time.Now()
	nowSt := "running"
	now := db.Now()
	attempts := row.Attempts + 1
	_ = q.database.UpdateTask(taskID, db.TaskUpdate{
		Status: &nowSt, Attempts: &attempts, StartedAt: &now, ClearError: true,
	})

	emit := func(event string, payload map[string]any) {
		// 队列模式下无 SSE 流；进度已由 cliagent 落 agent_runs 表，
		// 终端打印关键事件便于 observability
		switch event {
		case "message_saved":
			if id, ok := payload["message_id"].(int64); ok {
				_ = q.database.UpdateTask(taskID, db.TaskUpdate{MessageID: &id})
			}
		case "run_started", "run_finished":
			agent, _ := payload["agent"].(string)
			status, _ := payload["status"].(string)
			logf("task_id=%s %s: %s status=%s", taskID, event, agent, status)
		}
	}

	q.mu.Lock()
	executor := q.executor
	q.mu.Unlock()
	if executor == nil {
		errMsg := "任务执行器未就绪"
		logf("任务失败 task_id=%s: %s", taskID, errMsg)
		_ = q.database.UpdateTask(taskID, db.TaskUpdate{Error: &errMsg})
		return
	}
	_, replyID, err := executor(ctx, row.SessionID, row.Content, taskID,
		row.Channel, nil, emit)
	durationMs := time.Since(started).Milliseconds()
	if err != nil {
		if ctx.Err() != nil {
			// 被用户取消
			now := db.Now()
			st := "cancelled"
			errMsg := "被用户取消"
			_ = q.database.UpdateTask(taskID, db.TaskUpdate{Status: &st, DurationMs: &durationMs,
				Error: &errMsg, FinishedAt: &now})
			logf("任务取消 task_id=%s 耗时 %.1fs 状态=cancelled", taskID, float64(durationMs)/1000)
			return
		}
		errText := err.Error()
		fresh, gerr := q.database.GetTask(taskID)
		if gerr != nil || fresh.ID == "" {
			logf("任务失败 task_id=%s 耗时 %dms err=%s", taskID, durationMs, errText)
			return
		}
		attempts := fresh.Attempts
		// 达到图步数上限后整轮重跑可能重复已经完成的写操作。
		if attempts < fresh.MaxAttempts && !errors.Is(err, compose.ErrExceedMaxSteps) {
			delay := q.cfg.TaskRetryBackoffSecs * math.Pow(2, float64(attempts-1))
			st := "retrying"
			_ = q.database.UpdateTask(taskID, db.TaskUpdate{Status: &st, Error: &errText,
				DurationMs: &durationMs})
			logf("任务失败待重试 task_id=%s 第 %d/%d 次，%.1fs 后重试：%s",
				taskID, attempts, fresh.MaxAttempts, delay, errText)
			q.scheduleRetry(taskID, delay)
		} else {
			now := db.Now()
			st := "failed"
			_ = q.database.UpdateTask(taskID, db.TaskUpdate{Status: &st, Error: &errText,
				DurationMs: &durationMs, FinishedAt: &now})
			logf("任务最终失败 task_id=%s 耗时 %.1fs 状态=failed：%s",
				taskID, float64(durationMs)/1000, errText)
			q.fireCallback(taskID)
		}
		return
	}
	now = db.Now()
	st := "done"
	resultText := ""
	update := db.TaskUpdate{Status: &st, Result: &resultText, DurationMs: &durationMs, FinishedAt: &now}
	if replyID > 0 {
		update.ReplyMessageID = &replyID
		if msg, gerr := q.database.GetMessage(replyID); gerr == nil && msg != nil {
			resultText = msg.Content
		}
	}
	_ = q.database.UpdateTask(taskID, update)
	logf("任务完成 task_id=%s 耗时 %.1fs 状态=done", taskID, float64(durationMs)/1000)
	q.fireCallback(taskID)
}

// fireCallback 任务终态钩子：可选 HTTP 回调（per-task callback_url 优先，其次全局）。
func (q *Queue) fireCallback(taskID string) {
	row, err := q.database.GetTask(taskID)
	if err != nil || row.ID == "" {
		return
	}
	url := ""
	if row.CallbackURL != nil {
		url = *row.CallbackURL
	}
	if url == "" {
		url = q.cfg.AgentHubCallbackURL
	}
	if url == "" {
		return
	}
	payload := map[string]any{
		"task_id": taskID, "session_id": row.SessionID, "status": row.Status,
		"attempts": row.Attempts, "result": row.Result, "error": row.Error,
		"duration_ms": row.DurationMs, "finished_at": row.FinishedAt,
	}
	body, _ := json.Marshal(payload)
	resp, err := q.client.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		logf("回调失败（不影响任务状态） task_id=%s url=%s: %v", taskID, url, err)
		return
	}
	_ = resp.Body.Close()
	logf("回调已发送 task_id=%s url=%s http=%d", taskID, url, resp.StatusCode)
}
