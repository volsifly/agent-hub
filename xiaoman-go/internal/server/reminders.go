package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"xiaoman/internal/db"
)

// ReminderItem 由小满判断后写入的生活/时效性提醒待办。
type ReminderItem struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Detail    string `json:"detail"`
	Source    string `json:"source"`    // 如：短信 / 邮件 / 对话 / 通话
	DueAt     string `json:"due_at"`    // 时效截止时间，如 2026-12-16 18:00
	Priority  string `json:"priority"`  // high / normal
	Status    string `json:"status"`    // active / done
	CreatedAt string `json:"created_at"`
}

var remindersMu sync.Mutex

func (s *Server) remindersFilePath() string {
	return filepath.Join(filepath.Dir(s.cfg.NotebookDir), "reminders.json")
}

func (s *Server) loadRemindersLocked() []ReminderItem {
	b, err := os.ReadFile(s.remindersFilePath())
	if err != nil {
		return []ReminderItem{}
	}
	var list []ReminderItem
	if err := json.Unmarshal(b, &list); err != nil {
		return []ReminderItem{}
	}
	return list
}

func (s *Server) saveRemindersLocked(list []ReminderItem) error {
	p := s.remindersFilePath()
	_ = os.MkdirAll(filepath.Dir(p), 0o755)
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, b, 0o644)
}

func (s *Server) handleRemindersList(w http.ResponseWriter, r *http.Request) {
	showAll := r.URL.Query().Get("all") == "true" || r.URL.Query().Get("all") == "1"
	remindersMu.Lock()
	list := s.loadRemindersLocked()
	remindersMu.Unlock()

	out := make([]ReminderItem, 0, len(list))
	for _, it := range list {
		if !showAll && it.Status == "done" {
			continue
		}
		out = append(out, it)
	}
	// 有时效时间的排前面，其次按创建时间倒序
	sort.SliceStable(out, func(i, j int) bool {
		di, dj := strings.TrimSpace(out[i].DueAt), strings.TrimSpace(out[j].DueAt)
		if di != "" && dj == "" {
			return true
		}
		if di == "" && dj != "" {
			return false
		}
		if di != dj {
			return di < dj
		}
		return out[i].CreatedAt > out[j].CreatedAt
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reminders": out})
}

func (s *Server) handleReminderCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Title    string `json:"title"`
		Detail   string `json:"detail"`
		Source   string `json:"source"`
		DueAt    string `json:"due_at"`
		Priority string `json:"priority"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		errJSON(w, 400, "请求体必须是 JSON")
		return
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		errJSON(w, 400, "title 不能为空")
		return
	}
	source := strings.TrimSpace(req.Source)
	if source == "" {
		source = "小满提醒"
	}
	prio := strings.TrimSpace(req.Priority)
	if prio == "" {
		prio = "normal"
	}
	item := ReminderItem{
		ID:        fmt.Sprintf("rem_%d", time.Now().UnixNano()),
		Title:     title,
		Detail:    strings.TrimSpace(req.Detail),
		Source:    source,
		DueAt:     strings.TrimSpace(req.DueAt),
		Priority:  prio,
		Status:    "active",
		CreatedAt: db.Now(),
	}
	remindersMu.Lock()
	list := s.loadRemindersLocked()
	list = append([]ReminderItem{item}, list...)
	err := s.saveRemindersLocked(list)
	remindersMu.Unlock()
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reminder": item})
}

func (s *Server) handleReminderDone(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	remindersMu.Lock()
	list := s.loadRemindersLocked()
	found := false
	for i := range list {
		if list[i].ID == id {
			list[i].Status = "done"
			found = true
			break
		}
	}
	var err error
	if found {
		err = s.saveRemindersLocked(list)
	}
	remindersMu.Unlock()
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	if !found {
		errJSON(w, 404, "提醒不存在")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleReminderDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	remindersMu.Lock()
	list := s.loadRemindersLocked()
	out := make([]ReminderItem, 0, len(list))
	for _, it := range list {
		if it.ID != id {
			out = append(out, it)
		}
	}
	err := s.saveRemindersLocked(out)
	remindersMu.Unlock()
	if err != nil {
		errJSON(w, 500, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
