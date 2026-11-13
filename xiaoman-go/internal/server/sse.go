// sse.go SSE 推送：帧格式与 Python 版 /api/stream 逐字节对齐
// （`id: <message_id>\ndata: <json>\n\n` + 15s 心跳注释 `: ping`）。
package server

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"

	"xiaoman/internal/db"
)

// handleStream SSE 实时推送新消息（对应 /api/stream：每秒查一次增量，15s 心跳）。
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		errJSON(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	sessionID := queryDefault(r, "session_id", s.cfg.SharedSessionID)
	last := int64(queryInt(r, "after_id", 0))

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ticks := 0
	for {
		select {
		case <-r.Context().Done():
			return
		default:
		}
		msgs, err := s.database.GetMessagesAfter(last, sessionID, 50)
		if err != nil {
			log.Printf("[stream] 增量读取失败（忽略）: %v", err)
		} else {
			for _, m := range msgs {
				view := s.withAttachments([]db.Message{m})[0]
				data, jerr := json.Marshal(view)
				if jerr != nil {
					continue
				}
				fmt.Fprintf(w, "id: %d\ndata: %s\n\n", m.ID, data)
				last = m.ID
			}
			if len(msgs) > 0 {
				flusher.Flush()
			}
		}
		if ticks%15 == 14 {
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
		ticks++
		select {
		case <-r.Context().Done():
			return
		case <-time.After(1 * time.Second):
		}
	}
}
