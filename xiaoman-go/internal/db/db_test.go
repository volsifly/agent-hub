// Package db 单元测试：tasks / runs / sessions / jobs / workspaces CRUD。
package db

import (
	"path/filepath"
	"testing"
)

func openTestDB(t *testing.T) *DB {
	t.Helper()
	database, err := Open(filepath.Join(t.TempDir(), "test.sqlite3"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatalf("schema: %v", err)
	}
	return database
}

func TestTaskStateMachine(t *testing.T) {
	database := openTestDB(t)
	task, err := database.InsertTask("default", "测试任务", 3, "http://cb", "", "web")
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	if task.ID == "" || task.Status != "pending" || task.MaxAttempts != 3 || task.Channel != "web" {
		t.Fatalf("unexpected task: %+v", task)
	}
	// pending → running（attempts+1）
	attempts := task.Attempts + 1
	if err := database.UpdateTask(task.ID, TaskUpdate{Status: strPtr("running"),
		Attempts: &attempts}); err != nil {
		t.Fatalf("update running: %v", err)
	}
	got, _ := database.GetTask(task.ID)
	if got.Status != "running" || got.Attempts != 1 {
		t.Fatalf("running state wrong: %+v", got)
	}
	// running → retrying → pending → done
	if err := database.UpdateTask(task.ID, TaskUpdate{Status: strPtr("retrying")}); err != nil {
		t.Fatalf("retrying: %v", err)
	}
	unfinished, _ := database.UnfinishedTasks("")
	if len(unfinished) != 1 {
		t.Fatalf("unfinished should contain retrying task, got %d", len(unfinished))
	}
	st := "pending"
	_ = database.UpdateTask(task.ID, TaskUpdate{Status: &st, ClearError: true})
	st = "done"
	_ = database.UpdateTask(task.ID, TaskUpdate{Status: &st})
	got, _ = database.GetTask(task.ID)
	if got.Status != "done" {
		t.Fatalf("expected done, got %s", got.Status)
	}
}

func strPtr(s string) *string { return &s }

func TestRunQueueAndFinish(t *testing.T) {
	database := openTestDB(t)
	runID, err := database.InsertRun("default", 0, "mock", "任务", "<task>x</task>",
		"mock --run", "/tmp/w", nil, false, "running", "conversation:default")
	if err != nil {
		t.Fatalf("insert run: %v", err)
	}
	run, _ := database.GetRun(runID)
	if run == nil || run.Status != "running" {
		t.Fatalf("run missing")
	}
	if RunQueueKey(run) != "conversation:default" {
		t.Fatalf("queue key wrong: %s", RunQueueKey(run))
	}
	// queued run 认领：running 占用时 NOT EXISTS 条件拒绝（串行排队语义）
	qID, _ := database.InsertRun("default", 0, "mock", "排队任务", "p", "c", "/tmp/w",
		nil, false, "queued", "conversation:default")
	ok, err := database.ClaimQueuedRun(qID, "conversation:default")
	if err != nil || ok {
		t.Fatalf("claim should be blocked by running run: ok=%v err=%v", ok, err)
	}
	// 收尾幂等：第二次 finish 失败
	errMsg := "CLI 以退出码 0 结束"
	changed, err := database.FinishRun(runID, "done", int64Ptr(0), &errMsg, 100, "输出")
	if err != nil || !changed {
		t.Fatalf("finish: changed=%v err=%v", changed, err)
	}
	changed2, _ := database.FinishRun(runID, "failed", nil, &errMsg, 0, "")
	if changed2 {
		t.Fatalf("finish should be idempotent")
	}
	// running 收尾后排队 run 可认领
	ok, err = database.ClaimQueuedRun(qID, "conversation:default")
	if err != nil || !ok {
		t.Fatalf("claim after finish should succeed: ok=%v err=%v", ok, err)
	}
}

func int64Ptr(v int64) *int64 { return &v }

func TestAgentSessionUpsert(t *testing.T) {
	database := openTestDB(t)
	cliSession := "11111111-2222-3333-4444-555555555555"
	id, err := database.UpsertAgentSession("codex", "codex|/tmp/w|abc",
		&cliSession, "/tmp/w", "任务主题", nil, nil)
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	row, _ := database.GetAgentSession(id)
	if row == nil || row.Status != "active" || row.ResumeCount != 0 {
		t.Fatalf("row wrong: %+v", row)
	}
	// 复用 → resume_count +1
	id2, err := database.UpsertAgentSession("codex", "codex|/tmp/w|abc",
		&cliSession, "/tmp/w", "任务主题", nil, nil)
	if err != nil {
		t.Fatalf("upsert2: %v", err)
	}
	row2, _ := database.GetAgentSession(id2)
	if row2.ID != row.ID || row2.ResumeCount != 1 {
		t.Fatalf("resume count wrong: %+v", row2)
	}
	// 关闭后不再命中 active
	if _, err := database.CloseAgentSession(id, "resume_failed"); err != nil {
		t.Fatalf("close: %v", err)
	}
	hit, _ := database.FindActiveSessionByKey("codex|/tmp/w|abc")
	if hit != nil {
		t.Fatalf("closed session should not be active")
	}
	closed, _ := database.CLISessionIsClosed("codex", cliSession)
	if !closed {
		t.Fatalf("cli session should be closed")
	}
}

func TestScheduledJobs(t *testing.T) {
	database := openTestDB(t)
	jobID, err := database.InsertScheduledJob("测试任务", "command", "cron",
		"0 9 * * 1-5", nil, "echo hi", "", 300, "2026-11-14T09:00:00")
	if err != nil {
		t.Fatalf("insert job: %v", err)
	}
	row, _ := database.GetJob(jobID)
	if row == nil || !row.Enabled || row.Cron != "0 9 * * 1-5" {
		t.Fatalf("job wrong: %+v", row)
	}
	// name 唯一
	if _, err := database.InsertScheduledJob("测试任务", "agent", "interval",
		"", int64Ptr(60), "hello", "", 300, ""); err == nil {
		t.Fatalf("duplicate name should fail")
	}
	// 执行记录
	runID, err := database.InsertJobRun(jobID, "manual")
	if err != nil {
		t.Fatalf("insert run: %v", err)
	}
	if err := database.FinishJobRun(runID, "ok", int64Ptr(0), "hi", "", 12, nil); err != nil {
		t.Fatalf("finish run: %v", err)
	}
	runs, err := database.ListJobRuns(jobID, 10)
	if err != nil || len(runs) != 1 || runs[0].Status != "ok" {
		t.Fatalf("job runs wrong: %v %+v", err, runs)
	}
	// 回归：UpdateJobFields 的 SET 子句必须用逗号分隔。
	// 旧实现误用 joinAND（" AND "），SQLite 会把 last_run_at 赋成布尔表达式结果 0。
	if err := database.UpdateJobFields(jobID,
		[]string{"last_run_at = ?", "last_status = ?", "next_run_at = ?"},
		[]any{"2026-11-14T09:05:00", "ok", "2026-11-15T09:00:00"}); err != nil {
		t.Fatalf("update job fields: %v", err)
	}
	updated, _ := database.GetJob(jobID)
	if updated == nil || updated.LastRunAt == nil || *updated.LastRunAt != "2026-11-14T09:05:00" ||
		updated.LastStatus != "ok" || updated.NextRunAt == nil || *updated.NextRunAt != "2026-11-15T09:00:00" {
		t.Fatalf("update job fields wrong: %+v", updated)
	}
	if err := database.DeleteJob(jobID); err != nil {
		t.Fatalf("delete job failed")
	}
	remaining, _ := database.ListJobRuns(jobID, 10)
	if len(remaining) != 0 {
		t.Fatalf("runs should cascade delete")
	}
}

func TestWorkspaces(t *testing.T) {
	database := openTestDB(t)
	w, err := database.UpsertWorkspace(WorkspaceWrite{
		Name: "工作区A", Path: strPtr("/home/volsifly/AI-WORK-SPACE"),
		Summary: strPtr("主项目"), Agents: strPtr("codex")})
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	_ = w
	// 相对路径拒绝
	if _, err := database.UpsertWorkspace(WorkspaceWrite{
		Name: "坏工作区", Path: strPtr("relative/path")}); err == nil {
		t.Fatalf("relative path should be rejected")
	}
	// touch 更新最近任务
	tw, err := database.TouchWorkspace("工作区A", "完成了某任务", "")
	if err != nil || tw.LastTask != "完成了某任务" {
		t.Fatalf("touch: %v %+v", err, tw)
	}
	// find 模糊搜索
	hits, _ := database.FindWorkspaces("工作区")
	if len(hits) != 1 {
		t.Fatalf("find should hit 1, got %d", len(hits))
	}
	// 记忆台账导入
	memory := "## 其他\n\n## 工作区台账\n\n### 工作区B（新增）\n- 路径：`/home/volsifly/work/x`\n- 主要内容：测试\n- 最近任务：无\n\n## 下一段\n"
	changed, err := database.SyncWorkspacesFromMemory(memory)
	if err != nil || changed != 1 {
		t.Fatalf("sync changed=%d err=%v", changed, err)
	}
	changed2, _ := database.SyncWorkspacesFromMemory(memory)
	if changed2 != 0 {
		t.Fatalf("sync should be idempotent, changed=%d", changed2)
	}
	_ = w
}

func TestMessagesAndRuns(t *testing.T) {
	database := openTestDB(t)
	uid, _ := database.InsertMessage("default", "user", nil, "你好", "dingtalk")
	aid, _ := database.InsertMessage("default", "assistant", "dispatcher", "收到", "dingtalk")
	prev, err := database.GetPrevUserMessage("default", aid, "dingtalk")
	if err != nil || prev == nil || prev.ID != uid {
		t.Fatalf("prev user message wrong: %v %+v", err, prev)
	}
	// 不同渠道查不到
	prevNone, _ := database.GetPrevUserMessage("default", aid, "wechat")
	if prevNone != nil {
		t.Fatalf("channel filter failed")
	}
	// runs 关联
	runID, _ := database.InsertRun("default", uid, "mock", "任务", "p", "c", "/tmp/w",
		nil, false, "running", "conversation:default")
	runs, _ := database.GetRunsForMessage(uid)
	if len(runs) != 1 || runs[0].ID != runID {
		t.Fatalf("runs for message wrong")
	}
	maxID, _ := database.GetMaxMessageID("")
	if maxID < aid {
		t.Fatalf("max id wrong")
	}
}
