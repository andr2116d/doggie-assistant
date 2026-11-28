package manager

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/andr2116d/doggie-assistant/internal/bus"
	"github.com/andr2116d/doggie-assistant/internal/bus/events"
	"github.com/andr2116d/doggie-assistant/internal/task"
)

// shard is an actor that owns some of the tasks: a task and its subtasks
// always belong to the same shard, so a cancellation cascades within it, and
// every event of a task is published in the order the shard applied it.
// Shards run apart, so a busy one doesn't hold the others up.
type shard struct {
	m    *Manager
	conn *bus.Conn
	log  *slog.Logger
	opts Options

	tasks     map[string]*task.Task
	timers    map[string]*time.Timer
	timeouts  chan string
	inbox     chan func()          // work for the shard: requests and outcomes
	answering map[string]bool      // tasks with an answer being delivered
	lastBeat  map[string]time.Time // last sign of life of each active task
	claims    map[string]string    // what each task being dispatched is accepted with
	runs      map[string]string    // the claim of the run that has each task
	resuming  map[string]bool      // tasks a worker is picking up after a restart
	// interrupted are the tasks a restart caught running that can go on,
	// until the manager can take a worker's reports.
	interrupted []*task.Task
}

// inboxSize lets the manager hand a shard work without waiting for it.
const inboxSize = 256

func newShard(m *Manager) *shard {
	return &shard{
		m: m, conn: m.conn, log: m.log, opts: m.opts,
		tasks:     make(map[string]*task.Task),
		timers:    make(map[string]*time.Timer),
		timeouts:  make(chan string),
		inbox:     make(chan func(), inboxSize),
		answering: make(map[string]bool),
		lastBeat:  make(map[string]time.Time),
		claims:    make(map[string]string),
		runs:      make(map[string]string),
		resuming:  make(map[string]bool),
	}
}

// run rebuilds the shard's tasks from their logged events, fails the ones a
// restart interrupted unless they can go on, tells ready how many it
// failed, and then serves until ctx is cancelled.
func (s *shard) run(ctx context.Context, logged []bus.Envelope, ready func(tasks, interrupted int)) {
	defer s.stopTimers()
	for _, env := range logged {
		s.apply(env)
	}
	interrupted := 0
	for _, t := range s.sorted() {
		if t.Status().Terminal() {
			continue
		}
		if resumable(t.Info()) {
			s.interrupted = append(s.interrupted, t)
			continue
		}
		s.fail(ctx, t, interruptedReason)
		// The worker may still be running it (e.g. only the manager
		// restarted): ask it to stop.
		s.controlWorker(ctx, t, events.TaskControl{Action: events.ControlCancel, Reason: "interrupted"})
		interrupted++
	}
	ready(len(s.tasks), interrupted)

	prune := time.NewTicker(time.Hour)
	defer prune.Stop()
	liveness := time.NewTicker(s.opts.HeartbeatInterval)
	defer liveness.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case fn := <-s.inbox:
			fn()
		case <-liveness.C:
			s.checkLiveness(ctx)
		case id := <-s.timeouts:
			s.timeout(ctx, id)
		case <-prune.C:
			s.prune()
		}
	}
}

// get answers task.get.
func (s *shard) get(in bus.Incoming[events.TaskRef, events.TaskInfo]) {
	if t, err := s.lookup(in.Req.TaskID); err != nil {
		in.Fail(err)
	} else {
		in.Reply(shown(t))
	}
}

// shown is t as anyone asking about it sees it: its state is for the
// worker that picks it up only.
func shown(t *task.Task) events.TaskInfo {
	info := t.Info()
	info.State = nil
	return info
}

// infos returns a snapshot of the shard's tasks.
func (s *shard) infos(activeOnly bool) []events.TaskInfo {
	var out []events.TaskInfo
	for _, t := range s.tasks {
		if !activeOnly || !t.Status().Terminal() {
			out = append(out, shown(t))
		}
	}
	return out
}

