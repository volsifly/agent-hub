package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
)

func TestHistoryPagination(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "history.sqlite3"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: &config.Config{SharedSessionID: "default"}, database: database}
	insert := func(session string) int64 {
		t.Helper()
		id, err := database.InsertMessage(session, "user", nil, "test message", "web")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	var ids []int64
	for i := 0; i < 35; i++ {
		ids = append(ids, insert("default"))
	}
	insert("other")
	check := func(query string, want []int64, hasMore *bool, next int64) {
		t.Helper()
		w := httptest.NewRecorder()
		s.handleHistory(w, httptest.NewRequest(http.MethodGet, "/api/history"+query, nil))
		var got struct {
			Messages     []db.Message `json:"messages"`
			HasMore      *bool        `json:"has_more"`
			NextBeforeID *int64       `json:"next_before_id"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%s: status=%d parse error=%v body=%s", query, w.Code, err, w.Body)
		}
		gotIDs := make([]int64, 0, len(got.Messages))
		for _, m := range got.Messages {
			gotIDs = append(gotIDs, m.ID)
		}
		if !slices.Equal(gotIDs, want) || (got.HasMore == nil) != (hasMore == nil) ||
			(hasMore != nil && *got.HasMore != *hasMore) ||
			(next == 0 && got.NextBeforeID != nil) || (next != 0 && (got.NextBeforeID == nil || *got.NextBeforeID != next)) {
			t.Fatalf("%s: unexpected page: %s", query, w.Body)
		}
	}
	more, end := true, false
	check("", ids, nil, 0)
	check("?limit=30", ids[5:], &more, ids[5])
	insert("default") // 新消息不应把后续历史页挤偏。
	check(fmt.Sprintf("?limit=30&before_id=%d", ids[5]), ids[:5], &end, 0)
	check(fmt.Sprintf("?before_id=%d", ids[0]), nil, &end, 0)
}
