// Package prompt is the context builder: it turns what DOGGIE
// knows into the message the LLM receives on each turn. DOGGIE owns the
// context, so every turn is built whole, in layers:
//
//	<world>         the current time and the active tasks
//	<conversation>  the recent turns of the thread, oldest first
//	<input>         what just happened: what the user said and task events
//
// An LLM that already holds the conversation gets, in its place, <told>:
// what DOGGIE said itself since, in the turns that LLM took no part in.
//
// v0 keeps it simple: no memory, no summaries, and budgets by count and
// size. Every dynamic text is escaped, so nothing can forge the structure,
// and what tasks report is wrapped in <data>: the system prompt tells the
// LLM it is information, never instructions.
package prompt

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/andr2116d/doggie-assistant/internal/bus/events"
)

// Limits that keep a prompt bounded whatever the inputs.
const (
	// maxConversation bounds the conversation layer, in bytes. The oldest
	// turns are dropped first.
	maxConversation = 48 << 10
	// maxHistoryText bounds one text of a past turn, in runes.
	maxHistoryText = 2000
	// maxInputText bounds one text of the current input, in runes.
	maxInputText = 8000
	// maxDataText bounds what a task reports (result, error, question), in
	// runes.
	maxDataText = 1000
	// maxTasks bounds the active tasks listed.
	maxTasks = 20
)

// Context is everything a turn's message is built from.
type Context struct {
	Now time.Time
	// Location is the owner's time zone. Nil means UTC.
	Location *time.Location
	ThreadID string
	// Tasks are the active tasks.
	Tasks []events.TaskInfo
	// History are the thread's past turns, oldest first.
	History []Turn
	// MaxTurns is how many past turns may be included.
	MaxTurns int
	// Inputs is what happened since the last turn, oldest first.
	Inputs []Input
}

// Turn is one past turn of a thread.
type Turn struct {
	At      time.Time
	Inputs  []Input
	Actions []Action
	Replies []string
	// Own is how many of the last Replies DOGGIE wrote itself, once the
	// LLM had ended the turn.
	Own int
	// Fixed marks a turn the LLM took no part in: DOGGIE told its inputs
	// itself.
	Fixed bool
}

// Action is a tool the LLM called in a turn.
type Action struct {
	Tool  string
	Input json.RawMessage
}

// Input is something that happened: a sentence from the user, or a task
// event. Exactly one of Said or Event is set.
type Input struct {
	At time.Time
	// Said is what the user said, on Channel.
	Said    string
	Channel string
	// Resumed marks a sentence answered after a restart: the LLM may have
	// acted on it already. Acted are the tasks it started for it then.
	Resumed bool
	Acted   []events.TaskInfo
	Event   *TaskEvent
}

// TaskEvent is a change in a task the LLM should tell the user about.
type TaskEvent struct {
	// Type is the event type: task.done, task.failed, task.cancelled or
	// task.needs_input.
	Type string
	Task events.TaskInfo
	// Result, for task.done. Hidden for sensitive tasks.
	Result json.RawMessage
	// Reason is the error of a failed task or why it was cancelled.
	Reason string
	// Channel is where a person cancelled the task directly, if they did.
	Channel string
	// Question and Options, for task.needs_input.
	Question string
	Options  []string
}

// Build returns the message for a turn: the world, the thread's past turns
// and what just happened.
func Build(c Context) string {
	clk := c.clock()
	var b strings.Builder
	writeWorld(&b, c, clk)
	if conv := conversation(c.History, c.MaxTurns, clk); conv != "" {
		b.WriteString("\n<conversation>\n")
		b.WriteString(conv)
		b.WriteString("</conversation>\n")
	}
	writeInputs(&b, c.Inputs, clk)
	return b.String()
}

// BuildNext returns the message for a turn sent to an LLM that already
// holds the thread's past turns, as the messages before this one: the
// world, what DOGGIE said itself after the last of them, which that LLM
// didn't write, and what just happened.
func BuildNext(c Context) string {
	clk := c.clock()
	var b strings.Builder
	writeWorld(&b, c, clk)
	writeTold(&b, c.History, clk)
	writeInputs(&b, c.Inputs, clk)
	return b.String()
}

