// Package manager is the task manager component: the source of truth for the
// state of every task.
//
// It serves the task commands (start, cancel, answer, instruct, list, get), dispatches
// each task to a worker of its kind, takes the reports of the worker that
// accepted it, enforces timeouts and cancels subtasks with their parent. It
// is the only one that publishes task events, so they are logged in the
// order it applied them. On start it rebuilds its state from the event log
// and fails the tasks a restart interrupted, or has a worker pick up those
// of a kind that can go on.
//
// The tasks are shared among shards, actors that run apart, one per CPU by
// default: a task and its subtasks always belong to the same one. The
// manager gives out task IDs and hands every request to the shard that owns
// its task. Slow work (round trips to workers) runs in goroutines that send
// their outcome back to the shard as a closure.
package manager

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andr2116d/doggie-assistant/internal/bus"
	"github.com/andr2116d/doggie-assistant/internal/bus/events"
	"github.com/andr2116d/doggie-assistant/internal/task"
)

// controlTimeout bounds round trips to a worker (cancel, answer, instruct).
const controlTimeout = 5 * time.Second

// List limits: the reply must fit in one NATS message (1 MB by default).
const (
	defaultListLimit = 100
	maxListLimit     = 500
)

// maxShards bounds the shards the default makes on a machine with many CPUs.
const maxShards = 16

// Options configures the manager.
type Options struct {
	// DefaultTimeout applies to tasks that don't set their own.
	DefaultTimeout time.Duration
	// MaxTimeout caps the timeout a task may ask for. It must not exceed
	// Retention, so a running task is always within the recovery window.
	MaxTimeout time.Duration
	// DispatchTimeout bounds how long a worker may take to accept a task.
	DispatchTimeout time.Duration
	// ResumeTimeout bounds how long, on start, the manager looks for a
	// worker to pick up a task a restart interrupted: workers start at the
	// same time as the manager.
	ResumeTimeout time.Duration
	// Retention is how long finished tasks are kept, and how far back the
	// event log is read on start.
	Retention time.Duration
	// HeartbeatInterval is how often workers report each running task. A
	// task silent for heartbeatTolerance intervals fails: its worker died.
	HeartbeatInterval time.Duration
	// Shards is how many actors share the tasks. Zero means one per CPU, up
	// to 16.
	Shards int
}

// heartbeatTolerance is how many heartbeat intervals a task may miss before
// its worker is considered dead.
const heartbeatTolerance = 3

// DefaultOptions returns production settings.
func DefaultOptions() Options {
	return Options{
		DefaultTimeout:    10 * time.Minute,
		MaxTimeout:        24 * time.Hour,
		DispatchTimeout:   10 * time.Second,
		ResumeTimeout:     30 * time.Second,
		Retention:         24 * time.Hour,
		HeartbeatInterval: 5 * time.Second,
		Shards:            min(runtime.GOMAXPROCS(0), maxShards),
	}
}

// Manager is the task manager component.
type Manager struct {
	conn *bus.Conn
	log  *slog.Logger
	opts Options

	// State of the current run.
	shards []*shard
	next   atomic.Int64 // the number of the last task ID given out
	mu     sync.RWMutex
	routes map[string]*shard // the shard that owns each task
}

// maxResult bounds a task's result: the task.done that carries it must fit
// in one message, with room for the envelope.
const maxResult = 900 << 10

// withDefaults fills zero fields with the defaults and keeps MaxTimeout
// within Retention.
func (o Options) withDefaults() Options {
	d := DefaultOptions()
	if o.DefaultTimeout <= 0 {
		o.DefaultTimeout = d.DefaultTimeout
	}
	if o.MaxTimeout <= 0 {
		o.MaxTimeout = d.MaxTimeout
	}
	if o.DispatchTimeout <= 0 {
		o.DispatchTimeout = d.DispatchTimeout
	}
	if o.ResumeTimeout <= 0 {
		o.ResumeTimeout = d.ResumeTimeout
	}
	if o.Retention <= 0 {
		o.Retention = d.Retention
	}
	if o.HeartbeatInterval <= 0 {
		o.HeartbeatInterval = d.HeartbeatInterval
	}
	if o.Shards <= 0 {
		o.Shards = d.Shards
	}
	o.MaxTimeout = min(o.MaxTimeout, o.Retention)
	o.DefaultTimeout = min(o.DefaultTimeout, o.MaxTimeout)
	return o
}

// New returns a task manager publishing and serving on conn. Zero fields in
// opts take their default value.
func New(conn *bus.Conn, log *slog.Logger, opts Options) *Manager {
	return &Manager{conn: conn, log: log, opts: opts.withDefaults()}
}

