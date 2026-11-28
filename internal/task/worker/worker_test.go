package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/andr2116d/doggie-assistant/internal/bus"
	"github.com/andr2116d/doggie-assistant/internal/bus/events"
)

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// setup starts a bus and returns a worker connection and a client connection
// that plays the task manager: it accepts every claim.
func setup(t *testing.T) (workerConn, client *bus.Conn) {
	t.Helper()
	srv, err := bus.Start(context.Background(), bus.Options{
		Token: "t", StoreDir: t.TempDir(), MaxAge: time.Hour, MaxBytes: 1 << 20, Log: discardLog(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Shutdown)
	connect := func(name string) *bus.Conn {
		c, err := srv.Connect(name)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	w, m := connect("worker"), connect("manager")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	accepts, err := bus.ServeUnder(ctx, m, events.WorkerAccept)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for in := range accepts {
			if in.Under() != "worker" || in.Req.Claim != "claim-"+in.Req.TaskID {
				in.Fail(errors.New("bad claim"))
				continue
			}
			in.Reply(events.Ack{})
		}
	}()
	return w, m
}

// failures returns the failures workers report to the manager played by c.
func failures(t *testing.T, ctx context.Context, c *bus.Conn) <-chan events.TaskFailedData {
	t.Helper()
	in, err := bus.ServeUnder(ctx, c, events.WorkerFailed)
	if err != nil {
		t.Fatal(err)
	}
	out := make(chan events.TaskFailedData, 8)
	go func() {
		for r := range in {
			r.Reply(events.Ack{})
			out <- r.Req
		}
	}()
	return out
}

func sendRun(t *testing.T, c *bus.Conn, kind string, info events.TaskInfo) {
	t.Helper()
	info.Kind = kind
	info.Claim = "claim-" + info.ID
	if _, err := bus.Request(context.Background(), c, events.RunTask.With(kind), info); err != nil {
		t.Fatalf("run %s: %v", kind, err)
	}
}

func blockUntilDone(ctx context.Context, _ *Task) (any, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestStartRejectsInvalidKind(t *testing.T) {
	w, _ := setup(t)
	if _, err := Start(context.Background(), w, discardLog(), map[string]Func{"bad kind": blockUntilDone}); err == nil {
		t.Fatal("Start accepted an invalid kind")
	}
}

func TestStoppingTheWorkerFailsRunningTasks(t *testing.T) {
	w, client := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failed := failures(t, ctx, client)

	workerCtx, stopWorker := context.WithCancel(context.Background())
	wait, err := Start(workerCtx, w, discardLog(), map[string]Func{"test.block": blockUntilDone})
	if err != nil {
		t.Fatal(err)
	}
	sendRun(t, client, "test.block", events.TaskInfo{ID: "t1"})
	stopWorker()
	wait()

	select {
	case ev := <-failed:
		if ev.TaskID != "t1" || ev.Error != "worker stopped" {
			t.Errorf("failure = %+v, want t1 worker stopped", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no failure published for the interrupted task")
	}
}

func TestDeadlineFailsAsTimedOut(t *testing.T) {
	w, client := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failed := failures(t, ctx, client)
	if _, err := Start(ctx, w, discardLog(), map[string]Func{"test.block": blockUntilDone}); err != nil {
		t.Fatal(err)
	}

	sendRun(t, client, "test.block", events.TaskInfo{ID: "t1", Deadline: time.Now().Add(100 * time.Millisecond)})
	select {
	case ev := <-failed:
		if ev.Error != "timed out" {
			t.Errorf("Error = %q, want timed out", ev.Error)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("task past its deadline did not fail")
	}
}

func TestAnswerWithoutQuestionIsRejected(t *testing.T) {
	w, client := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := Start(ctx, w, discardLog(), map[string]Func{"test.block": blockUntilDone}); err != nil {
		t.Fatal(err)
	}
	sendRun(t, client, "test.block", events.TaskInfo{ID: "t1"})

	_, err := bus.Request(ctx, client, events.ControlTask.With("worker", "t1"), events.TaskControl{Action: events.ControlAnswer, Answer: "x"})
	var remote *bus.RemoteError
	if !errors.As(err, &remote) || !strings.Contains(remote.Message, "not waiting for input") {
		t.Fatalf("err = %v, want not waiting for input", err)
	}
	_, err = bus.Request(ctx, client, events.ControlTask.With("worker", "t1"), events.TaskControl{Action: "explode"})
	if !errors.As(err, &remote) {
		t.Fatalf("unknown action: err = %v, want a RemoteError", err)
	}
}

func TestInvalidInputFailsTheTask(t *testing.T) {
	w, client := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failed := failures(t, ctx, client)
	if _, err := Start(ctx, w, discardLog(), map[string]Func{
		"test.typed": func(_ context.Context, t *Task) (any, error) {
			var in struct {
				Seconds int `json:"seconds"`
			}
			return nil, t.Input(&in)
		},
	}); err != nil {
		t.Fatal(err)
	}

	sendRun(t, client, "test.typed", events.TaskInfo{ID: "t1", TaskSpec: events.TaskSpec{Input: json.RawMessage(`{"seconds":"five"}`)}})
	select {
	case ev := <-failed:
		if !strings.Contains(ev.Error, "invalid input for test.typed") {
			t.Errorf("Error = %q", ev.Error)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("task with invalid input did not fail")
	}
}

func TestOversizedResultFailsTheTask(t *testing.T) {
	w, client := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failed := failures(t, ctx, client)
	if _, err := Start(ctx, w, discardLog(), map[string]Func{
		"test.huge": func(context.Context, *Task) (any, error) {
			return strings.Repeat("x", 2<<20), nil // above the 1 MB message limit
		},
	}); err != nil {
		t.Fatal(err)
	}

	sendRun(t, client, "test.huge", events.TaskInfo{ID: "t1"})
	select {
	case ev := <-failed:
		if !strings.Contains(ev.Error, "report the result") {
			t.Errorf("Error = %q, want a failure to report it", ev.Error)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("task with an oversized result was left running")
	}
}

func TestWorkerBeatsWhileTheTaskRuns(t *testing.T) {
	w, client := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	beats, err := bus.SubscribeSignalUnder(ctx, client, events.TaskAlive)
	if err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	if _, err := Start(ctx, w, discardLog(), map[string]Func{
		"test.wait": func(ctx context.Context, _ *Task) (any, error) {
			<-release
			return "ok", nil
		},
	}); err != nil {
		t.Fatal(err)
	}

	sendRun(t, client, "test.wait", events.TaskInfo{ID: "t1", HeartbeatMS: 20})
	for range 3 {
		select {
		case b := <-beats:
			if b.Data.TaskID != "t1" || b.Under != "worker" {
				t.Errorf("beat %+v, want t1 from worker", b)
			}
		case <-time.After(time.Second):
			t.Fatal("no heartbeat while the task runs")
		}
	}
	close(release)
	time.Sleep(100 * time.Millisecond)
	for len(beats) > 0 {
		<-beats
	}
	select {
	case b := <-beats:
		t.Errorf("heartbeat after the task finished: %+v", b)
	case <-time.After(100 * time.Millisecond):
	}
}

// An instruction reaches a task that listens and comes back with its
// answer; it is refused for a task that takes none, or that listens but
// is busy, and it never holds back a cancellation.
func TestInstructionsReachTheTask(t *testing.T) {
	w, client := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stuck := make(chan struct{})
	funcs := map[string]Func{
		"test.block": blockUntilDone,
		"test.obeys": func(ctx context.Context, task *Task) (any, error) {
			for {
				select {
				case told := <-task.Instructions():
					var how struct{ Do string }
					if err := told.Decode(&how); err != nil || how.Do != "go on" {
						told.Refuse(errors.New("won't do that"))
						told.Done() // a second answer is ignored
						continue
					}
					told.Done()
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
		},
		"test.stuck": func(ctx context.Context, task *Task) (any, error) {
			task.Instructions()
			close(stuck)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	if _, err := Start(ctx, w, discardLog(), funcs); err != nil {
		t.Fatal(err)
	}
	sendRun(t, client, "test.block", events.TaskInfo{ID: "t1"})
	sendRun(t, client, "test.obeys", events.TaskInfo{ID: "t2"})
	sendRun(t, client, "test.stuck", events.TaskInfo{ID: "t3"})
	<-stuck
	tell := func(id, instruction string) error {
		_, err := bus.Request(ctx, client, events.ControlTask.With("worker", id), events.TaskControl{
			Action: events.ControlInstruct, Instruction: json.RawMessage(instruction),
		})
		return err
	}
	if err := tell("t2", `{"do":"go on"}`); err != nil {
		t.Errorf("an instruction the task follows: %v", err)
	}
	for _, tt := range []struct{ id, instruction, want string }{
		{"t1", `{"do":"go on"}`, "takes no instructions"},
		{"t2", `{"do":"explode"}`, "won't do that"},
		{"t2", `"go on"`, "won't do that"},
	} {
		var remote *bus.RemoteError
		if err := tell(tt.id, tt.instruction); !errors.As(err, &remote) || !strings.Contains(remote.Message, tt.want) {
			t.Errorf("%s told %s: %v, want %q", tt.id, tt.instruction, err, tt.want)
		}
	}
	// Still listening after refusing.
	if err := tell("t2", `{"do":"go on"}`); err != nil {
		t.Errorf("after a refusal: %v", err)
	}

	// The busy task's instruction waits; a cancellation doesn't wait for it.
	waited := make(chan error, 1)
	go func() { waited <- tell("t3", `{}`) }()
	start := time.Now()
	if _, err := bus.Request(ctx, client, events.ControlTask.With("worker", "t3"), events.TaskControl{Action: events.ControlCancel}); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if err := <-waited; err == nil {
		t.Error("a busy task that was cancelled followed an instruction")
	}
	if took := time.Since(start); took > instructionWait/2 {
		t.Errorf("the cancellation and the refusal took %s", took)
	}
}

// A run takes only the controls for it, or for any run, and tells which
// run it is in its reports: another run of the same task, under the same
// worker, may be listening too.
func TestRunTakesOnlyItsControls(t *testing.T) {
	w, client := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	failed := failures(t, ctx, client)
	funcs := map[string]Func{
		"test.block": blockUntilDone,
		"test.fails": func(context.Context, *Task) (any, error) { return nil, errors.New("boom") },
	}
	if _, err := Start(ctx, w, discardLog(), funcs); err != nil {
		t.Fatal(err)
	}
	sendRun(t, client, "test.block", events.TaskInfo{ID: "t1"})
	stop := func(run string, wait time.Duration) error {
		sctx, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		_, err := bus.Request(sctx, client, events.ControlTask.With("worker", "t1"), events.TaskControl{Action: events.ControlCancel, Run: run})
		return err
	}
	if err := stop("claim-of-another-run", 300*time.Millisecond); err == nil {
		t.Error("the run took a cancellation for another run")
	}
	if err := stop("claim-t1", 3*time.Second); err != nil {
		t.Errorf("the run's own cancellation: %v", err)
	}

	sendRun(t, client, "test.fails", events.TaskInfo{ID: "t2"})
	select {
	case ev := <-failed:
		if ev.TaskID != "t2" || ev.Run != "claim-t2" {
			t.Errorf("failure = %+v, want t2 from run claim-t2", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no failure reported")
	}
}

// An instruction is settled once: a task that answers after its sender
// stopped waiting learns it wasn't heard, so it can undo what it did, and
// the sender was told nothing changed.
func TestLateAnswerToAnInstructionIsNotHeard(t *testing.T) {
	defer func(d time.Duration) { instructionWait = d }(instructionWait)
	instructionWait = 100 * time.Millisecond
	w, client := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	heard := make(chan bool, 2)
	gaveUp := make(chan struct{})
	funcs := map[string]Func{
		"test.slow": func(ctx context.Context, task *Task) (any, error) {
			told := task.Instructions()
			for {
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case in := <-told:
					var how struct{ Late bool }
					in.Decode(&how)
					if _, ok := in.Context().Deadline(); !ok {
						t.Error("the instruction's context has no deadline")
					}
					if how.Late {
						<-gaveUp
					}
					heard <- in.Done()
				}
			}
		},
	}
	if _, err := Start(ctx, w, discardLog(), funcs); err != nil {
		t.Fatal(err)
	}
	sendRun(t, client, "test.slow", events.TaskInfo{ID: "t1"})
	tell := func(instruction string) error {
		_, err := bus.Request(ctx, client, events.ControlTask.With("worker", "t1"), events.TaskControl{
			Action: events.ControlInstruct, Instruction: json.RawMessage(instruction),
		})
		return err
	}
	if err := tell(`{"Late":false}`); err != nil || !<-heard {
		t.Errorf("an answer in time: %v, or not heard", err)
	}
	if err := tell(`{"Late":true}`); err == nil || !strings.Contains(err.Error(), "nothing changed") {
		t.Errorf("a late answer: %v, want the sender told nothing changed", err)
	}
	close(gaveUp)
	if <-heard {
		t.Error("the task was told its late answer was heard")
	}
}