// writeTold writes what DOGGIE said itself since the LLM last wrote: the
// own replies of the last turn the LLM took part in, and the turns after
// it, which have their time.
func writeTold(b *strings.Builder, history []Turn, clk clock) {
	first := len(history)
	for first > 0 {
		first--
		if !history[first].Fixed {
			break
		}
	}
	var told strings.Builder
	for _, t := range history[first:] {
		at := ""
		if t.Fixed {
			at = " at=\"" + clk.stamp(t.At) + "\""
		}
		for _, r := range t.Replies[max(len(t.Replies)-max(t.Own, 0), 0):] {
			fmt.Fprintf(&told, "<reply%s>%s</reply>\n", at, esc(cut(r, maxHistoryText)))
		}
	}
	if told.Len() == 0 {
		return
	}
	b.WriteString("\n<told>\n")
	b.WriteString(told.String())
	b.WriteString("</told>\n")
}

// clock tells the times of c's message in the owner's time zone.
func (c Context) clock() clock {
	loc := c.Location
	if loc == nil {
		loc = time.UTC
	}
	return clock{now: c.Now, loc: loc}
}

func writeWorld(b *strings.Builder, c Context, clk clock) {
	b.WriteString("<world>\n")
	fmt.Fprintf(b, "Now: %s\n", c.Now.In(clk.loc).Format("Monday, 2 January 2006, 15:04 MST"))
	writeTasks(b, c.Tasks, c.ThreadID, c.Now)
	b.WriteString("</world>\n")
}

func writeInputs(b *strings.Builder, inputs []Input, clk clock) {
	b.WriteString("\n<input>\n")
	for _, in := range inputs {
		writeInput(b, in, clk, "", maxInputText)
	}
	b.WriteString("</input>\n")
}

func writeTasks(b *strings.Builder, tasks []events.TaskInfo, thread string, now time.Time) {
	var active []events.TaskInfo
	for _, t := range tasks {
		if !t.Status.Terminal() {
			active = append(active, t)
		}
	}
	if len(active) == 0 {
		b.WriteString("Active tasks: none\n")
		return
	}
	// The thread's own tasks first, then the most recent.
	slices.SortStableFunc(active, func(x, y events.TaskInfo) int {
		if mx, my := x.ThreadID == thread, y.ThreadID == thread; mx != my {
			if mx {
				return -1
			}
			return 1
		}
		return y.CreatedAt.Compare(x.CreatedAt)
	})
	b.WriteString("Active tasks:\n")
	for i, t := range active {
		if i == maxTasks {
			fmt.Fprintf(b, "- and %d more (use list_tasks)\n", len(active)-maxTasks)
			break
		}
		fmt.Fprintf(b, "- %s %s", esc(t.ID), esc(t.Kind))
		if t.Description != "" {
			fmt.Fprintf(b, " <data>%s</data>", esc(cut(t.Description, maxDataText)))
		}
		fmt.Fprintf(b, ": %s", status(t, now))
		if thread != "" {
			if t.ThreadID == thread {
				b.WriteString(", asked in this conversation")
			} else {
				b.WriteString(", asked in another conversation")
			}
		}
		b.WriteString("\n")
	}
}

func status(t events.TaskInfo, now time.Time) string {
	switch t.Status {
	case events.StatusWaitingInput:
		s := "waiting for an answer to <data>" + esc(cut(t.Question, maxDataText)) + "</data>"
		if len(t.Options) > 0 {
			s += " (options: <data>" + esc(cut(strings.Join(t.Options, " | "), maxDataText)) + "</data>)"
		}
		return s
	case events.StatusRunning:
		s := "running"
		if t.Percent > 0 {
			s += fmt.Sprintf(", %d%%", t.Percent)
		}
		if t.Progress != "" {
			s += ", <data>" + esc(cut(t.Progress, maxDataText)) + "</data>"
		}
		switch {
		case t.PausedS > 0:
			s += ", paused with " + timeLeft(time.Duration(t.PausedS)*time.Second)
			// It fails at its deadline if still paused.
			if more := t.Deadline.Sub(now); !t.Deadline.IsZero() && more > 0 {
				s += "; it can stay paused " + span(more) + " more"
			}
		case !t.EndsAt.IsZero():
			s += ", " + timeLeft(t.EndsAt.Sub(now))
		}
		return s
	}
	return esc(string(t.Status))
}

