package httpapi

import (
	"fmt"
	"io"
	"net/http"
	"time"
)

// Stream invalidations only. A slow client cannot hold a transaction,
// accumulate an event backlog or block an encoder's progress callback.
func (s *server) events(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if !s.auth.current(r).Authenticated {
		send(w, failureResponse(401, "unauthorized"))
		return
	}
	w.Header().Set("X-Accel-Buffering", "no")
	if r.Method == http.MethodHead {
		w.Header().Set("Content-Type", "text/event-stream")
		return
	}
	select {
	case s.streams <- struct{}{}:
		defer func() { <-s.streams }()
	default:
		w.Header().Set("Retry-After", "15")
		send(w, failureResponse(429, "too_many_attempts"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	writer := http.NewResponseController(w)
	ticks := time.NewTicker(time.Second)
	defer ticks.Stop()
	var last uint64
	var sent time.Time
	for {
		sequence := s.monitor.DB.Sequence()
		if sent.IsZero() || last != sequence || time.Since(sent) >= 12*time.Second {
			if !s.auth.current(r).Authenticated {
				return
			}
			_ = writer.SetWriteDeadline(time.Now().Add(20 * time.Second))
			message := ": keepalive\n\n"
			if sent.IsZero() || last != sequence {
				message = fmt.Sprintf("event: refresh\ndata: %d\n\n", sequence)
			}
			if _, err := io.WriteString(w, message); err != nil {
				return
			}
			if err := writer.Flush(); err != nil {
				return
			}
			last, sent = sequence, time.Now()
		}
		select {
		case <-r.Context().Done():
			return
		case <-s.service.Done():
			return
		case <-ticks.C:
		}
	}
}
