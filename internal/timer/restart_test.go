package timer

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andr2116d/doggie-assistant/internal/bus"
	"github.com/andr2116d/doggie-assistant/internal/bus/events"
)

// movedClock makes a timer's clock run ahead of the real one by what ahead
// holds.
func movedClock(ahead *atomic.Int64) func(*Timer) {
	return func(tm *Timer) {
		tm.check = 5 * time.Millisecond
		tm.now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load())) }
	}
}

func toldItsEnd(info events.TaskInfo) bool { return !info.EndsAt.IsZero() }

// restart stops what stop says and starts the task manager again, then
// run, if any, as the timer worker. It returns when the manager answers.
func (h *harness) restart(stop []func(), run func(*Timer)) (at time.Time) {
	h.t.Helper()
	for _, f := range stop {
		f()
	}
	at = time.Now()
	h.startManager()
	if run != nil {
		h.startTimer(run)
	}
	h.waitManager()
	return at
}

// pickedUp waits until a worker takes the task again after the restart at
// the given time.
func (h *harness) pickedUp(id string, restarted time.Time) events.TaskInfo {
	h.t.Helper()
	return waitFor(h.t, h.client, id, "picked up", func(info events.TaskInfo) bool { return info.UpdatedAt.After(restarted) })
}

// A timer goes on after DOGGIE restarts: it ends when it said it would,
// with the time given to it before, and still takes instructions.
func TestTimerGoesOnAfterARestart(t *testing.T) {
	var ahead atomic.Int64
	h := newHarness(t)
	h.startManager()
	h.startTimer(movedClock(&ahead))
	c := h.ready()
	id := start(t, c, `{"seconds":3600,"label":"pan"}`)
	waitFor(t, c, id, "telling its end", toldItsEnd)
	if err := instruct(c, id, `{"add_seconds":600}`); err != nil {
		t.Fatal(err)
	}
	before := get(t, c, id)

	at := h.restart([]func(){h.stopTimer, h.stopManager}, movedClock(&ahead))
	after := h.pickedUp(id, at)
	if after.Status != events.StatusRunning || !after.EndsAt.Equal(before.EndsAt) || !after.Deadline.Equal(before.Deadline) {
		t.Fatalf("after the restart it is %s until %v (deadline %v), want it running until %v (deadline %v)",
			after.Status, after.EndsAt, after.Deadline, before.EndsAt, before.Deadline)
	}
	if err := instruct(c, id, `{"add_seconds":-200}`); err != nil {
		t.Fatalf("an instruction after the restart: %v", err)
	}
	ahead.Store(int64(4001 * time.Second))
	info := waitFor(t, c, id, "done", is(events.StatusDone))
	if string(info.Result) != `{"seconds":4000,"label":"pan"}` {
		t.Errorf("Result = %s", info.Result)
	}
}

// A paused timer is still paused after a restart, with the time it had
// left, and goes on when told.
func TestPausedTimerStaysPausedAfterARestart(t *testing.T) {
	h := newHarness(t)
	h.startManager()
	h.startTimer(func(*Timer) {})
	c := h.ready()
	id := start(t, c, `{"seconds":3600}`)
	waitFor(t, c, id, "telling its end", toldItsEnd)
	if err := instruct(c, id, `{"pause":true}`); err != nil {
		t.Fatal(err)
	}
	before := get(t, c, id)

	at := h.restart([]func(){h.stopTimer, h.stopManager}, func(*Timer) {})
	after := h.pickedUp(id, at)
	if after.Status != events.StatusRunning || after.PausedS != before.PausedS || !after.EndsAt.IsZero() {
		t.Fatalf("after the restart it is %s, paused with %d s left until %v, want %d s and no end",
			after.Status, after.PausedS, after.EndsAt, before.PausedS)
	}
	resumed := time.Now()
	if err := instruct(c, id, `{"resume":true}`); err != nil {
		t.Fatal(err)
	}
	want := time.Duration(before.PausedS) * time.Second
	if left := get(t, c, id).EndsAt.Sub(resumed); left < want-time.Second || left > want+time.Second {
		t.Errorf("it goes on with %s left, want %s", left, want)
	}
}

