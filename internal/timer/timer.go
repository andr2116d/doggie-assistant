// Package timer provides the timer task kind:
//
//	timer {"seconds": N, "label": "...", "sound": "..."}
//	timer {"at": "HH:MM", "label": "...", "sound": "..."}
//
// counts N seconds from the moment the task was asked for, or waits for
// the next time the owner's clock shows HH:MM, and ends, telling the sound
// it was asked to end with, if any. The task tells
// when it will end, so whoever shows it counts down alone. While it runs it
// can be told to count longer or shorter, to pause and to go on:
//
//	{"add_seconds": N}
//	{"pause": true}
//	{"resume": true}
package timer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/andr2116d/doggie-assistant/internal/bus"
	"github.com/andr2116d/doggie-assistant/internal/bus/events"
	"github.com/andr2116d/doggie-assistant/internal/task/worker"
)

// clockCheck is how often a timer looks at the clock. It doesn't sleep
// until its end in one go: a wait doesn't advance while the machine
// sleeps, and the timer would end late by as long as it slept.
const clockCheck = time.Second

// Timer is a worker component serving the timer task kind.
type Timer struct {
	conn *bus.Conn
	log  *slog.Logger
	// Shortened or replaced in tests.
	second time.Duration // one second of a timer
	check  time.Duration
	now    func() time.Time
	// loc is the owner's time zone, where a time of day is read.
	loc *time.Location
	// sounds are the names of the sounds a timer may end with.
	sounds []string
}

// New returns the timer worker. A timer may end with any of sounds, by
// name.
func New(conn *bus.Conn, log *slog.Logger, sounds []string) *Timer {
	return &Timer{conn: conn, log: log, second: time.Second, check: clockCheck, now: time.Now, loc: time.Local, sounds: sounds}
}

// Name implements supervisor.Component.
func (t *Timer) Name() string { return "timer" }

// Run implements supervisor.Component.
func (t *Timer) Run(ctx context.Context) error {
	return worker.Serve(ctx, t.conn, t.log, map[string]worker.Func{events.KindTimer.Name: t.count})
}

// count runs one timer: it waits until the task's time is over.
func (t *Timer) count(ctx context.Context, task *worker.Task) (any, error) {
	var in events.TimerResult
	if err := task.Input(&in); err != nil {
		return nil, err
	}
	in.LateS = 0 // told by the timer, never asked of it
	if utf8.RuneCountInString(in.Label) > events.MaxTimerLabel {
		return nil, fmt.Errorf("label must be at most %d characters", events.MaxTimerLabel)
	}
	// Before telling anything: once it runs, it can be told to change.
	instructions := task.Instructions()
	c, err := t.begin(ctx, task, &in)
	if err != nil {
		return nil, err
	}
	wait := time.NewTimer(0)
	defer wait.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case told := <-instructions:
			if err := c.follow(ctx, task, told); err != nil {
				return nil, err
			}
		case <-wait.C:
		}
		now := t.now()
		if c.paused > 0 {
			// Paused, it waits only for the latest it may end.
			until := c.latest.Sub(now)
			if until <= 0 {
				return nil, fmt.Errorf("it stayed paused until %s, the latest it could end, with %s left: start a new timer for the rest",
					t.clock(c.latest), c.paused.Round(time.Second))
			}
			wait.Reset(min(until, t.check))
			continue
		}
		left := c.ends.Sub(now)
		if left <= 0 {
			if -left >= lateAfter {
				in.LateS = int(-left / time.Second)
			}
			return in, nil
		}
		wait.Reset(min(left, t.check))
	}
}

// lateAfter is how long after its time a timer says it ended late: it was
// not running, or the machine slept.
const lateAfter = 10 * time.Second