// Name implements supervisor.Component.
func (m *Manager) Name() string { return "tasks" }

// Run implements supervisor.Component. Each run starts from a clean state,
// rebuilt from the event log, so a run restarted by the supervisor doesn't
// mix in stale state.
func (m *Manager) Run(ctx context.Context) error {
	m.reset()
	// Only the manager publishes task events, so the log holds them all.
	logged, err := m.recover(ctx)
	if err != nil {
		return err
	}

	var wg sync.WaitGroup
	defer wg.Wait()
	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	if err := m.startShards(runCtx, &wg, logged); err != nil {
		return err
	}
	r, err := m.serve(runCtx)
	if err != nil {
		return err
	}
	// Workers can report now: the tasks a restart caught running that can
	// go on are offered to them.
	for _, s := range m.shards {
		s.do(runCtx, func() { s.resumeInterrupted(runCtx) })
	}
	m.handle(runCtx, &wg, r)
	<-ctx.Done()
	return ctx.Err()
}

// reset drops the state of an earlier run.
func (m *Manager) reset() {
	m.mu.Lock()
	m.routes = make(map[string]*shard)
	m.shards = make([]*shard, m.opts.Shards)
	for i := range m.shards {
		m.shards[i] = newShard(m)
	}
	m.mu.Unlock()
	m.next.Store(0)
}

