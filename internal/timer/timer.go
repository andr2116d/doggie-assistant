// Package timer provides the timer task kind:
//
//	timer {"seconds": N, "label": "..."}
//	timer {"at": "HH:MM", "label": "..."}
//
// counts N seconds from the moment the task was asked for, or waits for
// the next time the owner's clock shows HH:MM, and ends. The task tells
// when it will end, so whoever shows it counts down alone. While it runs it
// can be told to count longer or shorter:
//
//	{"add_seconds": N}
package timer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
}

// New returns the timer worker.
func New(conn *bus.Conn, log *slog.Logger) *Timer {
	return &Timer{conn: conn, log: log, second: time.Second, check: clockCheck, now: time.Now, loc: time.Local}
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
	if utf8.RuneCountInString(in.Label) > events.MaxTimerLabel {
		return nil, fmt.Errorf("label must be at most %d characters", events.MaxTimerLabel)
	}
	// From when it was asked for, not from when the worker got it.
	ends, err := t.end(&in, task.CreatedAt)
	if err != nil {
		return nil, err
	}
	if err := task.Expect(ctx, "", ends); err != nil {
		return nil, err
	}
	wait := time.NewTimer(0)
	defer wait.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case told := <-task.Instructions():
			moved, err := t.move(told, &in, ends)
			if err != nil {
				told.Refuse(err)
				continue
			}
			// Told before the sender hears it was done: it looks next.
			if err := task.Expect(ctx, "", moved); err != nil {
				told.Refuse(err)
				return nil, err
			}
			ends = moved
			told.Done()
		case <-wait.C:
		}
		left := ends.Sub(t.now())
		if left <= 0 {
			return in, nil
		}
		wait.Reset(min(left, t.check))
	}
}

// move follows an instruction to give a timer more or less time: it
// returns its new end and updates in, which no longer waits for a time of
// day. It fails if the timer would be over already or count too long.
func (t *Timer) move(told worker.Instruction, in *events.TimerResult, ends time.Time) (time.Time, error) {
	var how struct {
		AddSeconds int `json:"add_seconds"`
	}
	if err := told.Decode(&how); err != nil {
		return time.Time{}, err
	}
	// Compare in seconds: converting a huge value to a Duration overflows.
	max := int(events.MaxTimer / time.Second)
	if how.AddSeconds == 0 || how.AddSeconds < -max || how.AddSeconds > max {
		return time.Time{}, fmt.Errorf("add_seconds must be between %d and %d, and not 0", -max, max)
	}
	moved := ends.Add(time.Duration(how.AddSeconds) * t.second)
	if left := ends.Sub(t.now()); !moved.After(t.now()) {
		return time.Time{}, fmt.Errorf("the timer has only %s left: cancel it to end it now", left.Round(time.Second))
	}
	if in.Seconds+how.AddSeconds > max {
		return time.Time{}, fmt.Errorf("a timer counts %s at most from when it was started", events.MaxTimer)
	}
	in.Seconds, in.At = in.Seconds+how.AddSeconds, ""
	return moved, nil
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