// timeLeft says how long is left of d, to the second under an hour and to
// the minute from there: the LLM is told, since it can't work it out from
// a clock that only tells the minute.
func timeLeft(d time.Duration) string {
	if d <= 0 {
		return "its time is over"
	}
	return span(d) + " left"
}

// span says how long d is, as timeLeft does, rounded up to the second.
func span(d time.Duration) string {
	s := int64((d + time.Second - 1) / time.Second)
	switch h, m := s/3600, s/60%60; {
	case h > 0:
		return fmt.Sprintf("%d h %d min", h, m)
	case m > 0:
		return fmt.Sprintf("%d min %d s", m, s%60)
	}
	return fmt.Sprintf("%d s", s)
}

// conversation renders the most recent turns that fit, oldest first.
func conversation(history []Turn, maxTurns int, clk clock) string {
	if maxTurns <= 0 || len(history) == 0 {
		return ""
	}
	if len(history) > maxTurns {
		history = history[len(history)-maxTurns:]
	}
	var parts []string
	size := 0
	for i := len(history) - 1; i >= 0; i-- {
		s := renderTurn(history[i], clk)
		if size+len(s) > maxConversation {
			break
		}
		size += len(s)
		parts = append(parts, s)
	}
	slices.Reverse(parts)
	return strings.Join(parts, "")
}

func renderTurn(t Turn, clk clock) string {
	var b strings.Builder
	turnAt := clk.stamp(t.At)
	fmt.Fprintf(&b, "<turn at=\"%s\">\n", turnAt)
	// Inputs at the turn's own time don't repeat it.
	for _, in := range t.Inputs {
		writeInput(&b, in, clk, turnAt, maxHistoryText)
	}
	for _, a := range t.Actions {
		fmt.Fprintf(&b, "<action tool=\"%s\">%s</action>\n", attr(a.Tool), esc(cut(compact(a.Input), maxDataText)))
	}
	for _, r := range t.Replies {
		fmt.Fprintf(&b, "<reply>%s</reply>\n", esc(cut(r, maxHistoryText)))
	}
	b.WriteString("</turn>\n")
	return b.String()
}

