// Package worker lets a component run tasks for the task manager.
//
// A component registers a Func per task kind and calls Serve from its Run.
// The package takes care of the protocol: accepting run requests
// (load-balanced across workers of the same kind), reporting progress,
// asking questions, honoring cancellation and reporting the result. Every
// report goes to the task manager under the worker's bus identity, which
// the bus vouches for: the manager publishes the task's events.
package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andr2116d/doggie-assistant/internal/bus"
	"github.com/andr2116d/doggie-assistant/internal/bus/events"
)

// queueGroup load-balances run requests across workers of the same kind.
const queueGroup = "task-workers"

// reportTimeout bounds accepting a task and its final done or failed
// report, which must happen even when the task's own context is already
// cancelled.
const reportTimeout = 5 * time.Second

// Func runs one task. It must return soon after ctx is cancelled (the task
// was cancelled, timed out, or DOGGIE is stopping). Its result is encoded as
// JSON. Returning an error fails the task.
type Func func(ctx context.Context, t *Task) (any, error)

// Task is the task being run, with the means to report on it.
type Task struct {
	events.TaskInfo
	conn *bus.Conn
	// worker is the worker's name on the bus.
	worker string
	// run is the claim this run accepted the task with: every report
	// carries it, so the manager tells this run apart from another one.
	run     string
	answers chan string
	asking  atomic.Bool
	// instructions carries what the task is told while it runs, once it
	// listens.
	instructions chan Instruction
	listens      atomic.Bool
	// state is what Remember last took, sent with every report on how the
	// task is doing.
	state atomic.Pointer[json.RawMessage]
}

// Remember keeps state, encoded as JSON, with the task from its next
// report on how it is doing (Progress, Expect, Pause). A task of a
// resumable kind that runs again after a restart gets it back with Recall.
func (t *Task) Remember(state any) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode the state of %s: %w", t.Kind, err)
	}
	if len(raw) > events.MaxTaskState {
		return fmt.Errorf("the state of %s is too long (%d bytes, max %d)", t.Kind, len(raw), events.MaxTaskState)
	}
	msg := json.RawMessage(raw)
	t.state.Store(&msg)
	return nil
}

// Recall reports whether the task ran before a restart, and if so decodes
// into state what it last remembered. The task's EndsAt and PausedS are
// then as it last reported them.
func (t *Task) Recall(state any) (bool, error) {
	if !t.Resumed {
		return false, nil
	}
	if len(t.State) == 0 {
		return true, nil
	}
	if err := json.Unmarshal(t.State, state); err != nil {
		return true, fmt.Errorf("invalid state for %s: %w", t.Kind, err)
	}
	return true, nil
}

// remembered is the state to send with a report.
func (t *Task) remembered() json.RawMessage {
	if s := t.state.Load(); s != nil {
		return *s
	}
	return nil
}

// instructionWait bounds how long an instruction waits for the task to
// take it and to answer it. A variable so tests can shrink it.
var instructionWait = 3 * time.Second

// Instruction is something a running task is told to do. The task must
// answer it, with Done or Refuse, before its Context ends: whoever sent it
// is waiting.
type Instruction struct {
	data json.RawMessage
	ctx  context.Context
	// settled is set by whichever comes first, the task's answer or the
	// sender giving up: only one of them is ever heard.
	settled *atomic.Bool
	reply   chan error
}

// Decode decodes the instruction into v.
func (i Instruction) Decode(v any) error {
	if err := json.Unmarshal(i.data, v); err != nil {
		return fmt.Errorf("invalid instruction: %w", err)
	}
	return nil
}

// Context ends when the sender stops waiting: whatever the task must do to
// follow the instruction, such as reporting its new state, is bounded by
// it.
func (i Instruction) Context() context.Context { return i.ctx }

// Done tells the sender the task follows the instruction. It reports
// whether the sender heard it: if it had stopped waiting, it was told
// nothing changed, so the task must undo what it did.
func (i Instruction) Done() bool { return i.answer(nil) }

// Refuse tells the sender why the task can't follow the instruction.
func (i Instruction) Refuse(err error) { i.answer(err) }

