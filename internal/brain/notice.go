package brain

import (
	"context"
	"encoding/json"
	"strings"
	"time"
	"unicode"

	"github.com/andr2116d/doggie-assistant/internal/bus"
	"github.com/andr2116d/doggie-assistant/internal/bus/events"
	"github.com/andr2116d/doggie-assistant/prompts"
)

// A notice is something DOGGIE tells the user in fixed words, at once and
// without the LLM, because the moment matters more than the wording: that a
// timer ended. It is logged as a turn of its own, so the conversation keeps
// it and the LLM learns of it on its next turn.

// notice is what a notice says, and the sound it rings with, by name.
type notice struct {
	text, sound string
}

// noticeOf returns the notice for a task event, if it is told with fixed
// words: a timer that ended. Anything else is left to the LLM.
func (b *Brain) noticeOf(in events.TurnInput) (notice, bool) {
	t := in.Task
	if t == nil || t.Type != events.TaskDone.Type() || t.Kind != events.KindTimer.Name {
		return notice{}, false
	}
	var r events.TimerResult
	if json.Unmarshal(t.Result, &r) != nil || r.Seconds < 1 || r.Seconds > int(events.MaxTimer/time.Second) {
		return notice{}, false
	}
	n := notice{text: prompts.TimerOver(b.opts.Language, label(r.Label), time.Duration(r.Seconds)*time.Second), sound: b.opts.TimerSound}
	if r.At != "" {
		hour, minute, ok := events.ParseClock(r.At)
		if !ok {
			return notice{}, false
		}
		n.text = prompts.ClockReached(b.opts.Language, label(r.Label), hour, minute)
	}
	// A timer fails once its timeout passes, so it can't be later than
	// that; subtracting can't overflow as adding a huge late_s would.
	if r.LateS > 0 && r.LateS <= int(events.KindTimer.Timeout/time.Second)-r.Seconds {
		n.text += prompts.Late(b.opts.Language, time.Duration(r.LateS)*time.Second)
	}
	if r.Sound != "" {
		n.sound = r.Sound
	}
	return n, true
}

// label is a timer's label as it is said: on one line, without control
// characters and no longer than a label may be.
func label(s string) string {
	s = strings.Join(strings.FieldsFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}), " ")
	if r := []rune(s); len(r) > events.MaxTimerLabel {
		s = string(r[:events.MaxTimerLabel])
	}
	return s
}

// lateTurn is a notice told while its thread's turn was running.
type lateTurn struct {
	at  time.Time
	rec events.BrainTurnData
}

// tell says n to th's user now, even while a turn of the thread runs,
// and records it as the turn that answered in. The LLM hears of it on its
// next turn: one already running was written without knowing, so the
// notice goes after it.
func (b *Brain) tell(ctx context.Context, th *thread, in events.TurnInput, n notice) {
	job := turnJob{thread: th.id, channel: th.channel, inputs: []events.TurnInput{in}, started: time.Now()}
	rec := events.BrainTurnData{
		ThreadID: job.thread, Channel: job.channel, Inputs: loggable(job.inputs),
		Replies: []string{n.text}, Notice: true,
	}
	// Now, not once it is logged: a turn starting meanwhile must know.
	if th.busy {
		th.late = append(th.late, lateTurn{at: job.started, rec: rec})
	} else {
		b.recall(th, job.started, rec)
	}
	b.turns.Add(1)
	results := b.results
	go func() {
		defer b.turns.Done()
		logged := b.notify(job, rec, n.sound)
		b.do(ctx, results, func() { b.logged(th, logged, rec) })
	}()
}

// notify says a notice, ringing with sound, and logs its turn, returning
// where. It runs outside the Run loop and touches no brain state.
func (b *Brain) notify(job turnJob, rec events.BrainTurnData, sound string) bus.Meta {
	cause := job.inputs[0].EventID
	b.speak(job, events.SpeakData{Text: rec.Replies[0], Alert: true, Sound: sound}, cause)
	ctx, cancel := context.WithTimeout(context.Background(), publishTimeout)
	defer cancel()
	logged, err := bus.Publish(ctx, b.conn, events.BrainTurn, rec, bus.CausedBy(cause))
	if err != nil {
		b.log.Error("brain: could not record a notice", "thread", job.thread, "err", err)
	}
	return logged
}