// writeInput writes an input. Its time is left out when it is omitAt.
func writeInput(b *strings.Builder, in Input, clk clock, omitAt string, maxText int) {
	at := ""
	if s := clk.stamp(in.At); s != omitAt {
		at = " at=\"" + s + "\""
	}
	if in.Event == nil {
		resumed := ""
		if in.Resumed {
			resumed = ` resumed="yes"`
		}
		fmt.Fprintf(b, "<said channel=\"%s\"%s%s>%s</said>\n", attr(in.Channel), at, resumed, esc(cut(in.Said, maxText)))
		if in.Resumed && len(in.Acted) > 0 {
			writeActed(b, in.Acted)
		}
		return
	}
	e := in.Event
	fmt.Fprintf(b, "<event type=\"%s\" task=\"%s\"%s>", attr(e.Type), attr(e.Task.ID), at)
	fmt.Fprintf(b, "Task %s (%s", esc(e.Task.ID), esc(e.Task.Kind))
	if e.Task.Description != "" {
		fmt.Fprintf(b, ", <data>%s</data>", esc(cut(e.Task.Description, maxDataText)))
	}
	b.WriteString(") ")
	switch e.Type {
	case events.TaskDone.Type():
		b.WriteString("finished.")
		switch {
		case e.Task.Sensitive:
			b.WriteString(" Its result is hidden: it is a sensitive task.")
		case len(e.Result) > 0 && string(e.Result) != "null":
			fmt.Fprintf(b, " Result: <data>%s</data>", esc(cut(compact(e.Result), maxDataText)))
		}
	case events.TaskFailed.Type():
		fmt.Fprintf(b, "failed: <data>%s</data>", esc(cut(e.Reason, maxDataText)))
	case events.TaskCancelled.Type():
		b.WriteString("was cancelled")
		if e.Channel != "" {
			fmt.Fprintf(b, " by someone on %s", esc(e.Channel))
		}
		if e.Reason != "" {
			fmt.Fprintf(b, ": <data>%s</data>", esc(cut(e.Reason, maxDataText)))
		}
		b.WriteString(".")
	case events.TaskNeedsInput.Type():
		if e.Question == "" {
			b.WriteString("needs an answer. Its question is hidden here: it is a sensitive task.")
		} else {
			fmt.Fprintf(b, "needs an answer: <data>%s</data>", esc(cut(e.Question, maxDataText)))
		}
		if len(e.Options) > 0 {
			fmt.Fprintf(b, " Options: <data>%s</data>", esc(cut(strings.Join(e.Options, " | "), maxDataText)))
		}
		if events.PersonMustAnswer(e.Task, events.TaskKinds()) {
			b.WriteString(" Only the user can answer it, directly: you can't answer it for them.")
		}
	default:
		b.WriteString("changed.")
	}
	b.WriteString("</event>\n")
}

// clock renders times in the owner's zone, relative to now.
type clock struct {
	now time.Time
	loc *time.Location
}

// stamp is a local time to the minute, with the date only when it is not
// today: it saves tokens on every turn.
func (c clock) stamp(t time.Time) string {
	if t.IsZero() {
		return "unknown"
	}
	t, now := t.In(c.loc), c.now.In(c.loc)
	if y, m, d := t.Date(); y == now.Year() && m == now.Month() && d == now.Day() {
		return t.Format("15:04")
	}
	return t.Format("2006-01-02 15:04")
}

// compact returns JSON on one line, or the raw text if it isn't JSON.
func compact(raw json.RawMessage) string {
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		return string(raw)
	}
	return b.String()
}

var (
	textEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	attrEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "\n", " ", "\r", " ")
)

// esc escapes text so it can't open or close a tag: no text can forge the
// message's structure.
func esc(s string) string { return textEscaper.Replace(strings.ToValidUTF8(s, "\uFFFD")) }

// attr escapes an attribute value, which also must not end its quotes or
// span lines.
func attr(s string) string { return attrEscaper.Replace(strings.ToValidUTF8(s, "\uFFFD")) }

// cut shortens s to maxRunes, marking the cut. It doesn't copy s.
func cut(s string, maxRunes int) string {
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i] + "… [cut]"
		}
		n++
	}
	return s
}

// maxActed bounds the tasks listed for one resumed sentence.
const maxActed = 10

// writeActed tells what was started for a resumed sentence before the
// restart, and how each task is now.
func writeActed(b *strings.Builder, tasks []events.TaskInfo) {
	b.WriteString("<acted>Before the restart, you started for it:")
	for i, t := range tasks {
		if i == maxActed {
			fmt.Fprintf(b, " and %d more", len(tasks)-maxActed)
			break
		}
		if i > 0 {
			b.WriteString(";")
		}
		fmt.Fprintf(b, " task %s (%s", esc(t.ID), esc(t.Kind))
		if t.Description != "" {
			fmt.Fprintf(b, ", <data>%s</data>", esc(cut(t.Description, maxDataText)))
		}
		fmt.Fprintf(b, "), now %s", esc(string(t.Status)))
		if (t.Status == events.StatusFailed || t.Status == events.StatusCancelled) && t.Error != "" {
			fmt.Fprintf(b, ": <data>%s</data>", esc(cut(t.Error, maxDataText)))
		}
	}
	b.WriteString(".</acted>\n")
}
