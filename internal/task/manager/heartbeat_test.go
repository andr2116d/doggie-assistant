package manager

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/andr2116d/doggie-assistant/internal/bus"
	"github.com/andr2116d/doggie-assistant/internal/bus/events"
	"github.com/andr2116d/doggie-assistant/internal/task/worker"
)

func fastBeats() Options {
	o := testOptions()
	o.HeartbeatInterval = 50 * time.Millisecond
	return o
}

func TestSilentWorkerFailsTheTask(t *testing.T) {
	h := newHarness(t, fastBeats(), nil)
	f := newFakeWorker(h)
	cancelled := make(chan string, 1)
	f.serveRuns("test.dies", func(in bus.Incoming[events.TaskInfo, events.Ack]) {
		if in.Req.HeartbeatMS != 50 {
			t.Errorf("run request HeartbeatMS = %d, want 50", in.Req.HeartbeatMS)
		}
		f.serveControl(in.Req.ID, func(c bus.Incoming[events.TaskControl, events.Ack]) {
			if c.Req.Action == events.ControlCancel {
				cancelled <- in.Req.ID
			}
			c.Reply(events.Ack{})
		})
		f.accept(in) // accepts, then dies: never beats again
	})

	id := h.mustStart(events.TaskSpec{Kind: "test.dies"})
	info := h.waitStatus(id, events.StatusFailed)
	if !strings.Contains(info.Error, "no heartbeat") {
		t.Errorf("Error = %q, want a heartbeat failure", info.Error)
	}
	if got := recv(t, cancelled, "the silent worker to be told to stop"); got != id {
		t.Errorf("cancelled %q, want %q", got, id)
	}
}

func TestBeatingWorkerStaysAlive(t *testing.T) {
	b := newBlocker()
	h := newHarness(t, fastBeats(), map[string]worker.Func{"test.block": b.run})
	id := h.mustStart(events.TaskSpec{Kind: "test.block"})
	recv(t, b.started, "task start")

	time.Sleep(500 * time.Millisecond) // 10 intervals, well past the tolerance
	if info := h.get(id); info.Status != events.StatusRunning {
		t.Fatalf("a worker that keeps beating lost its task: %s (%q)", info.Status, info.Error)
	}
}

func TestWaitingTaskStaysAlive(t *testing.T) {
	h := newHarness(t, fastBeats(), map[string]worker.Func{
		"test.ask": func(ctx context.Context, t *worker.Task) (any, error) {
			return t.Ask(ctx, "still there?")
		},
	})
	id := h.mustStart(events.TaskSpec{Kind: "test.ask"})
	h.waitQuestion(id, "still there?")
	time.Sleep(500 * time.Millisecond) // nobody answers for a while
	if info := h.get(id); info.Status != events.StatusWaitingInput {
		t.Fatalf("a task waiting for its user was failed: %s (%q)", info.Status, info.Error)
	}
}

// Beats from anyone but the task's worker don't keep it alive.
func TestOthersBeatsDontKeepATaskAlive(t *testing.T) {
	h := newHarness(t, fastBeats(), nil)
	f := newFakeWorker(h)
	f.serveRuns("test.dies", func(in bus.Incoming[events.TaskInfo, events.Ack]) {
		f.accept(in) // and dies
	})
	impostor := connect(t, h.srv, "impostor")
	id := h.mustStart(events.TaskSpec{Kind: "test.dies"})
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
				bus.Emit(impostor, events.TaskAlive.With(impostor.Identity()), events.TaskAliveData{TaskID: id})
			}
		}
	}()
	if info := h.waitStatus(id, events.StatusFailed); !strings.Contains(info.Error, "no heartbeat") {
		t.Errorf("Error = %q, want a heartbeat failure", info.Error)
	}
}

// A sign of life from the old worker while a task is being picked up
// doesn't have it offered twice: the second offer would replace the
// first one's claim, and the first one's answer would then fail the task.
func TestTaskBeingPickedUpIsOfferedOnce(t *testing.T) {
	h := newHarness(t, fastBeats(), nil)
	octx, stopOld := context.WithCancel(context.Background())
	defer stopOld()
	old := &fakeWorker{t: t, conn: connect(t, h.srv, "old-worker"), ctx: octx}
	accepted := make(chan string, 1)
	old.serveRuns(events.KindTimer.Name, func(in bus.Incoming[events.TaskInfo, events.Ack]) {
		old.accept(in)
		accepted <- in.Req.ID
	})
	id := h.mustStart(events.TaskSpec{Kind: events.KindTimer.Name, Input: []byte(`{"seconds":3600}`)})
	recv(t, accepted, "the old worker to take the timer")
	stopOld() // it takes no more tasks, and goes silent

	// It is picked up, with no worker of its kind to take it yet; then the
	// old worker beats once more, and goes silent again.
	time.Sleep(400 * time.Millisecond)
	bus.Emit(old.conn, events.TaskAlive.With(old.conn.Identity()), events.TaskAliveData{TaskID: id})
	time.Sleep(400 * time.Millisecond)

	offers := make(chan string, 8)
	fresh := newFakeWorker(h)
	fresh.serveRuns(events.KindTimer.Name, func(in bus.Incoming[events.TaskInfo, events.Ack]) {
		offers <- in.Req.Claim
		fresh.accept(in)
		for fresh.ctx.Err() == nil {
			bus.Emit(fresh.conn, events.TaskAlive.With(fresh.conn.Identity()), events.TaskAliveData{TaskID: in.Req.ID})
			time.Sleep(10 * time.Millisecond)
		}
	})
	recv(t, offers, "the timer to be offered")
	select {
	case <-offers:
		t.Fatal("the timer was offered twice")
	case <-time.After(600 * time.Millisecond):
	}
	if info := h.get(id); info.Status != events.StatusRunning || info.Worker != fresh.conn.Identity() {
		t.Fatalf("it is %s with %q (%q), want it running with the new worker", info.Status, info.Worker, info.Error)
	}
}