// begin is the timer as it starts: counting from when it was asked for,
// which it tells, or, picked up after a restart, as it last told it was.
func (t *Timer) begin(ctx context.Context, task *worker.Task, in *events.TimerResult) (*count, error) {
	// From when it was asked for, not from when the worker got it.
	ends, err := t.end(in, task.CreatedAt)
	if err != nil {
		return nil, err
	}
	c := &count{timer: t, in: in, ends: ends, latest: task.Deadline.Add(-deadlineMargin)}
	var kept events.TimerResult
	resumed, err := task.Recall(&kept)
	if err != nil {
		return nil, err
	}
	// One interrupted before it told anything starts over.
	if !resumed || task.EndsAt.IsZero() && task.PausedS == 0 {
		// Once begun, it keeps its sound, even if the sound is gone by
		// its end: the bell stands in for it then.
		if in.Sound != "" && !slices.Contains(t.sounds, in.Sound) {
			return nil, fmt.Errorf("no sound is called %q: it can be %s", in.Sound, strings.Join(t.sounds, ", "))
		}
		if ends.After(c.latest) {
			return nil, fmt.Errorf("it would end after %s, the latest its time limit lets it", t.clock(c.latest))
		}
		return c, c.tell(ctx, task, *in)
	}
	c.ends, c.paused = task.EndsAt, time.Duration(task.PausedS)*time.Second
	if kept.Seconds > 0 {
		in.Seconds, in.At = kept.Seconds, kept.At
	}
	return c, nil
}

// tell reports the timer's state to the task manager, with result, what
// it would tell if it ended, kept for a restart.
func (c *count) tell(ctx context.Context, task *worker.Task, result events.TimerResult) error {
	if err := task.Remember(result); err != nil {
		return err
	}
	if c.paused > 0 {
		return task.Pause(ctx, c.paused)
	}
	return task.Expect(ctx, "", c.ends)
}

// count is a timer as it runs: counting until ends, or paused with some
// time left.
type count struct {
	timer *Timer
	// in is what the timer tells when it ends.
	in   *events.TimerResult
	ends time.Time
	// paused is the time left while the timer is paused, or 0.
	paused time.Duration
	// latest is when the timer must have ended, paused or not: just before
	// the task's deadline, so it fails with its own reason, not a timeout.
	latest time.Time
}

// deadlineMargin is how long before the task's deadline a timer ends
// itself, for its reason to reach the task manager first.
const deadlineMargin = 5 * time.Second

// clock is at as the owner's clock shows it.
func (t *Timer) clock(at time.Time) string { return at.In(t.loc).Format("15:04") }

// errNotTold means the task manager didn't take the timer's new state.
var errNotTold = errors.New("the task manager did not take the change")

// follow does what an instruction says and answers it: give the timer
// more or less time, pause it or let it go on. The task's new state is
// told within the instruction's time, so its sender sees it done; if it
// isn't, or the sender stopped waiting, the timer stays as it was and
// tells that again. It fails only when the task manager no longer takes
// the timer's state: the task is over.
func (c *count) follow(ctx context.Context, task *worker.Task, told worker.Instruction) error {
	next, result, err := c.change(told)
	if err != nil {
		told.Refuse(err)
		return nil
	}
	if err := next.tell(told.Context(), task, result); err != nil {
		told.Refuse(fmt.Errorf("the timer could not tell its change: %w", err))
		return c.retell(ctx, task)
	}
	if !told.Done() {
		return c.retell(ctx, task)
	}
	c.ends, c.paused, *c.in = next.ends, next.paused, result
	return nil
}

// retell tells the task manager the timer's state again, after a change it
// may have taken was given up.
func (c *count) retell(ctx context.Context, task *worker.Task) error {
	if err := c.tell(ctx, task, *c.in); err != nil {
		return fmt.Errorf("%w: %v", errNotTold, err)
	}
	return nil
}

