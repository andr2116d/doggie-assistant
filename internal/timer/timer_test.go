package timer

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andr2116d/doggie-assistant/internal/bus"
	"github.com/andr2116d/doggie-assistant/internal/bus/events"
	"github.com/andr2116d/doggie-assistant/internal/task/manager"
)

// setup runs a bus, the task manager and the timer worker as tune leaves
// it, and returns a client connection.
func setup(t *testing.T, tune func(*Timer)) *bus.Conn {
	t.Helper()
	h := newHarness(t)
	h.startManager()
	h.startTimer(tune)
	return h.ready()
}

// harness runs a bus on which the task manager and the timer worker can be
// started and stopped apart, as a restart does.
type harness struct {
	t   *testing.T
	srv *bus.Server
	log *slog.Logger
	// stopManager and stopTimer stop the one running and wait for it.
	stopManager, stopTimer func()
	client                 *bus.Conn
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv, err := bus.Start(context.Background(), bus.Options{
		Token: "t", StoreDir: t.TempDir(), MaxAge: time.Hour, MaxBytes: 64 << 20, Log: log,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)
	h := &harness{t: t, srv: srv, log: log}
	h.client, err = srv.Connect("client")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.client.Close() })
	return h
}

// start runs a component on its own connection and returns how to stop it.
func (h *harness) start(name string, run func(ctx context.Context, c *bus.Conn) error) func() {
	h.t.Helper()
	c, err := h.srv.Connect(name)
	if err != nil {
		h.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(ctx, c)
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			<-done
			c.Close()
		})
	}
	h.t.Cleanup(stop)
	return stop
}

func (h *harness) startManager() {
	h.stopManager = h.start("tasks", func(ctx context.Context, c *bus.Conn) error {
		opts := manager.DefaultOptions()
		opts.ResumeTimeout, opts.HeartbeatInterval = 2*time.Second, 100*time.Millisecond
		return manager.New(c, h.log, opts).Run(ctx)
	})
}

func (h *harness) startTimer(tune func(*Timer)) {
	h.stopTimer = h.start("timer", func(ctx context.Context, c *bus.Conn) error {
		tm := New(c, h.log, []string{"bell", "chime", "alarm", "rooster"})
		tune(tm)
		return tm.Run(ctx)
	})
}