// apply folds one logged event into the state.
func (s *shard) apply(env bus.Envelope) {
	if env.Type == events.TaskCreated.Type() {
		ev, err := bus.Decode(env, events.TaskCreated)
		if err != nil {
			s.log.Warn("ignoring task event", "type", env.Type, "err", err)
			return
		}
		if _, exists := s.tasks[ev.Data.ID]; exists {
			return
		}
		t := task.FromInfo(ev.Data)
		s.tasks[t.ID()] = t
		return
	}

	id, err := task.EventTaskID(env)
	if err != nil {
		s.log.Warn("ignoring task event", "type", env.Type, "err", err)
		return
	}
	t, ok := s.tasks[id]
	if !ok {
		s.log.Debug("ignoring event for unknown task", "type", env.Type, "task", id)
		return
	}
	if err := t.Apply(env); err != nil {
		// An event that doesn't fit the task's state changes nothing.
		s.log.Debug("ignoring task event", "type", env.Type, "task", id, "err", err)
	}
}

func (s *shard) fail(ctx context.Context, t *task.Task, reason string) {
	if err := t.Fail(reason, time.Now().UTC()); err != nil {
		return
	}
	publish(ctx, s, events.TaskFailed, events.TaskFailedData{TaskID: t.ID(), Error: reason})
	s.finished(ctx, t, "")
}

// finished cleans up after a task ended and cancels its active subtasks if
// it did not succeed. channel is where a person cancelled it directly, if
// they did.
func (s *shard) finished(ctx context.Context, t *task.Task, channel string) {
	if timer, ok := s.timers[t.ID()]; ok {
		timer.Stop()
		delete(s.timers, t.ID())
	}
	delete(s.lastBeat, t.ID())
	if t.Status() == events.StatusDone {
		return
	}
	for _, child := range s.sorted() {
		if child.Info().ParentID == t.ID() && !child.Status().Terminal() {
			s.cancelTask(ctx, child, fmt.Sprintf("parent task %s %s", t.ID(), t.Status()), channel)
		}
	}
}

// tryDo runs fn in the shard if it has room for it now, and reports
// whether it will.
func (s *shard) tryDo(fn func()) bool {
	select {
	case s.inbox <- fn:
		return true
	default:
		return false
	}
}

// do runs fn in the shard, unless the run is over.
func (s *shard) do(ctx context.Context, fn func()) {
	select {
	case s.inbox <- fn:
	case <-ctx.Done():
	}
}

// publish logs failures instead of returning them: the state change already
// happened, and an unlogged event only costs observers a notification.
func publish[T any](ctx context.Context, s *shard, subj bus.Subject[T], data T) {
	if _, err := bus.Publish(ctx, s.conn, subj, data); err != nil && ctx.Err() == nil {
		s.log.Warn("publish task event", "type", subj.Type(), "err", err)
	}
}

func (s *shard) lookup(id string) (*task.Task, error) {
	t, ok := s.tasks[id]
	if !ok {
		return nil, fmt.Errorf("unknown task %q", id)
	}
	return t, nil
}

// prune forgets finished tasks older than the retention period.
func (s *shard) prune() {
	cutoff := time.Now().Add(-s.opts.Retention)
	for id, t := range s.tasks {
		if t.Status().Terminal() && t.Info().UpdatedAt.Before(cutoff) {
			delete(s.tasks, id)
			delete(s.runs, id)
			s.m.forget(id)
		}
	}
}

// sorted returns the tasks in creation order.
func (s *shard) sorted() []*task.Task {
	out := make([]*task.Task, 0, len(s.tasks))
	for _, t := range s.tasks {
		out = append(out, t)
	}
	sortByID(out)
	return out
}

// sortByID puts tasks in creation order.
func sortByID(tasks []*task.Task) {
	slices.SortFunc(tasks, func(a, b *task.Task) int {
		na, _ := idNumber(a.ID())
		nb, _ := idNumber(b.ID())
		return na - nb
	})
}
