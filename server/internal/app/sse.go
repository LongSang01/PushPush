package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

type sseEvent struct {
	Type    string `json:"type"`
	Payload any    `json:"payload"`
}

type sseBroker struct {
	mu      sync.Mutex
	clients map[chan sseEvent]struct{}
	lastMu  sync.Mutex
	lastAt  map[string]time.Time
}

func newSSEBroker() *sseBroker {
	return &sseBroker{
		clients: make(map[chan sseEvent]struct{}),
		lastAt:  make(map[string]time.Time),
	}
}

// Broadcast 带每类事件最小间隔节流（最多 2 次/秒），防止 ACK 高频时刷爆浏览器。
func (b *sseBroker) Broadcast(typ string, payload any) {
	b.lastMu.Lock()
	now := time.Now()
	if last, ok := b.lastAt[typ]; ok && now.Sub(last) < 500*time.Millisecond {
		b.lastMu.Unlock()
		return
	}
	b.lastAt[typ] = now
	b.lastMu.Unlock()

	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.clients {
		select {
		case ch <- sseEvent{Type: typ, Payload: payload}:
		default:
			// 慢浏览器直接丢弃该帧，仪表盘会随下一次刷新或下次事件恢复
		}
	}
}

func (s *Server) handleSSE(w http.ResponseWriter, r *http.Request) {
	sessHash, _ := r.Context().Value(ctxSessionHash).(string)
	if !s.auth.sessionActive(sessHash) {
		writeErr(w, http.StatusUnauthorized, "not_logged_in", "会话已失效，请重新登录")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "sse_unsupported", "当前连接不支持流式推送")
		return
	}
	ch := make(chan sseEvent, 32)
	s.sse.mu.Lock()
	if len(s.sse.clients) >= 16 {
		s.sse.mu.Unlock()
		writeErr(w, http.StatusTooManyRequests, "too_many_streams", "管理端实时连接数已达上限")
		return
	}
	s.sse.clients[ch] = struct{}{}
	s.sse.mu.Unlock()

	defer func() {
		s.sse.mu.Lock()
		delete(s.sse.clients, ch)
		s.sse.mu.Unlock()
	}()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	writeEvent := func(ev sseEvent) bool {
		b, _ := json.Marshal(ev)
		_, err := fmt.Fprintf(w, "event: message\ndata: %s\n\n", b)
		if err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	if !writeEvent(sseEvent{Type: "hello", Payload: map[string]any{"ts": time.Now().UnixMilli()}}) {
		return
	}
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	check := time.NewTicker(time.Second)
	defer check.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			if !s.auth.sessionActive(sessHash) || !writeEvent(ev) {
				return
			}
		case <-ping.C:
			if !s.auth.sessionActive(sessHash) {
				return
			}
			_, err := fmt.Fprint(w, ": ping\n\n")
			if err != nil {
				return
			}
			flusher.Flush()
		case <-check.C:
			if !s.auth.sessionActive(sessHash) {
				return
			}
		}
	}
}
