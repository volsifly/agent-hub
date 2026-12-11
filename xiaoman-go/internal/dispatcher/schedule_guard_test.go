package dispatcher

import (
	"slices"
	"strings"
	"testing"

	"xiaoman/internal/scheduler"
)

func TestScheduleToolsCannotRunShellProbes(t *testing.T) {
	d := newOmpTestDispatcher(t, nil)
	d.sched = scheduler.New(d.cfg, d.database)
	ctx := t.Context()
	for _, allowChanges := range []bool{false, true} {
		_, names := d.buildTools(HandleRequest{AllowScheduleChanges: allowChanges})
		if slices.Contains(names, "schedule_run_now") || slices.Contains(names, "schedule_delete") ||
			slices.Contains(names, "schedule_create") != allowChanges || slices.Contains(names, "schedule_update") != allowChanges {
			t.Fatalf("unexpected schedule tools: %v", names)
		}
	}
	create := d.makeScheduleCreate()
	args := scheduleCreateArgs{Name: "probe", Kind: "command", Trigger: "interval:1h", Payload: "printf probe"}
	if text, err := create(ctx, args); err != nil || !strings.Contains(text, "直接派发 CLI agent") {
		t.Fatalf("command create response: %q, %v", text, err)
	}
	jobs, err := d.database.ListJobs(false)
	if err != nil || len(jobs) != 0 {
		t.Fatalf("rejected command must not be stored: %v, %v", jobs, err)
	}
	job, err := d.sched.CreateJob(args.Name, args.Kind, args.Trigger, args.Payload, "", 5)
	if err != nil {
		t.Fatal(err)
	}
	update := d.makeScheduleUpdate()
	if text, err := update(ctx, scheduleUpdateArgs{ID: int(job.ID), Payload: "changed"}); err != nil || !strings.Contains(text, "只能在此暂停") {
		t.Fatalf("command edit response: %q, %v", text, err)
	}
	disabled := false
	if _, err := update(ctx, scheduleUpdateArgs{ID: int(job.ID), Enabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	stored, err := d.database.GetJob(job.ID)
	if err != nil || stored == nil || stored.Enabled || stored.Payload != args.Payload {
		t.Fatalf("must disable without rewriting the command: %+v, %v", stored, err)
	}
	args.Name, args.Kind, args.Payload = "巡检", "agent", "检查新评论"
	if text, err := create(ctx, args); err != nil || !strings.Contains(text, "定时任务已创建") {
		t.Fatalf("agent schedule create response: %q, %v", text, err)
	}
}
