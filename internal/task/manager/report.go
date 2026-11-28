package manager

import (
	"context"
	"crypto/subtle"
	"fmt"
	"time"

	"github.com/andr2116d/doggie-assistant/internal/bus"
	"github.com/andr2116d/doggie-assistant/internal/bus/events"
	"github.com/andr2116d/doggie-assistant/internal/task"
)

// reporting returns the task a worker reports on, if it is the one running
// it. A report on a task waiting for an answer that is being delivered means
// the worker got the answer and goes on, though the manager hasn't heard
// back from it yet: the task runs again.
func (s *shard) reporting(ctx context.Context, worker, id, run string) (*task.Task, error) {
	t, err := s.lookup(id)
	switch {
	case err != nil:
		return nil, err
	case t.Info().Worker != worker:
		return nil, fmt.Errorf("task %s is not run by %s", id, worker)
	case t.Status().Terminal():
		return nil, fmt.Errorf("task %s is already %s", id, t.Status())
	case !s.isRun(id, run):
		return nil, fmt.Errorf("task %s is not run by this run of %s: another one has it, or none", id, worker)
	}
	if t.Status() == events.StatusWaitingInput && s.answering[id] {
		if err := t.Start(time.Now().UTC()); err == nil {
			publish(ctx, s, events.TaskRunning, events.TaskRunningData{TaskID: id})
		}
	}
	s.alive(id)
	return t, nil
}

// isRun reports whether run is the claim of the run that has task id.
func (s *shard) isRun(id, run string) bool {
	want, ok := s.runs[id]
	return ok && subtle.ConstantTimeCompare([]byte(want), []byte(run)) == 1
}

func (s *shard) progress(ctx context.Context, in bus.Incoming[events.TaskProgressData, events.Ack]) {
	t, err := s.reporting(ctx, in.Under(), in.Req.TaskID, in.Req.Run)
	if err == nil && len(in.Req.State) > events.MaxTaskState {
		err = fmt.Errorf("the task's state is too long (%d bytes, max %d)", len(in.Req.State), events.MaxTaskState)
	}
	if err == nil {
		err = t.Progress(in.Req, time.Now().UTC())
	}
	if err != nil {
		in.Fail(err)
		return
	}
	info := t.Info()
	logged := events.TaskProgressData{
		TaskID: info.ID, Message: info.Progress, Percent: info.Percent, EndsAt: info.EndsAt, PausedS: info.PausedS,
		State: info.State,
	}
	if info.Sensitive {
		logged.Message, logged.State, logged.Redacted = "", nil, true
	}
	publish(ctx, s, events.TaskProgress, logged)
	in.Reply(events.Ack{})
}

func (s *shard) ask(ctx context.Context, in bus.Incoming[events.TaskNeedsInputData, events.Ack]) {
	t, err := s.reporting(ctx, in.Under(), in.Req.TaskID, in.Req.Run)
	if err == nil {
		err = t.Ask(in.Req.Question, in.Req.Options, time.Now().UTC())
	}
	if err != nil {
		in.Fail(err)
		return
	}
	logged := events.TaskNeedsInputData{TaskID: t.ID(), Question: in.Req.Question, Options: in.Req.Options}
	if t.Info().Sensitive {
		logged = events.TaskNeedsInputData{TaskID: t.ID(), Redacted: true}
	}
	publish(ctx, s, events.TaskNeedsInput, logged)
	in.Reply(events.Ack{})
}

func (s *shard) done(ctx context.Context, in bus.Incoming[events.TaskDoneData, events.Ack]) {
	if len(in.Req.Result) > maxResult {
		in.Fail(fmt.Errorf("result too large: %d bytes, at most %d", len(in.Req.Result), maxResult))
		return
	}
	t, err := s.reporting(ctx, in.Under(), in.Req.TaskID, in.Req.Run)
	if err == nil {
		err = t.Finish(in.Req.Result, time.Now().UTC())
	}
	if err != nil {
		in.Fail(err)
		return
	}
	logged := events.TaskDoneData{TaskID: t.ID(), Result: in.Req.Result}
	if t.Info().Sensitive {
		// Kept in memory only, so it is gone after a restart.
		logged = events.TaskDoneData{TaskID: t.ID(), Redacted: true}
	}
	publish(ctx, s, events.TaskDone, logged)
	s.finished(ctx, t, "")
	in.Reply(events.Ack{})
}

func (s *shard) failed(ctx context.Context, in bus.Incoming[events.TaskFailedData, events.Ack]) {
	t, err := s.reporting(ctx, in.Under(), in.Req.TaskID, in.Req.Run)
	if err != nil {
		in.Fail(err)
		return
	}
	reason := in.Req.Error
	if reason == "" {
		reason = "failed"
	}
	s.fail(ctx, t, reason)
	in.Reply(events.Ack{})
}