// A timer whose time passed while DOGGIE was off ends at once on its
// return, and says how late.
func TestTimerThatEndedWhileOffSaysItIsLate(t *testing.T) {
	var ahead atomic.Int64
	h := newHarness(t)
	h.startManager()
	h.startTimer(movedClock(&ahead))
	c := h.ready()
	id := start(t, c, `{"seconds":600,"label":"té"}`)
	waitFor(t, c, id, "telling its end", toldItsEnd)
	h.stopTimer()
	h.stopManager()
	ahead.Store(int64(20 * time.Minute))
	h.restart(nil, movedClock(&ahead))
	info := waitFor(t, c, id, "done", is(events.StatusDone))
	var r events.TimerResult
	if err := json.Unmarshal(info.Result, &r); err != nil {
		t.Fatal(err)
	}
	if r.Seconds != 600 || r.Label != "té" || r.LateS < 595 || r.LateS > 605 {
		t.Errorf("Result = %+v, want it some 600 s late", r)
	}
}

// When only the task manager restarts, the worker still counting is
// stopped before the timer is picked up: it never runs twice.
func TestTimerIsNotCountedTwiceWhenOnlyTheManagerRestarts(t *testing.T) {
	var ahead atomic.Int64
	h := newHarness(t)
	h.startManager()
	h.startTimer(movedClock(&ahead))
	c := h.ready()
	id := start(t, c, `{"seconds":3600}`)
	waitFor(t, c, id, "telling its end", toldItsEnd)
	h.pickedUp(id, h.restart([]func(){h.stopManager}, nil))

	// A worker left counting would take the instruction too, and tell so.
	told, err := bus.Subscribe(context.Background(), c, events.TaskProgress)
	if err != nil {
		t.Fatal(err)
	}
	if err := instruct(c, id, `{"add_seconds":600}`); err != nil {
		t.Fatal(err)
	}
	times := 0
	for quiet := time.After(300 * time.Millisecond); ; {
		select {
		case ev := <-told:
			if ev.Data.TaskID == id {
				times++
			}
			continue
		case <-quiet:
		}
		break
	}
	if times != 1 {
		t.Errorf("the timer told its new end %d times, want once: is it counted twice?", times)
	}
	ahead.Store(int64(4201 * time.Second))
	waitFor(t, c, id, "done", is(events.StatusDone))
}

// With no worker back in time, or for a sensitive timer, whose input is
// not kept, the timer fails as interrupted.
func TestTimerThatCannotBePickedUpFails(t *testing.T) {
	h := newHarness(t)
	h.startManager()
	h.startTimer(func(*Timer) {})
	c := h.ready()
	id := start(t, c, `{"seconds":3600}`)
	ref, err := bus.Request(context.Background(), c, events.StartTask, events.TaskSpec{
		Kind: "timer", Sensitive: true, Input: json.RawMessage(`{"seconds":3600}`), TimeoutS: 86400,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range []string{id, ref.TaskID} {
		waitFor(t, c, task, "telling its end", toldItsEnd)
	}
	h.restart([]func(){h.stopTimer, h.stopManager}, nil)
	for _, task := range []string{ref.TaskID, id} {
		info := waitFor(t, c, task, "failed", is(events.StatusFailed))
		// The sensitive one's worker already said it stopped.
		if !strings.Contains(info.Error, "interrupted") && !(task == ref.TaskID && info.Error == "worker stopped") {
			t.Errorf("%s failed with %q, want it interrupted", task, info.Error)
		}
	}
}

// When only the timer worker restarts, the task manager misses its signs
// of life and has the new one pick the timer up.
func TestTimerGoesOnWhenOnlyItsWorkerRestarts(t *testing.T) {
	h := newHarness(t)
	h.startManager()
	h.startTimer(func(*Timer) {})
	c := h.ready()
	id := start(t, c, `{"seconds":3600}`)
	before := waitFor(t, c, id, "telling its end", toldItsEnd)
	h.stopTimer()
	at := time.Now()
	h.startTimer(func(*Timer) {})
	after := h.pickedUp(id, at)
	if after.Status != events.StatusRunning || !after.EndsAt.Equal(before.EndsAt) {
		t.Fatalf("it is %s until %v, want it running until %v", after.Status, after.EndsAt, before.EndsAt)
	}
	if err := instruct(c, id, `{"add_seconds":60}`); err != nil {
		t.Errorf("an instruction to its new worker: %v", err)
	}
}
