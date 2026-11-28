package manager

import (
	"context"
	"errors"
	"time"

	"github.com/andr2116d/doggie-assistant/internal/bus"
	"github.com/andr2116d/doggie-assistant/internal/bus/events"
	"github.com/andr2116d/doggie-assistant/internal/task"
)

// interruptedReason is why a task a restart caught running fails.
const interruptedReason = "interrupted: DOGGIE restarted"

// resumeRetry is how often a task to pick up is offered again while no
// worker of its kind listens yet.
const resumeRetry = 200 * time.Millisecond

// resumable reports whether a task caught running by a restart can go on:
// its kind says so, a worker had it, and its input is in the log, which a
// sensitive task's is not. One waiting for an answer lost its question
// with its worker.
func resumable(info events.TaskInfo) bool {
	return events.Resumable(info.Kind) && !info.Sensitive && info.Status == events.StatusRunning && info.Worker != ""
}

// resume has a worker pick up a task a restart caught running, or whose
// worker went silent. The run that had it may still be at it, if only the
// manager restarted: it is told to stop first, and if it doesn't, nothing
// it reports is taken any more. Its time to end goes on counting from when
// it was created.
func (s *shard) resume(ctx context.Context, t *task.Task) {
	info := t.Info()
	id, old, oldRun := info.ID, info.Worker, s.runs[info.ID]
	// Whatever the old run still reports is refused from now on.
	delete(s.runs, id)
	s.resuming[id] = true
	// Its next sign of life is the worker taking it.
	delete(s.lastBeat, id)
	if _, armed := s.timers[id]; !armed {
		s.armTimer(ctx, id, time.Until(info.Deadline))
	}
	info.HeartbeatMS = int(s.opts.HeartbeatInterval / time.Millisecond)
	info.Claim, info.Resumed = newClaim(), true
	s.claims[id] = info.Claim
	s.log.Info("picking up a task", "task", id, "kind", info.Kind)
	go func() {
		rctx, cancel := context.WithTimeout(ctx, s.opts.ResumeTimeout)
		defer cancel()
		cctx, cancelControl := context.WithTimeout(rctx, controlTimeout)
		_, err := bus.Request(cctx, s.conn, events.ControlTask.With(old, id), events.TaskControl{Action: events.ControlCancel, Reason: "resumed", Run: oldRun})
		cancelControl()
		if err != nil && !errors.Is(err, bus.ErrNoHandler) {
			s.log.Debug("stop the worker a resumed task had", "task", id, "err", err)
		}
		for {
			_, err = bus.Request(rctx, s.conn, events.RunTask.With(info.Kind), info)
			if !errors.Is(err, bus.ErrNoHandler) {
				break
			}
			select {
			case <-rctx.Done():
			case <-time.After(resumeRetry):
				continue
			}
			break
		}
		s.do(ctx, func() { s.resumed(ctx, id, err) })
	}()
}

// resumeInterrupted has workers pick up the tasks a restart caught running
// that can go on.
func (s *shard) resumeInterrupted(ctx context.Context) {
	for _, t := range s.interrupted {
		if !t.Status().Terminal() {
			s.resume(ctx, t)
		}
	}
	s.interrupted = nil
}

// resumed handles the outcome of offering a task to be picked up: if no
// worker took it, it fails as any interrupted task.
func (s *shard) resumed(ctx context.Context, id string, err error) {
	delete(s.claims, id)
	t, ok := s.tasks[id]
	if !ok || !s.resuming[id] {
		return // taken, or over meanwhile
	}
	delete(s.resuming, id)
	if t.Status().Terminal() {
		return
	}
	s.log.Warn("could not resume a task", "task", id, "err", err)
	s.fail(ctx, t, interruptedReason)
}