// waitManager waits until the task manager answers.
func (h *harness) waitManager() {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rctx, rcancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		_, err := bus.Request(rctx, h.client, events.ListTasks, events.TaskListRequest{})
		rcancel()
		if err == nil {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("task manager not ready: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ready waits until both the manager and the timer worker answer, and
// returns a client connection.
func (h *harness) ready() *bus.Conn {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rctx, rcancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		_, err := bus.Request(rctx, h.client, events.StartTask, events.TaskSpec{Kind: "timer", Input: json.RawMessage(`{"seconds":0}`)})
		rcancel()
		if err == nil {
			return h.client
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("timer not ready: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// shortSeconds makes a timer's second last 20 ms.
func shortSeconds(tm *Timer) { tm.second, tm.check = 20*time.Millisecond, 5*time.Millisecond }

func start(t *testing.T, c *bus.Conn, input string) string {
	t.Helper()
	ref, err := bus.Request(context.Background(), c, events.StartTask, events.TaskSpec{
		Kind: "timer", Input: json.RawMessage(input), TimeoutS: int(events.KindTimer.Timeout / time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	return ref.TaskID
}

func get(t *testing.T, c *bus.Conn, id string) events.TaskInfo {
	t.Helper()
	info, err := bus.Request(context.Background(), c, events.GetTask, events.TaskRef{TaskID: id})
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// waitFor waits until the task passes ok.
func waitFor(t *testing.T, c *bus.Conn, id, what string, ok func(events.TaskInfo) bool) events.TaskInfo {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		info := get(t, c, id)
		if ok(info) {
			return info
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s is %s (%s), want %s", id, info.Status, info.Error, what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func is(status events.TaskStatus) func(events.TaskInfo) bool {
	return func(info events.TaskInfo) bool { return info.Status == status }
}

// A timer tells at once when it will end, counted from when it was asked
// for, and ends then, not before.
func TestTimerEndsWhenItsTimeIsOver(t *testing.T) {
	c := setup(t, shortSeconds)
	id := start(t, c, `{"seconds":5,"label":"té"}`)
	info := waitFor(t, c, id, "telling its end", func(info events.TaskInfo) bool { return !info.EndsAt.IsZero() })
	ends := info.CreatedAt.Add(5 * 20 * time.Millisecond)
	if info.Status != events.StatusRunning || !info.EndsAt.Equal(ends) {
		t.Errorf("the timer is %s and ends at %v, want it running until %v", info.Status, info.EndsAt, ends)
	}
	info = waitFor(t, c, id, "done", is(events.StatusDone))
	if info.UpdatedAt.Before(ends) {
		t.Errorf("the timer ended %s early", ends.Sub(info.UpdatedAt))
	}
	if string(info.Result) != `{"seconds":5,"label":"té"}` {
		t.Errorf("Result = %s", info.Result)
	}
}

// A timer asked to end with a sound tells it when it ends.
func TestTimerTellsItsSound(t *testing.T) {
	c := setup(t, shortSeconds)
	info := waitFor(t, c, start(t, c, `{"seconds":1,"sound":"rooster"}`), "done", is(events.StatusDone))
	if string(info.Result) != `{"seconds":1,"sound":"rooster"}` {
		t.Errorf("Result = %s, want its sound", info.Result)
	}
}

func TestTimerRejectsBadInput(t *testing.T) {
	c := setup(t, shortSeconds)
	long := `{"seconds":1,"label":"` + strings.Repeat("ñ", events.MaxTimerLabel+1) + `"}`
	// 9e18 s overflows time.Duration: the bound must be checked before converting.
	for _, input := range []string{``, `{}`, `{"seconds":0}`, `{"seconds":-3}`, `{"seconds":86341}`, `{"seconds":9000000000000000000}`, `{"seconds":"x"}`, long} {
		info := waitFor(t, c, start(t, c, input), "failed", is(events.StatusFailed))
		if info.Error == "" {
			t.Errorf("%s: failed without a reason", input)
		}
	}
	info := waitFor(t, c, start(t, c, `{"seconds":1,"sound":"gong"}`), "failed", is(events.StatusFailed))
	if !strings.Contains(info.Error, `no sound is called "gong": it can be bell, chime, alarm, rooster`) {
		t.Errorf("an unknown sound failed with %q, want the sounds it can be", info.Error)
	}
	// The longest label and time are fine.
	id := start(t, c, `{"seconds":86340,"label":"`+strings.Repeat("ñ", events.MaxTimerLabel)+`"}`)
	waitFor(t, c, id, "telling its end", func(info events.TaskInfo) bool { return !info.EndsAt.IsZero() })
}

func TestTimerIsCancelled(t *testing.T) {
	c := setup(t, func(*Timer) {})
	id := start(t, c, `{"seconds":3600}`)
	waitFor(t, c, id, "telling its end", func(info events.TaskInfo) bool { return !info.EndsAt.IsZero() })
	if _, err := bus.Request(context.Background(), c, events.CancelTask, events.TaskCancelRequest{TaskID: id}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, c, id, "cancelled", is(events.StatusCancelled))
}

// A timer follows the clock: when the machine sleeps its waits stand
// still, and on waking the timer ends at once if its time has passed.
func TestTimerEndsByTheClock(t *testing.T) {
	var slept atomic.Int64
	c := setup(t, func(tm *Timer) {
		tm.check = 5 * time.Millisecond
		tm.now = func() time.Time { return time.Now().Add(time.Duration(slept.Load())) }
	})
	id := start(t, c, `{"seconds":3600}`)
	waitFor(t, c, id, "telling its end", func(info events.TaskInfo) bool { return !info.EndsAt.IsZero() })
	slept.Store(int64(59 * time.Minute))
	time.Sleep(20 * time.Millisecond)
	if info := get(t, c, id); info.Status != events.StatusRunning {
		t.Fatalf("the timer is %s with a minute left", info.Status)
	}
	slept.Store(int64(time.Hour))
	waitFor(t, c, id, "done", is(events.StatusDone))
}

// A timer for a time of day ends the next time the owner's clock shows it,
// and tells how long that was.
func TestTimerWaitsForATimeOfDay(t *testing.T) {
	zone := time.FixedZone("-05", -5*3600)
	var ahead atomic.Int64
	c := setup(t, func(tm *Timer) {
		tm.check, tm.loc = 5*time.Millisecond, zone
		tm.now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
	})
	// Two hours from now on the owner's clock, to the minute.
	target := time.Now().In(zone).Add(2 * time.Hour).Truncate(time.Minute)
	id := start(t, c, `{"at":"`+target.Format("15:04")+`","label":"té"}`)
	info := waitFor(t, c, id, "telling its end", func(info events.TaskInfo) bool { return !info.EndsAt.IsZero() })
	if !info.EndsAt.Equal(target) {
		t.Fatalf("the timer ends at %v, want %v", info.EndsAt, target)
	}
	ahead.Store(int64(target.Sub(time.Now()) - time.Second))
	time.Sleep(20 * time.Millisecond)
	if info := get(t, c, id); info.Status != events.StatusRunning {
		t.Fatalf("the timer is %s before its time", info.Status)
	}
	ahead.Store(int64(2 * time.Hour))
	info = waitFor(t, c, id, "done", is(events.StatusDone))
	var r events.TimerResult
	if err := json.Unmarshal(info.Result, &r); err != nil {
		t.Fatal(err)
	}
	want := int((target.Sub(info.CreatedAt) + time.Second - 1) / time.Second)
	if r.At != target.Format("15:04") || r.Label != "té" || r.Seconds != want {
		t.Errorf("Result = %+v, want %d seconds until %s", r, want, target.Format("15:04"))
	}
}

func TestTimerRejectsBadTimesOfDay(t *testing.T) {
	c := setup(t, func(tm *Timer) { tm.loc = time.UTC })
	// The minute the clock shows now is a whole day away.
	now := time.Now().UTC().Format("15:04")
	for _, input := range []string{`{"at":"25:00"}`, `{"at":"7:5"}`, `{"at":"soon"}`, `{"at":"7:30","seconds":60}`, `{"at":"` + now + `"}`} {
		info := waitFor(t, c, start(t, c, input), "failed", is(events.StatusFailed))
		if info.Error == "" {
			t.Errorf("%s: failed without a reason", input)
		}
	}
}

func TestNextClock(t *testing.T) {
	zone := time.FixedZone("-05", -5*3600)
	from := time.Date(2026, 3, 10, 14, 30, 20, 0, zone)
	for _, tt := range []struct {
		hour, minute int
		want         time.Time
	}{
		{14, 31, time.Date(2026, 3, 10, 14, 31, 0, 0, zone)},
		{23, 59, time.Date(2026, 3, 10, 23, 59, 0, 0, zone)},
		{14, 30, time.Date(2026, 3, 11, 14, 30, 0, 0, zone)},
		{0, 0, time.Date(2026, 3, 11, 0, 0, 0, 0, zone)},
	} {
		if got := nextClock(from, tt.hour, tt.minute); !got.Equal(tt.want) {
			t.Errorf("nextClock(%d:%02d) = %v, want %v", tt.hour, tt.minute, got, tt.want)
		}
	}
	// On the last day of a month, the next day is in the next one.
	if got := nextClock(time.Date(2026, 1, 31, 9, 0, 0, 0, zone), 8, 0); !got.Equal(time.Date(2026, 2, 1, 8, 0, 0, 0, zone)) {
		t.Errorf("nextClock across a month = %v", got)
	}
}

func instruct(c *bus.Conn, id, instruction string) error {
	_, err := bus.Request(context.Background(), c, events.InstructTask, events.TaskInstruction{TaskID: id, Instruction: json.RawMessage(instruction)})
	return err
}

// A running timer is given more time and less, tells its new end at once,
// and ends then with the time it counted in all.
func TestTimerIsGivenMoreAndLessTime(t *testing.T) {
	var ahead atomic.Int64
	c := setup(t, func(tm *Timer) {
		tm.check = 5 * time.Millisecond
		tm.now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
	})
	id := start(t, c, `{"seconds":3600,"label":"pan"}`)
	created := waitFor(t, c, id, "telling its end", func(info events.TaskInfo) bool { return !info.EndsAt.IsZero() }).CreatedAt
	for _, step := range []struct {
		add  string
		want time.Duration
	}{{`{"add_seconds":600}`, 4200 * time.Second}, {`{"add_seconds":-1200}`, 3000 * time.Second}} {
		if err := instruct(c, id, step.add); err != nil {
			t.Fatalf("%s: %v", step.add, err)
		}
		// Already told when the instruction is answered.
		if info := get(t, c, id); !info.EndsAt.Equal(created.Add(step.want)) || info.Status != events.StatusRunning {
			t.Fatalf("%s: the timer is %s and ends %s after it started, want %s", step.add, info.Status, info.EndsAt.Sub(created), step.want)
		}
	}
	ahead.Store(int64(2999 * time.Second))
	time.Sleep(20 * time.Millisecond)
	if info := get(t, c, id); info.Status != events.StatusRunning {
		t.Fatalf("the timer is %s before its new end", info.Status)
	}
	ahead.Store(int64(3001 * time.Second))
	info := waitFor(t, c, id, "done", is(events.StatusDone))
	if string(info.Result) != `{"seconds":3000,"label":"pan"}` {
		t.Errorf("Result = %s", info.Result)
	}
	if err := instruct(c, id, `{"add_seconds":60}`); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Errorf("a timer that ended took an instruction: %v", err)
	}
}

// An instruction a timer can't follow is refused with its reason, and
// leaves the timer as it was.
func TestTimerRefusesWhatItCannotFollow(t *testing.T) {
	c := setup(t, func(*Timer) {})
	id := start(t, c, `{"seconds":3600}`)
	before := waitFor(t, c, id, "telling its end", func(info events.TaskInfo) bool { return !info.EndsAt.IsZero() })
	for instruction, want := range map[string]string{
		`{"add_seconds":0}`:                   "add_seconds must be",
		`{"add_seconds":-3600}`:               "has only",
		`{"add_seconds":-86340}`:              "has only",
		`{"add_seconds":82741}`:               "at most",
		`{"add_seconds":9000000000000000000}`: "",
		`{"add_seconds":"x"}`:                 "invalid instruction",
		`{"minutes":5}`:                       "add_seconds must be",
		`{"pause":true,"add_seconds":60}`:     "one instruction at a time",
		`{"pause":true,"resume":true}`:        "one instruction at a time",
		`[1]`:                                 "invalid instruction",
		`null`:                                "add_seconds must be",
		`"` + strings.Repeat("x", events.MaxInstruction) + `"`: "too long",
	} {
		if err := instruct(c, id, instruction); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%.40s: %v, want it refused with %q", instruction, err, want)
		}
	}
	if err := instruct(c, "t999", `{"add_seconds":60}`); err == nil {
		t.Error("an unknown task took an instruction")
	}
	if after := get(t, c, id); !after.EndsAt.Equal(before.EndsAt) || after.Status != events.StatusRunning {
		t.Errorf("a refused instruction changed the timer: %s until %v, was until %v", after.Status, after.EndsAt, before.EndsAt)
	}
	// The longest it may still count is fine.
	if err := instruct(c, id, `{"add_seconds":82740}`); err != nil {
		t.Errorf("up to the longest timer: %v", err)
	}
}

// A timer for a time of day that is moved no longer ends at that time, and
// doesn't say it did.
func TestMovedTimeOfDayIsATimeCounted(t *testing.T) {
	var ahead atomic.Int64
	zone := time.FixedZone("-05", -5*3600)
	c := setup(t, func(tm *Timer) {
		tm.check, tm.loc = 5*time.Millisecond, zone
		tm.now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
	})
	target := time.Now().In(zone).Add(2 * time.Hour).Truncate(time.Minute)
	id := start(t, c, `{"at":"`+target.Format("15:04")+`"}`)
	waitFor(t, c, id, "telling its end", func(info events.TaskInfo) bool { return !info.EndsAt.IsZero() })
	if err := instruct(c, id, `{"add_seconds":300}`); err != nil {
		t.Fatal(err)
	}
	if info := get(t, c, id); !info.EndsAt.Equal(target.Add(5 * time.Minute)) {
		t.Fatalf("the timer ends at %v, want %v", info.EndsAt, target.Add(5*time.Minute))
	}
	ahead.Store(int64(3 * time.Hour))
	info := waitFor(t, c, id, "done", is(events.StatusDone))
	var r events.TimerResult
	if err := json.Unmarshal(info.Result, &r); err != nil {
		t.Fatal(err)
	}
	want := int((target.Sub(info.CreatedAt)+time.Second-1)/time.Second) + 300
	if r.At != "" || r.Seconds != want {
		t.Errorf("Result = %+v, want %d seconds and no time of day", r, want)
	}
}

// A paused timer keeps the time it had left however long the pause lasts,
// tells it, and goes on from there.
func TestTimerPausesAndGoesOn(t *testing.T) {
	var ahead atomic.Int64
	c := setup(t, func(tm *Timer) {
		tm.check = 5 * time.Millisecond
		tm.now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
	})
	id := start(t, c, `{"seconds":3600,"label":"pan"}`)
	waitFor(t, c, id, "telling its end", func(info events.TaskInfo) bool { return !info.EndsAt.IsZero() })
	ahead.Store(int64(600 * time.Second))
	if err := instruct(c, id, `{"pause":true}`); err != nil {
		t.Fatal(err)
	}
	if info := get(t, c, id); info.PausedS < 2995 || info.PausedS > 3000 || !info.EndsAt.IsZero() || info.Status != events.StatusRunning {
		t.Fatalf("paused: %s with %d s left until %v, want some 3000 s and no end", info.Status, info.PausedS, info.EndsAt)
	}
	if err := instruct(c, id, `{"pause":true}`); err == nil || !strings.Contains(err.Error(), "already paused") {
		t.Errorf("paused twice: %v", err)
	}
	// The clock runs past its old end: it doesn't.
	ahead.Store(int64(5 * time.Hour))
	time.Sleep(30 * time.Millisecond)
	if info := get(t, c, id); info.Status != events.StatusRunning {
		t.Fatalf("the timer is %s while paused", info.Status)
	}
	// Time taken off while paused comes off what is left.
	if err := instruct(c, id, `{"add_seconds":-1000}`); err != nil {
		t.Fatal(err)
	}
	if info := get(t, c, id); info.PausedS < 1995 || info.PausedS > 2000 {
		t.Fatalf("paused with %d s left after taking 1000 off, want some 2000", info.PausedS)
	}
	if err := instruct(c, id, `{"add_seconds":-2000}`); err == nil || !strings.Contains(err.Error(), "has only") {
		t.Errorf("more taken off than is left: %v", err)
	}

	resumed := time.Now().Add(5 * time.Hour)
	if err := instruct(c, id, `{"resume":true}`); err != nil {
		t.Fatal(err)
	}
	info := get(t, c, id)
	if left := info.EndsAt.Sub(resumed); info.PausedS != 0 || left < 1990*time.Second || left > 2001*time.Second {
		t.Fatalf("going on: %d s left paused, ends in %s, want in some 2000 s", info.PausedS, left)
	}
	if err := instruct(c, id, `{"resume":true}`); err == nil || !strings.Contains(err.Error(), "not paused") {
		t.Errorf("resumed twice: %v", err)
	}
	ahead.Store(int64(5*time.Hour + 2001*time.Second))
	info = waitFor(t, c, id, "done", is(events.StatusDone))
	if string(info.Result) != `{"seconds":2600,"label":"pan"}` {
		t.Errorf("Result = %s, want the time it counted, without the pause", info.Result)
	}
}

// A timer takes instructions as soon as it runs, even before it has told
// when it ends.
func TestTimerTakesInstructionsFromItsStart(t *testing.T) {
	c := setup(t, func(*Timer) {})
	running, err := bus.Subscribe(context.Background(), c, events.TaskRunning)
	if err != nil {
		t.Fatal(err)
	}
	id := start(t, c, `{"seconds":3600}`)
	for ev := range running {
		if ev.Data.TaskID == id {
			break
		}
	}
	if err := instruct(c, id, `{"add_seconds":60}`); err != nil {
		t.Fatalf("an instruction right as it started: %v", err)
	}
}

// instructionWait is how long the worker library waits for a timer to
// answer an instruction.
const instructionWait = 3 * time.Second

// An instruction the timer can't tell in time leaves it as it was, as its
// sender is told.
func TestInstructionToldTooLateChangesNothing(t *testing.T) {
	var calls atomic.Int64
	var stall atomic.Bool
	c := setup(t, func(tm *Timer) {
		tm.check = time.Hour // the clock is read only for an instruction
		tm.now = func() time.Time {
			calls.Add(1)
			if stall.CompareAndSwap(true, false) {
				time.Sleep(instructionWait + 500*time.Millisecond)
			}
			return time.Now()
		}
	})
	id := start(t, c, `{"seconds":3600}`)
	before := waitFor(t, c, id, "telling its end", func(info events.TaskInfo) bool { return !info.EndsAt.IsZero() })
	for calls.Load() == 0 { // it read the clock once as it started
		time.Sleep(time.Millisecond)
	}
	stall.Store(true)
	if err := instruct(c, id, `{"add_seconds":600}`); err == nil || !strings.Contains(err.Error(), "nothing changed") {
		t.Fatalf("an instruction the timer took too long on: %v, want it told nothing changed", err)
	}
	// It goes on as it was, and still follows instructions.
	if err := instruct(c, id, `{"add_seconds":60}`); err != nil {
		t.Fatal(err)
	}
	if after := get(t, c, id); !after.EndsAt.Equal(before.EndsAt.Add(time.Minute)) {
		t.Errorf("it ends at %v, want %v: the late change was kept", after.EndsAt, before.EndsAt.Add(time.Minute))
	}
}

// A timer lasts at most until just before its task's deadline, paused or
// not: it says so, instead of failing as timed out.
func TestTimerEndsByItsDeadline(t *testing.T) {
	var ahead atomic.Int64
	c := setup(t, movedClock(&ahead))
	hour := `{"seconds":3600}`

	// Paused until the latest it may end, it fails saying why.
	paused := start(t, c, hour)
	waitFor(t, c, paused, "telling its end", toldItsEnd)
	if err := instruct(c, paused, `{"pause":true}`); err != nil {
		t.Fatal(err)
	}
	// Resumed or given more time, it may not end after then.
	resumed := start(t, c, hour)
	waitFor(t, c, resumed, "telling its end", toldItsEnd)
	if err := instruct(c, resumed, `{"pause":true}`); err != nil {
		t.Fatal(err)
	}
	// Never paused, it can't count past it; paused, it can be pushed there.
	given := start(t, c, `{"seconds":79200}`)
	waitFor(t, c, given, "telling its end", toldItsEnd)
	if err := instruct(c, given, `{"pause":true}`); err != nil {
		t.Fatal(err)
	}

	ahead.Store(int64(time.Hour))
	if err := instruct(c, given, `{"resume":true}`); err != nil {
		t.Fatalf("resumed in time: %v", err)
	}
	if err := instruct(c, given, `{"add_seconds":3600}`); err == nil || !strings.Contains(err.Error(), "the latest it can") {
		t.Errorf("given time past its deadline: %v, want it refused", err)
	}
	ahead.Store(int64(23*time.Hour + 30*time.Minute))
	if err := instruct(c, resumed, `{"resume":true}`); err == nil || !strings.Contains(err.Error(), "the latest it can") {
		t.Errorf("resumed past its deadline: %v, want it refused", err)
	}
	ahead.Store(int64(24 * time.Hour))
	info := waitFor(t, c, paused, "failed", is(events.StatusFailed))
	if !strings.Contains(info.Error, "stayed paused until") || !strings.Contains(info.Error, "1h0m0s left") {
		t.Errorf("failed with %q, want it to say it stayed paused", info.Error)
	}
}

// A timer that can't end within its task's time limit doesn't start.
func TestTimerLongerThanItsTimeLimitIsRefused(t *testing.T) {
	c := setup(t, func(*Timer) {})
	ref, err := bus.Request(context.Background(), c, events.StartTask, events.TaskSpec{
		Kind: "timer", Input: json.RawMessage(`{"seconds":60}`), TimeoutS: 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	info := waitFor(t, c, ref.TaskID, "failed", is(events.StatusFailed))
	if !strings.Contains(info.Error, "the latest its time limit lets it") {
		t.Errorf("failed with %q, want it refused for its time limit", info.Error)
	}
}