// startShards runs every shard on wg with its logged events, and returns
// once all of them rebuilt their tasks.
func (m *Manager) startShards(ctx context.Context, wg *sync.WaitGroup, logged map[*shard][]bus.Envelope) error {
	type counts struct{ tasks, interrupted int }
	ready := make(chan counts, len(m.shards))
	for _, s := range m.shards {
		wg.Go(func() {
			s.run(ctx, logged[s], func(tasks, interrupted int) { ready <- counts{tasks, interrupted} })
		})
	}
	var total counts
	for range m.shards {
		select {
		case c := <-ready:
			total.tasks += c.tasks
			total.interrupted += c.interrupted
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	m.log.Info("tasks recovered", "tasks", total.tasks, "interrupted", total.interrupted, "next_id", m.next.Load()+1, "shards", len(m.shards))
	return nil
}

// requests are the commands and signals the manager serves, as they come.
type requests struct {
	starts        <-chan bus.Incoming[events.TaskSpec, events.TaskRef]
	cancels       <-chan bus.Incoming[events.TaskCancelRequest, events.Ack]
	directCancels <-chan bus.Incoming[events.TaskCancelRequest, events.Ack]
	answers       <-chan bus.Incoming[events.TaskAnswer, events.Ack]
	instructions  <-chan bus.Incoming[events.TaskInstruction, events.Ack]
	lists         <-chan bus.Incoming[events.TaskListRequest, events.TaskList]
	gets          <-chan bus.Incoming[events.TaskRef, events.TaskInfo]
	// From workers, each under its own name, which the bus enforces.
	accepts    <-chan bus.Incoming[events.TaskClaim, events.Ack]
	progresses <-chan bus.Incoming[events.TaskProgressData, events.Ack]
	asks       <-chan bus.Incoming[events.TaskNeedsInputData, events.Ack]
	dones      <-chan bus.Incoming[events.TaskDoneData, events.Ack]
	failures   <-chan bus.Incoming[events.TaskFailedData, events.Ack]
	beats      <-chan bus.SignalUnder[events.TaskAliveData]
}

// serve starts serving every request until ctx is cancelled.
func (m *Manager) serve(ctx context.Context) (r requests, err error) {
	if r.starts, err = bus.Serve(ctx, m.conn, events.StartTask); err != nil {
		return r, err
	}
	if r.cancels, err = bus.Serve(ctx, m.conn, events.CancelTask); err != nil {
		return r, err
	}
	if r.directCancels, err = bus.ServeUnder(ctx, m.conn, events.CancelTaskFrom); err != nil {
		return r, err
	}
	if r.answers, err = bus.Serve(ctx, m.conn, events.AnswerTask); err != nil {
		return r, err
	}
	if r.instructions, err = bus.Serve(ctx, m.conn, events.InstructTask); err != nil {
		return r, err
	}
	if r.lists, err = bus.Serve(ctx, m.conn, events.ListTasks); err != nil {
		return r, err
	}
	if r.gets, err = bus.Serve(ctx, m.conn, events.GetTask); err != nil {
		return r, err
	}
	if r.accepts, err = bus.ServeUnder(ctx, m.conn, events.WorkerAccept); err != nil {
		return r, err
	}
	if r.progresses, err = bus.ServeUnder(ctx, m.conn, events.WorkerProgress); err != nil {
		return r, err
	}
	if r.asks, err = bus.ServeUnder(ctx, m.conn, events.WorkerAsk); err != nil {
		return r, err
	}
	if r.dones, err = bus.ServeUnder(ctx, m.conn, events.WorkerDone); err != nil {
		return r, err
	}
	if r.failures, err = bus.ServeUnder(ctx, m.conn, events.WorkerFailed); err != nil {
		return r, err
	}
	r.beats, err = bus.SubscribeSignalUnder(ctx, m.conn, events.TaskAlive)
	return r, err
}

// handle hands out the requests on wg until ctx is cancelled. Requests of
// each kind are handed out in the order they came, so those about one task
// reach its shard in order.
func (m *Manager) handle(ctx context.Context, wg *sync.WaitGroup, r requests) {
	wg.Go(func() {
		for in := range r.starts {
			m.start(ctx, in)
		}
	})
	wg.Go(func() {
		for in := range r.lists {
			m.list(ctx, in)
		}
	})
	wg.Go(func() {
		for b := range r.beats {
			// A beat is soon followed by another: one a busy shard has no
			// room for is dropped, rather than holding up the others'.
			if s := m.owner(b.Data.TaskID); s != nil {
				s.tryDo(func() { s.beat(b.Data.TaskID, b.Under, b.Data.Run) })
			}
		}
	})
	wg.Go(func() {
		routed(ctx, m, r.cancels, taskOf, func(s *shard, in bus.Incoming[events.TaskCancelRequest, events.Ack]) {
			s.cancel(ctx, in, "")
		})
	})
	wg.Go(func() {
		routed(ctx, m, r.directCancels, taskOf, func(s *shard, in bus.Incoming[events.TaskCancelRequest, events.Ack]) {
			if !events.ValidChannel(in.Under()) {
				in.Fail(fmt.Errorf("invalid channel %q", in.Under()))
				return
			}
			s.cancel(ctx, in, in.Under())
		})
	})
	m.handleRouted(ctx, wg, r)
}

// handleRouted hands each request about a task to the shard that owns it.
func (m *Manager) handleRouted(ctx context.Context, wg *sync.WaitGroup, r requests) {
	wg.Go(func() {
		routed(ctx, m, r.answers, func(r events.TaskAnswer) string { return r.TaskID }, func(s *shard, in bus.Incoming[events.TaskAnswer, events.Ack]) {
			s.answer(ctx, in)
		})
	})
	wg.Go(func() {
		routed(ctx, m, r.instructions, func(r events.TaskInstruction) string { return r.TaskID }, func(s *shard, in bus.Incoming[events.TaskInstruction, events.Ack]) {
			s.instruct(ctx, in)
		})
	})
	wg.Go(func() {
		routed(ctx, m, r.gets, func(r events.TaskRef) string { return r.TaskID }, (*shard).get)
	})
	wg.Go(func() {
		routed(ctx, m, r.accepts, func(r events.TaskClaim) string { return r.TaskID }, func(s *shard, in bus.Incoming[events.TaskClaim, events.Ack]) {
			s.accept(ctx, in)
		})
	})
	wg.Go(func() {
		routed(ctx, m, r.progresses, func(r events.TaskProgressData) string { return r.TaskID }, func(s *shard, in bus.Incoming[events.TaskProgressData, events.Ack]) {
			s.progress(ctx, in)
		})
	})
	wg.Go(func() {
		routed(ctx, m, r.asks, func(r events.TaskNeedsInputData) string { return r.TaskID }, func(s *shard, in bus.Incoming[events.TaskNeedsInputData, events.Ack]) {
			s.ask(ctx, in)
		})
	})
	wg.Go(func() {
		routed(ctx, m, r.dones, func(r events.TaskDoneData) string { return r.TaskID }, func(s *shard, in bus.Incoming[events.TaskDoneData, events.Ack]) {
			s.done(ctx, in)
		})
	})
	wg.Go(func() {
		routed(ctx, m, r.failures, func(r events.TaskFailedData) string { return r.TaskID }, func(s *shard, in bus.Incoming[events.TaskFailedData, events.Ack]) {
			s.failed(ctx, in)
		})
	})
}

func taskOf(r events.TaskCancelRequest) string { return r.TaskID }

// routed hands each request on ch to the shard that owns its task, as told
// by id. A request about an unknown task fails at once.
func routed[Req, Resp any](ctx context.Context, m *Manager, ch <-chan bus.Incoming[Req, Resp], id func(Req) string, handle func(*shard, bus.Incoming[Req, Resp])) {
	for in := range ch {
		s := m.owner(id(in.Req))
		if s == nil {
			in.Fail(fmt.Errorf("unknown task %q", id(in.Req)))
			continue
		}
		s.do(ctx, func() { handle(s, in) })
	}
}

// recover reads the tasks of the retention window from the event log, and
// returns each shard's events. It also routes their tasks and sets where
// IDs go on.
func (m *Manager) recover(ctx context.Context) (map[*shard][]bus.Envelope, error) {
	history, err := bus.History(ctx, m.conn, time.Now().Add(-m.opts.Retention), "task.>")
	if err != nil {
		return nil, fmt.Errorf("tasks: recover: %w", err)
	}
	logged := make(map[*shard][]bus.Envelope)
	for _, env := range history {
		if s := m.ownerOfLogged(env); s != nil {
			logged[s] = append(logged[s], env)
		}
	}
	// IDs must never be reused, even when the last task is older than the
	// recovery window: continue from the newest task in the whole log.
	last, ok, err := bus.LastEvent(ctx, m.conn, events.TaskCreated)
	if err != nil {
		return nil, fmt.Errorf("tasks: recover: %w", err)
	}
	if n, valid := idNumber(last.Data.ID); ok && valid && int64(n) > m.next.Load() {
		m.next.Store(int64(n))
	}
	return logged, nil
}

// ownerOfLogged returns the shard of a logged event's task, routing the
// task when the event creates it. It returns nil for an event about no
// known task.
func (m *Manager) ownerOfLogged(env bus.Envelope) *shard {
	if env.Type != events.TaskCreated.Type() {
		id, err := task.EventTaskID(env)
		if err != nil {
			return nil
		}
		return m.owner(id)
	}
	ev, err := bus.Decode(env, events.TaskCreated)
	if err != nil {
		m.log.Warn("ignoring task event", "type", env.Type, "err", err)
		return nil
	}
	id := ev.Data.ID
	if s := m.owner(id); s != nil {
		return s
	}
	n, _ := idNumber(id)
	if int64(n) > m.next.Load() {
		m.next.Store(int64(n))
	}
	s := m.owner(ev.Data.ParentID)
	if s == nil {
		s = m.shardFor(n)
	}
	m.setRoute(id, s)
	return s
}

// start gives a new task its ID and hands it to its shard: its parent's, or
// one chosen by its number.
func (m *Manager) start(ctx context.Context, in bus.Incoming[events.TaskSpec, events.TaskRef]) {
	var s *shard
	if parent := in.Req.ParentID; parent != "" {
		if s = m.owner(parent); s == nil {
			in.Fail(fmt.Errorf("unknown task %q", parent))
			return
		}
	}
	n := int(m.next.Add(1))
	if s == nil {
		s = m.shardFor(n)
	}
	id := "t" + strconv.Itoa(n)
	m.setRoute(id, s)
	s.do(ctx, func() { s.start(ctx, in, id) })
}

// list answers task.list with the tasks of every shard.
func (m *Manager) list(ctx context.Context, in bus.Incoming[events.TaskListRequest, events.TaskList]) {
	var all []events.TaskInfo
	for _, s := range m.shards {
		got := make(chan []events.TaskInfo, 1)
		s.do(ctx, func() { got <- s.infos(in.Req.ActiveOnly) })
		select {
		case infos := <-got:
			all = append(all, infos...)
		case <-ctx.Done():
			return
		}
	}
	in.Reply(listOf(all, in.Req.Limit))
}

// listOf returns the most recent of tasks, at most limit (or the default),
// oldest first.
func listOf(tasks []events.TaskInfo, limit int) events.TaskList {
	if limit <= 0 {
		limit = defaultListLimit
	}
	limit = min(limit, maxListLimit)
	slices.SortFunc(tasks, func(a, b events.TaskInfo) int {
		na, _ := idNumber(a.ID)
		nb, _ := idNumber(b.ID)
		return na - nb
	})
	out := events.TaskList{Tasks: tasks, Total: len(tasks)}
	if len(tasks) > limit {
		out.Tasks = tasks[len(tasks)-limit:]
	}
	if out.Tasks == nil {
		out.Tasks = []events.TaskInfo{}
	}
	return out
}

// shardFor is the shard of a root task numbered n.
func (m *Manager) shardFor(n int) *shard {
	return m.shards[max(n, 0)%len(m.shards)]
}

// owner returns the shard that owns task id, or nil.
func (m *Manager) owner(id string) *shard {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.routes[id]
}

func (m *Manager) setRoute(id string, s *shard) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.routes[id] = s
}

// forget drops a task the shard no longer has.
func (m *Manager) forget(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.routes, id)
}

// idNumber parses the number of a task ID such as "t7".
func idNumber(id string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimPrefix(id, "t"))
	return n, err == nil && strings.HasPrefix(id, "t")
}
