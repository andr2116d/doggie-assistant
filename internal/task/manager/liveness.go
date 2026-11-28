package manager

import (
	"context"
	"fmt"
	"time"

	"github.com/andr2116d/doggie-assistant/internal/bus/events"
	"github.com/andr2116d/doggie-assistant/internal/task"
)

// beat records a heartbeat, if it comes from the run that has the task.
func (s *shard) beat(id, worker, run string) {
	if t, ok := s.tasks[id]; ok && t.Info().Worker == worker && s.isRun(id, run) {
		s.alive(id)
	}
}

// alive records a sign of life for an active task.
func (s *shard) alive(id string) {
	if t, ok := s.tasks[id]; ok && !t.Status().Terminal() {
		s.lastBeat[id] = time.Now()
	}
}

// checkLiveness fails the active tasks whose worker stopped beating: it died
// without being able to report (crash, power loss, network cut).
func (s *shard) checkLiveness(ctx context.Context) {
	limit := heartbeatTolerance * s.opts.HeartbeatInterval
	// Only active tasks beat: going through them, not through every task
	// kept, keeps the check cheap however many tasks ended today.
	var silent []*task.Task
	for id, last := range s.lastBeat {
		if t, ok := s.tasks[id]; ok && time.Since(last) > limit {
			silent = append(silent, t)
		}
	}
	sortByID(silent)
	for _, t := range silent {
		last, ok := s.lastBeat[t.ID()]
		if !ok || t.Status().Terminal() {
			continue // failing a task before it cancelled this one
		}
		// Its worker stopped or died: one that can go on is picked up.
		if resumable(t.Info()) {
			s.resume(ctx, t)
			continue
		}
		s.fail(ctx, t, fmt.Sprintf("worker stopped responding: no heartbeat for %s", time.Since(last).Round(time.Millisecond)))
		s.controlWorker(ctx, t, events.TaskControl{Action: events.ControlCancel, Reason: "no heartbeat"})
	}
}

func (s *shard) timeout(ctx context.Context, id string) {
	t, ok := s.tasks[id]
	if !ok || t.Status().Terminal() {
		return
	}
	info := t.Info()
	s.fail(ctx, t, fmt.Sprintf("timed out after %s", info.Deadline.Sub(info.CreatedAt).Round(time.Second)))
	s.controlWorker(ctx, t, events.TaskControl{Action: events.ControlCancel, Reason: "timed out"})
}

func (s *shard) armTimer(ctx context.Context, id string, d time.Duration) {
	s.timers[id] = time.AfterFunc(d, func() {
		select {
		case s.timeouts <- id:
		case <-ctx.Done():
		}
	})
}

func (s *shard) stopTimers() {
	for id, timer := range s.timers {
		timer.Stop()
		delete(s.timers, id)
	}
}
