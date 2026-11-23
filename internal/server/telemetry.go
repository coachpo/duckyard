package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"duckyard/internal/model"
)

func (s *Server) report(r *http.Request) (model.InstanceReport, error) {
	var raw []byte
	err := s.store.db.QueryRowContext(r.Context(), `SELECT reports.body FROM instances
		JOIN deployments ON deployments.instance_id=instances.id
		LEFT JOIN reports ON reports.deployment_id=deployments.id WHERE instances.id=?`,
		r.PathValue("id")).Scan(&raw)
	if err != nil {
		return model.InstanceReport{}, err
	}
	var body model.InstanceReport
	if len(raw) > 0 {
		err = json.Unmarshal(raw, &body)
	}
	return body, err
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) error {
	body, err := s.report(r)
	if err != nil {
		return err
	}
	reply(w, 200, body.Resources)
	return nil
}

func (s *Server) logs(w http.ResponseWriter, r *http.Request) error {
	tail := 200
	if raw := r.URL.Query().Get("tail"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 250 {
			return issue(400, "INVALID_LOG_TAIL", "Use a tail between 1 and 250.")
		}
		tail = n
	}
	fetch := func() ([]model.LogLine, error) {
		body, err := s.report(r)
		return body.Logs, err
	}
	snapshot, err := fetch()
	if err != nil {
		return err
	}
	lines := snapshot
	if len(lines) > tail {
		lines = lines[len(lines)-tail:]
	}
	if lines == nil {
		lines = []model.LogLine{}
	}
	if r.URL.Query().Get("follow") != "true" {
		reply(w, 200, lines)
		return nil
	}
	return stream(w, r, "log", lines, snapshot, fetch, logOverlap, func([]model.LogLine) bool { return false })
}

func logOverlap(previous, current []model.LogLine) int {
	n := min(len(previous), len(current))
	for n > 0 {
		match := true
		for j := 0; j < n; j++ {
			if previous[len(previous)-n+j] != current[j] {
				match = false
				break
			}
		}
		if match {
			return n
		}
		n--
	}
	return 0
}

func (s *Server) operationEvents(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	var exists int
	if err := s.store.db.QueryRowContext(r.Context(), "SELECT 1 FROM operations WHERE id=?", id).Scan(&exists); err != nil {
		return err
	}
	fetch := func() ([]model.OperationEvent, error) {
		return collectJSON[model.OperationEvent](s.store.db.QueryContext(r.Context(), "SELECT body FROM events WHERE operation_id=? ORDER BY rowid", id))
	}
	events, err := fetch()
	if err != nil {
		return err
	}
	if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		reply(w, 200, events)
		return nil
	}
	return stream(w, r, "operation", events, events, fetch, func(previous, current []model.OperationEvent) int { return min(len(previous), len(current)) },
		func(items []model.OperationEvent) bool {
			return len(items) > 0 && (items[len(items)-1].Phase == "succeeded" || items[len(items)-1].Phase == "failed")
		})
}

func stream[T any](w http.ResponseWriter, r *http.Request, event string, initial, previous []T, fetch func() ([]T, error), overlap func([]T, []T) int, done func([]T) bool) error {
	var sessionDone <-chan struct{}
	if session, ok := r.Context().Value(sessionContextKey{}).(context.Context); ok {
		if session.Err() != nil {
			return issue(401, "AUTH_REQUIRED", "Sign in as the administrator.")
		}
		sessionDone = session.Done()
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		return issue(501, "STREAM_UNAVAILABLE", "The HTTP transport cannot stream events.")
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	_, _ = fmt.Fprint(w, ": connected\n\n")
	send := func(items []T) bool {
		select {
		case <-sessionDone:
			return false
		default:
		}
		controller := http.NewResponseController(w)
		_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
		defer controller.SetWriteDeadline(time.Time{})
		if len(items) == 0 {
			if _, err := fmt.Fprint(w, ": heartbeat\n\n"); err != nil {
				return false
			}
		}
		for _, item := range items {
			if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, encode(item)); err != nil {
				return false
			}
		}
		flusher.Flush()
		return true
	}
	if !send(initial) || done(initial) {
		return nil
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return nil
		case <-sessionDone:
			return nil
		case <-keepalive.C:
			if !send(nil) {
				return nil
			}
		case <-tick.C:
			items, err := fetch()
			if err != nil {
				return nil
			}
			pending := items[overlap(previous, items):]
			if len(pending) > 0 {
				if !send(pending) {
					return nil
				}
			}
			if done(items) {
				return nil
			}
			previous = items
		}
	}
}