// change is the timer as an instruction would leave it, and what it would
// tell when it ends, or why it can't follow the instruction.
func (c *count) change(told worker.Instruction) (count, events.TimerResult, error) {
	var how struct {
		AddSeconds int  `json:"add_seconds"`
		Pause      bool `json:"pause"`
		Resume     bool `json:"resume"`
	}
	if err := told.Decode(&how); err != nil {
		return count{}, events.TimerResult{}, err
	}
	// Only the tools check it against the schema: whatever else is told
	// must not be left half done.
	if (how.AddSeconds != 0 && (how.Pause || how.Resume)) || (how.Pause && how.Resume) {
		return count{}, events.TimerResult{}, errors.New("give one instruction at a time: add_seconds, pause or resume")
	}
	now := c.timer.now()
	next, result := *c, *c.in
	switch {
	case how.Pause && c.paused > 0:
		return count{}, events.TimerResult{}, errors.New("the timer is already paused")
	case how.Pause:
		if next.paused = c.ends.Sub(now); next.paused <= 0 {
			return count{}, events.TimerResult{}, errors.New("the timer is over")
		}
	case how.Resume && c.paused == 0:
		return count{}, events.TimerResult{}, errors.New("the timer is not paused")
	case how.Resume:
		// In UTC, as every other time of a task.
		next.ends, next.paused = now.Add(c.paused).UTC(), 0
	default:
		seconds, err := c.add(how.AddSeconds, now)
		if err != nil {
			return count{}, events.TimerResult{}, err
		}
		add := time.Duration(how.AddSeconds) * c.timer.second
		if c.paused > 0 {
			next.paused += add
		} else {
			next.ends = c.ends.Add(add)
		}
		// It no longer ends at the time of day it waited for, if it did.
		result.Seconds, result.At = seconds, ""
	}
	if next.paused == 0 && next.ends.After(c.latest) {
		return count{}, events.TimerResult{}, fmt.Errorf("it would end after %s, the latest it can: cancel it and start a new timer for the rest",
			c.timer.clock(c.latest))
	}
	return next, result, nil
}

// add checks that the timer can be given seconds more, or less if
// negative, and returns how long it will have counted in all. A timer
// can't end up over already, nor count longer than a timer may.
func (c *count) add(seconds int, now time.Time) (int, error) {
	// Compare in seconds: converting a huge value to a Duration overflows.
	max := int(events.MaxTimer / time.Second)
	if seconds == 0 || seconds < -max || seconds > max {
		return 0, fmt.Errorf("add_seconds must be between %d and %d, and not 0", -max, max)
	}
	left := c.paused
	if left == 0 {
		left = c.ends.Sub(now)
	}
	if left+time.Duration(seconds)*c.timer.second <= 0 {
		return 0, fmt.Errorf("the timer has only %s left: cancel it to end it now", left.Round(time.Second))
	}
	if c.in.Seconds+seconds > max {
		return 0, fmt.Errorf("a timer counts %s at most from when it was started", events.MaxTimer)
	}
	return c.in.Seconds + seconds, nil
}

// end is when a timer asked for at the time from ends. For a time of day,
// it also sets in.Seconds to how long that is.
func (t *Timer) end(in *events.TimerResult, from time.Time) (time.Time, error) {
	max := int(events.MaxTimer / time.Second)
	switch {
	case in.At != "" && in.Seconds != 0:
		return time.Time{}, errors.New("give seconds or at, not both")
	case in.At != "":
		hour, minute, ok := events.ParseClock(in.At)
		if !ok {
			return time.Time{}, fmt.Errorf("at must be a time of day like 19:30, not %q", in.At)
		}
		ends := nextClock(from.In(t.loc), hour, minute)
		// A time the clock has just shown is a whole day away, more than a
		// timer may count; so can be any on a day the clocks go back.
		if in.Seconds = int((ends.Sub(from) + time.Second - 1) / time.Second); in.Seconds > max {
			return time.Time{}, fmt.Errorf("%s is too far away: a timer waits %s at most", in.At, events.MaxTimer)
		}
		return ends, nil
	// Compare in seconds: converting a huge value to a Duration overflows.
	case in.Seconds < 1 || in.Seconds > max:
		return time.Time{}, fmt.Errorf("seconds must be between 1 and %d", max)
	}
	return from.Add(time.Duration(in.Seconds) * t.second), nil
}

// nextClock is the first time after from, in from's time zone, that the
// clock shows hour:minute.
func nextClock(from time.Time, hour, minute int) time.Time {
	y, m, d := from.Date()
	at := time.Date(y, m, d, hour, minute, 0, 0, from.Location())
	if !at.After(from) {
		at = time.Date(y, m, d+1, hour, minute, 0, 0, from.Location())
	}
	return at
}