// answer settles the instruction with err, unless it is settled already.
func (i Instruction) answer(err error) bool {
	if !i.settled.CompareAndSwap(false, true) {
		return false
	}
	i.reply <- err // room for it: only the first answer is sent
	return true
}

// Instructions delivers what the task is told to do while it runs. A task
// that never calls it takes no instructions: they are refused for it, as
// they are until it calls it, so a task calls it first thing.
func (t *Task) Instructions() <-chan Instruction {
	t.listens.Store(true)
	return t.instructions
}

// instruct hands the task an instruction and waits for its answer.
func (t *Task) instruct(ctx context.Context, data json.RawMessage) error {
	if !t.listens.Load() {
		return fmt.Errorf("a %s task takes no instructions", t.Kind)
	}
	ctx, cancel := context.WithTimeout(ctx, instructionWait)
	defer cancel()
	in := Instruction{data: data, ctx: ctx, settled: new(atomic.Bool), reply: make(chan error, 1)}
	select {
	case t.instructions <- in:
	case <-ctx.Done():
		return errors.New("the task is busy or ending: it did not take the instruction")
	}
	select {
	case err := <-in.reply:
		return err
	case <-ctx.Done():
		if in.settled.CompareAndSwap(false, true) {
			return errors.New("the task did not say in time whether it follows the instruction: nothing changed")
		}
		return <-in.reply // it answered just as the time ran out
	}
}

// Input decodes the task's input into v. An empty input leaves v unchanged.
func (t *Task) Input(v any) error {
	if len(t.TaskInfo.Input) == 0 {
		return nil
	}
	if err := json.Unmarshal(t.TaskInfo.Input, v); err != nil {
		return fmt.Errorf("invalid input for %s: %w", t.Kind, err)
	}
	return nil
}

// Progress reports how the task is doing. percent is 0-100, or 0 if unknown.
// It fails if the task is over, e.g. cancelled.
func (t *Task) Progress(ctx context.Context, message string, percent int) error {
	_, err := bus.RequestThroughOutages(ctx, t.conn, events.WorkerProgress.With(t.worker), events.TaskProgressData{
		TaskID: t.ID, Run: t.run, Message: message, Percent: percent, State: t.remembered(),
	})
	return err
}

// Expect reports that the task expects to end at endsAt, with a message
// about what it is doing. Whoever shows the task counts down to that time,
// so a task that only waits reports once, not as the time passes.
func (t *Task) Expect(ctx context.Context, message string, endsAt time.Time) error {
	_, err := bus.RequestThroughOutages(ctx, t.conn, events.WorkerProgress.With(t.worker), events.TaskProgressData{
		TaskID: t.ID, Run: t.run, Message: message, EndsAt: endsAt, State: t.remembered(),
	})
	return err
}

// Pause reports that the task is paused with left to go once it goes on.
// Whoever shows the task shows that time standing still; Expect tells when
// it goes on.
func (t *Task) Pause(ctx context.Context, left time.Duration) error {
	_, err := bus.RequestThroughOutages(ctx, t.conn, events.WorkerProgress.With(t.worker), events.TaskProgressData{
		TaskID: t.ID, Run: t.run, PausedS: max(1, int((left+time.Second-1)/time.Second)), State: t.remembered(),
	})
	return err
}

