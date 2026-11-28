package manager

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/andr2116d/doggie-assistant/internal/bus"
	"github.com/andr2116d/doggie-assistant/internal/bus/events"
	"github.com/andr2116d/doggie-assistant/internal/task"
)

// cancel serves a cancellation. channel is where a person asked for it
// directly, if they did.
func (s *shard) cancel(ctx context.Context, in bus.Incoming[events.TaskCancelRequest, events.Ack], channel string) {
	t, err := s.lookup(in.Req.TaskID)
	if err != nil {
		in.Fail(err)
		return
	}
	if t.Status().Terminal() {
		in.Fail(fmt.Errorf("task %s is already %s", t.ID(), t.Status()))
		return
	}
	reason := in.Req.Reason
	if reason == "" {
		reason = "cancelled by request"
	}
	s.cancelTask(ctx, t, reason, channel)
	in.Reply(events.Ack{})
}

// cancelTask records the cancellation at once and tells the worker to stop,
// best effort: a worker that is gone can't run the task anyway. channel is
// where a person asked for it directly, if they did.
func (s *shard) cancelTask(ctx context.Context, t *task.Task, reason, channel string) {
	if err := t.Cancel(reason, time.Now().UTC()); err != nil {
		return
	}
	publish(ctx, s, events.TaskCancelled, events.TaskCancelledData{TaskID: t.ID(), Reason: reason, Channel: channel})
	s.controlWorker(ctx, t, events.TaskControl{Action: events.ControlCancel, Reason: reason})
	s.finished(ctx, t, channel)
}

func (s *shard) answer(ctx context.Context, in bus.Incoming[events.TaskAnswer, events.Ack]) {
	t, err := s.lookup(in.Req.TaskID)
	if err != nil {
		in.Fail(err)
		return
	}
	if t.Status() != events.StatusWaitingInput {
		in.Fail(fmt.Errorf("task %s is not waiting for input (it is %s)", t.ID(), t.Status()))
		return
	}
	id := t.ID()
	// One answer at a time: a second one could otherwise reach the worker as
	// the answer to its next question.
	if s.answering[id] {
		in.Fail(fmt.Errorf("an answer for task %s is already being delivered", id))
		return
	}
	s.answering[id] = true
	askedAt, worker, run := t.Info().UpdatedAt, t.Info().Worker, s.runs[id]
	go func() {
		rctx, cancel := context.WithTimeout(ctx, controlTimeout)
		defer cancel()
		_, err := bus.Request(rctx, s.conn, events.ControlTask.With(worker, id), events.TaskControl{
			Action: events.ControlAnswer, Answer: in.Req.Answer, Run: run,
		})
		s.do(ctx, func() { s.answered(ctx, in, id, askedAt, err) })
	}()
}

// answered handles the worker's reply to a delivered answer.
func (s *shard) answered(ctx context.Context, in bus.Incoming[events.TaskAnswer, events.Ack], id string, askedAt time.Time, err error) {
	delete(s.answering, id)
	t, ok := s.tasks[id]
	switch {
	case !ok: // a callback from before a restart
		in.Fail(fmt.Errorf("unknown task %q", id))
	case errors.Is(err, bus.ErrNoHandler):
		// Nobody runs the task anymore, so nobody will ever answer it.
		if !t.Status().Terminal() {
			s.fail(ctx, t, "worker is gone: the answer could not be delivered")
		}
		in.Fail(fmt.Errorf("task %s: its worker is gone", id))
	case err != nil:
		in.Fail(fmt.Errorf("deliver answer to %s: %w", id, err))
	case t.Status() == events.StatusFailed || t.Status() == events.StatusCancelled:
		// It ended (e.g. timed out) before the answer could matter. A done
		// task is fine: the answer was delivered and let it finish.
		in.Fail(fmt.Errorf("task %s is already %s", id, t.Status()))
	default:
		// Mark it running only if it still waits on the question we
		// answered: the worker may already have moved on and asked the
		// next one, which must stay visible.
		if t.Status() == events.StatusWaitingInput && t.Info().UpdatedAt.Equal(askedAt) {
			if err := t.Start(time.Now().UTC()); err == nil {
				publish(ctx, s, events.TaskRunning, events.TaskRunningData{TaskID: id})
			}
		}
		in.Reply(events.Ack{})
	}
}

// instruct hands a running task's worker an instruction and passes on its
// answer. What the instruction changes shows in the task's next report:
// the manager keeps no state for it.
func (s *shard) instruct(ctx context.Context, in bus.Incoming[events.TaskInstruction, events.Ack]) {
	t, err := s.lookup(in.Req.TaskID)
	if err != nil {
		in.Fail(err)
		return
	}
	id, worker := t.ID(), t.Info().Worker
	run, hasRun := s.runs[id]
	switch {
	case t.Status() != events.StatusRunning || worker == "":
		in.Fail(fmt.Errorf("task %s is not running (it is %s)", id, t.Status()))
		return
	case !hasRun:
		in.Fail(fmt.Errorf("task %s is being picked up after a restart: try again in a moment", id))
		return
	case len(in.Req.Instruction) > events.MaxInstruction:
		in.Fail(fmt.Errorf("the instruction is too long (%d bytes, max %d)", len(in.Req.Instruction), events.MaxInstruction))
		return
	}
	go func() {
		rctx, cancel := context.WithTimeout(ctx, controlTimeout)
		defer cancel()
		_, err := bus.Request(rctx, s.conn, events.ControlTask.With(worker, id), events.TaskControl{
			Action: events.ControlInstruct, Instruction: in.Req.Instruction, Run: run,
		})
		switch {
		case errors.Is(err, bus.ErrNoHandler):
			in.Fail(fmt.Errorf("task %s: its worker is gone", id))
		case err != nil:
			in.Fail(fmt.Errorf("task %s: %w", id, err))
		default:
			in.Reply(events.Ack{})
		}
	}()
}

// controlWorker sends a control command to the worker running t without
// blocking the loop. Missing workers are expected (e.g. after a restart). A
// task no worker accepted has nobody to tell.
func (s *shard) controlWorker(ctx context.Context, t *task.Task, c events.TaskControl) {
	id, worker := t.ID(), t.Info().Worker
	if worker == "" {
		return
	}
	c.Run = s.runs[id]
	go func() {
		rctx, cancel := context.WithTimeout(ctx, controlTimeout)
		defer cancel()
		_, err := bus.Request(rctx, s.conn, events.ControlTask.With(worker, id), c)
		if err != nil && !errors.Is(err, bus.ErrNoHandler) && ctx.Err() == nil {
			s.log.Debug("control worker", "task", id, "action", c.Action, "err", err)
		}
	}()
}
