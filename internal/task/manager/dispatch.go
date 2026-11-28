package manager

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/andr2116d/doggie-assistant/internal/bus"
	"github.com/andr2116d/doggie-assistant/internal/bus/events"
	"github.com/andr2116d/doggie-assistant/internal/task"
)

// start creates task id. The manager routed it here, with the parent if it
// has one; a task that can't start is forgotten.
func (s *shard) start(ctx context.Context, in bus.Incoming[events.TaskSpec, events.TaskRef], id string) {
	spec := in.Req
	refuse := func(err error) {
		s.m.forget(id)
		in.Fail(err)
	}
	if !bus.ValidName(spec.Kind) {
		refuse(fmt.Errorf("invalid task kind %q", spec.Kind))
		return
	}
	if err := checkCausedBy(spec.CausedBy); err != nil {
		refuse(err)
		return
	}
	if spec.ParentID != "" {
		parent, err := s.lookup(spec.ParentID)
		if err != nil {
			refuse(err)
			return
		}
		if parent.Status().Terminal() {
			refuse(fmt.Errorf("parent task %s is already %s", parent.ID(), parent.Status()))
			return
		}
	}
	timeout := s.opts.DefaultTimeout
	switch maxS := int64(s.opts.MaxTimeout / time.Second); {
	case spec.TimeoutS < 0:
		refuse(errors.New("timeout_s must not be negative"))
		return
	case int64(spec.TimeoutS) > maxS:
		refuse(fmt.Errorf("timeout_s must be at most %d", maxS))
		return
	case spec.TimeoutS > 0:
		timeout = time.Duration(spec.TimeoutS) * time.Second
	}

	now := time.Now().UTC()
	t := task.New(id, spec, now, now.Add(timeout))
	s.tasks[id] = t
	logged := t.Info()
	if logged.Sensitive {
		logged.Input = nil // the worker gets it in the run request, never logged
	}
	publish(ctx, s, events.TaskCreated, logged)
	s.armTimer(ctx, id, timeout)

	info := t.Info()
	info.HeartbeatMS = int(s.opts.HeartbeatInterval / time.Millisecond)
	// Only a worker that got the run request can accept the task: task IDs
	// are easy to guess.
	info.Claim = newClaim()
	s.claims[id] = info.Claim
	go func() {
		rctx, cancel := context.WithTimeout(ctx, s.opts.DispatchTimeout)
		defer cancel()
		_, err := bus.Request(rctx, s.conn, events.RunTask.With(spec.Kind), info)
		s.do(ctx, func() { s.dispatched(ctx, in, id, err) })
	}()
}

// dispatched handles the worker's answer to a run request. A worker
// accepts the task (WorkerAccept) before it answers, so by now the task
// runs, unless it ended meanwhile.
func (s *shard) dispatched(ctx context.Context, in bus.Incoming[events.TaskSpec, events.TaskRef], id string, err error) {
	delete(s.claims, id)
	t, ok := s.tasks[id]
	if !ok { // a callback from before a restart
		in.Fail(fmt.Errorf("unknown task %q", id))
		return
	}
	if t.Status().Terminal() {
		// Cancelled or timed out meanwhile, and so refused to its worker:
		// it exists, and its events tell how it ended.
		in.Reply(events.TaskRef{TaskID: id})
		return
	}
	reason := ""
	switch {
	case errors.Is(err, bus.ErrNoHandler):
		reason = fmt.Sprintf("no worker for task kind %q", t.Info().Kind)
	case err != nil:
		reason = fmt.Sprintf("dispatch failed: %v", err)
		// The worker may have accepted the task and only the reply got
		// lost: make sure it doesn't keep running an orphan.
		s.controlWorker(ctx, t, events.TaskControl{Action: events.ControlCancel, Reason: reason})
	case t.Status() == events.StatusPending:
		reason = "the worker didn't accept the task"
	}
	if reason == "" {
		in.Reply(events.TaskRef{TaskID: id})
		return
	}
	if !t.Status().Terminal() {
		s.fail(ctx, t, reason)
	}
	in.Fail(errors.New(reason))
}

// accept gives a task to the worker that received its run request.
func (s *shard) accept(ctx context.Context, in bus.Incoming[events.TaskClaim, events.Ack]) {
	worker := in.Under()
	t, err := s.lookup(in.Req.TaskID)
	claim, dispatching := s.claims[in.Req.TaskID]
	switch {
	case err != nil:
		in.Fail(err)
	case !dispatching || subtle.ConstantTimeCompare([]byte(claim), []byte(in.Req.Claim)) != 1:
		in.Fail(fmt.Errorf("task %s: no such run request", t.ID()))
	case s.resuming[t.ID()] && t.Status() == events.StatusRunning:
		if err := t.Resume(worker, time.Now().UTC()); err != nil {
			in.Fail(err)
			return
		}
		delete(s.claims, t.ID())
		delete(s.resuming, t.ID())
		s.runs[t.ID()] = claim
		publish(ctx, s, events.TaskRunning, events.TaskRunningData{TaskID: t.ID(), Worker: worker})
		s.alive(t.ID())
		in.Reply(events.Ack{})
	case t.Status() != events.StatusPending:
		// Cancelled or timed out meanwhile, or taken by another worker.
		in.Fail(fmt.Errorf("task %s is %s", t.ID(), t.Status()))
	default:
		if err := t.Accept(worker, time.Now().UTC()); err != nil {
			in.Fail(err)
			return
		}
		delete(s.claims, t.ID())
		s.runs[t.ID()] = claim
		publish(ctx, s, events.TaskRunning, events.TaskRunningData{TaskID: t.ID(), Worker: worker})
		s.alive(t.ID())
		in.Reply(events.Ack{})
	}
}

// newClaim returns a secret that can't be guessed.
func newClaim() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// checkCausedBy bounds what a task says caused it: it is logged.
func checkCausedBy(ids []string) error {
	if len(ids) > events.MaxCausedBy {
		return fmt.Errorf("caused_by has %d events, at most %d", len(ids), events.MaxCausedBy)
	}
	for _, id := range ids {
		if id == "" || len(id) > 64 || strings.ContainsFunc(id, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
			return fmt.Errorf("invalid event ID %q in caused_by", id)
		}
	}
	return nil
}
