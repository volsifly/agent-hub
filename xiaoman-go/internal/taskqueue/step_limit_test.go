package taskqueue

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/cloudwego/eino/compose"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
)

func TestStepLimitFailureDoesNotReplayTask(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "tasks.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}
	queue := New(&config.Config{TaskRetryBackoffSecs: 60}, database, nil)
	queue.SetExecutor(func(context.Context, string, string, string, string, []string, EmitFunc) (int64, int64, error) {
		return 0, 0, fmt.Errorf("graph run: %w", compose.ErrExceedMaxSteps)
	})
	task, err := database.InsertTask("test", "一次性写操作", 3, "", "", "web")
	if err != nil {
		t.Fatal(err)
	}
	queue.execute(t.Context(), task.ID, task)
	got, err := database.GetTask(task.ID)
	if err != nil || got.Status != "failed" || got.Attempts != 1 || got.FinishedAt == nil || len(queue.timers) != 0 {
		t.Fatalf("exhausted graph should fail without retry: %+v, %v", got, err)
	}
}