// Ask pauses the task until its question is answered, and returns the
// answer. It fails when ctx is cancelled first.
func (t *Task) Ask(ctx context.Context, question string, options ...string) (string, error) {
	t.asking.Store(true)
	defer t.asking.Store(false)
	if _, err := bus.RequestThroughOutages(ctx, t.conn, events.WorkerAsk.With(t.worker), events.TaskNeedsInputData{
		TaskID: t.ID, Run: t.run, Question: question, Options: options,
	}); err != nil {
		return "", err
	}
	select {
	case a := <-t.answers:
		return a, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// Spawn starts a subtask, which is cancelled if this task fails or is
// cancelled. It returns the subtask's ID.
func (t *Task) Spawn(ctx context.Context, spec events.TaskSpec) (string, error) {
	spec.ParentID = t.ID
	if spec.ThreadID == "" {
		spec.ThreadID = t.ThreadID
	}
	ref, err := bus.RequestThroughOutages(ctx, t.conn, events.StartTask, spec)
	return ref.TaskID, err
}

// deliver hands an answer to a pending Ask.
func (t *Task) deliver(answer string) error {
	if !t.asking.Load() {
		return errors.New("task is not waiting for input")
	}
	select {
	case t.answers <- answer:
		return nil
	default:
		return errors.New("an answer is already pending")
	}
}

// Serve runs tasks of the given kinds until ctx is cancelled, then waits for
// the running tasks to stop. Tasks interrupted that way fail with "worker
// stopped", except those of a kind that goes on after a restart, which are
// left for a worker to pick up.
func Serve(ctx context.Context, conn *bus.Conn, log *slog.Logger, funcs map[string]Func) error {
	wait, err := Start(ctx, conn, log, funcs)
	if err != nil {
		return err
	}
	<-ctx.Done()
	wait()
	return nil
}

// Start is Serve without blocking: it returns once every kind is being
// served, with a func that waits for the worker to stop after ctx is
// cancelled. conn must have an identity (see bus.Conn.Identity): a named
// satellite, or one of DOGGIE's own components.
func Start(ctx context.Context, conn *bus.Conn, log *slog.Logger, funcs map[string]Func) (wait func(), err error) {
	worker := conn.Identity()
	if !bus.ValidName(worker) || strings.Contains(worker, ".") {
		return nil, fmt.Errorf("worker: the connection has no name the bus vouches for (%q): connect as a named satellite", worker)
	}
	for kind := range funcs {
		if !bus.ValidName(kind) {
			return nil, fmt.Errorf("worker: invalid task kind %q", kind)
		}
	}
	var wg sync.WaitGroup
	for kind, fn := range funcs {
		runs, err := bus.Serve(ctx, conn, events.RunTask.With(kind), bus.Queue(queueGroup))
		if err != nil {
			return nil, err
		}
		wg.Go(func() {
			for in := range runs {
				wg.Go(func() { run(ctx, conn, worker, log, in, fn) })
			}
		})
	}
	return wg.Wait, nil
}

// run executes one task: it serves the task's control command (cancel,
// answer, instruct), accepts the task, calls fn and reports the outcome.
func run(ctx context.Context, conn *bus.Conn, worker string, log *slog.Logger, in bus.Incoming[events.TaskInfo, events.Ack], fn Func) {
	info := in.Req
	log = log.With("task", info.ID, "kind", info.Kind)
	taskCtx, cancel := taskContext(ctx, info.Deadline)
	defer cancel()
	t := newTask(info, conn, worker)

	// Served before accepting, so a cancellation right after can't be lost.
	controls, err := bus.Serve(taskCtx, conn, events.ControlTask.With(worker, info.ID))
	if err != nil {
		in.Fail(err)
		return
	}
	var cancelled atomic.Bool
	go func() {
		for c := range controls {
			t.control(taskCtx, c, func() {
				cancelled.Store(true)
				cancel()
			})
		}
	}()
	if !accept(taskCtx, t, in, log) {
		return
	}
	if info.HeartbeatMS > 0 {
		go heartbeat(taskCtx, t, time.Duration(info.HeartbeatMS)*time.Millisecond)
	}

	result, err := safeCall(taskCtx, t, fn)
	cancel() // stops the heartbeat before the outcome is reported

	rctx, cancelReport := context.WithTimeout(context.Background(), reportTimeout)
	defer cancelReport()
	switch {
	case cancelled.Load():
		// The manager already recorded the cancellation.
		log.Debug("task cancelled")
	case err != nil && ctx.Err() != nil && events.Resumable(info.Kind) && !info.Sensitive:
		// Left running: a worker picks it up when DOGGIE is back.
		log.Debug("task left to be picked up")
	case err != nil:
		reportFailed(rctx, t, log, failReason(ctx, taskCtx, err))
	default:
		reportDone(rctx, t, log, result)
	}
}

// taskContext is the context a task runs in: cancelled with ctx, and at its
// deadline if it has one.
func taskContext(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
	if deadline.IsZero() {
		return context.WithCancel(ctx)
	}
	return context.WithDeadline(ctx, deadline)
}

// newTask is the task info describes, as its run on worker has it.
func newTask(info events.TaskInfo, conn *bus.Conn, worker string) *Task {
	t := &Task{
		TaskInfo: info, conn: conn, worker: worker, run: info.Claim,
		answers: make(chan string, 1), instructions: make(chan Instruction),
	}
	t.Claim = ""
	if len(info.State) > 0 {
		// A task picked up again keeps what it remembered until it
		// remembers something else.
		t.state.Store(&info.State)
	}
	return t
}

// control does what the manager tells the task, unless it is meant for
// another run. stop cancels the task.
func (t *Task) control(ctx context.Context, c bus.Incoming[events.TaskControl, events.Ack], stop func()) {
	// No answer: the run it is for gives it.
	if c.Req.Run != "" && c.Req.Run != t.run {
		return
	}
	switch c.Req.Action {
	case events.ControlCancel:
		stop()
		c.Reply(events.Ack{})
	case events.ControlAnswer:
		if err := t.deliver(c.Req.Answer); err != nil {
			c.Fail(err)
			return
		}
		c.Reply(events.Ack{})
	case events.ControlInstruct:
		// Apart, so a cancellation doesn't wait behind it.
		go func() {
			if err := t.instruct(ctx, c.Req.Instruction); err != nil {
				c.Fail(err)
				return
			}
			c.Reply(events.Ack{})
		}()
	default:
		c.Fail(fmt.Errorf("unknown control action %q", c.Req.Action))
	}
}

// accept takes the task from the manager and answers its run request. It
// reports whether the task is this run's to do.
func accept(ctx context.Context, t *Task, in bus.Incoming[events.TaskInfo, events.Ack], log *slog.Logger) bool {
	actx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()
	_, err := bus.RequestThroughOutages(actx, t.conn, events.WorkerAccept.With(t.worker), events.TaskClaim{TaskID: t.ID, Claim: t.run})
	if err != nil {
		// E.g. cancelled meanwhile, or taken by another worker.
		log.Debug("task not accepted", "err", err)
		in.Fail(err)
		return false
	}
	if err := in.Reply(events.Ack{}); err != nil {
		log.Warn("answer the run request", "err", err)
	}
	log.Debug("task accepted")
	return true
}

// failReason is why a task whose func returned err failed: ctx is the
// worker's, taskCtx the task's.
func failReason(ctx, taskCtx context.Context, err error) string {
	switch {
	case ctx.Err() != nil:
		return "worker stopped"
	case errors.Is(taskCtx.Err(), context.DeadlineExceeded):
		return "timed out"
	}
	return err.Error()
}

// reportDone tells the manager the task's result, or that it failed if the
// result can't be told.
func reportDone(ctx context.Context, t *Task, log *slog.Logger, result any) {
	raw, err := json.Marshal(result)
	if err != nil {
		reportFailed(ctx, t, log, fmt.Sprintf("encode result: %v", err))
		return
	}
	if _, err := bus.RequestThroughOutages(ctx, t.conn, events.WorkerDone.With(t.worker), events.TaskDoneData{TaskID: t.ID, Run: t.run, Result: raw}); err != nil {
		// E.g. a result too large: fail the task instead of leaving it
		// running until its timeout. If it is over, this fails too.
		log.Warn("report task done", "err", err)
		reportFailed(ctx, t, log, fmt.Sprintf("report the result (%d bytes): %v", len(raw), err))
	}
}

// heartbeat tells the manager the task is still being worked on, until ctx
// is cancelled.
func heartbeat(ctx context.Context, t *Task, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			bus.Emit(t.conn, events.TaskAlive.With(t.worker), events.TaskAliveData{TaskID: t.ID, Run: t.run})
		}
	}
}

// safeCall runs fn, turning a panic into an error so one buggy task cannot
// crash the component.
func safeCall(ctx context.Context, t *Task, fn Func) (result any, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("panic: %v", r)
		}
	}()
	return fn(ctx, t)
}

// reportFailed tells the manager the task failed for reason.
func reportFailed(ctx context.Context, t *Task, log *slog.Logger, reason string) {
	if _, err := bus.RequestThroughOutages(ctx, t.conn, events.WorkerFailed.With(t.worker), events.TaskFailedData{TaskID: t.ID, Run: t.run, Error: reason}); err != nil {
		log.Warn("report task failed", "err", err)
	}
}
