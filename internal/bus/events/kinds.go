package events

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Risk is how much harm an action can do. It decides whether the action needs
// a person's confirmation. It is declared here, in reviewed code, never by
// the worker that runs the action or by the LLM that asks for it.
type Risk string

const (
	// RiskRead only looks at the world.
	RiskRead Risk = "read"
	// RiskAct changes the world in ways that are easy to undo (lights, music, reminders).
	RiskAct Risk = "act"
	// RiskSensitive needs a person's confirmation on a trusted channel
	// (locks, messages to other people, purchases).
	RiskSensitive Risk = "sensitive"
)

// TaskKind describes a kind of task the brain may start.
type TaskKind struct {
	Name string
	// Description tells the LLM what the task does and when to use it.
	Description string
	Risk        Risk
	// InputSchema is the JSON Schema of the task's input.
	InputSchema json.RawMessage
	// Instructions is the JSON Schema of what a running task of this kind
	// can be told to do (InstructTask). Nil if it takes no instructions.
	Instructions json.RawMessage
	// Resumable means a running task of this kind goes on after a
	// restart, picked up by a worker from what it last reported, instead
	// of failing as interrupted.
	Resumable bool
	// Timeout is how long a task of this kind may take, in whole seconds.
	// Zero leaves it to the task manager's default.
	Timeout time.Duration
}

// Task kinds of the demo worker, which stand in for real devices until they
// exist.
var (
	KindDemoSleep = TaskKind{
		Name: "demo.sleep",
		Description: "Wait the given number of seconds, reporting progress every second. " +
			"Until real tools exist, it also stands in for any action that takes time.",
		Risk: RiskAct,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"seconds": {"type": "integer", "minimum": 1, "maximum": 3600, "description": "How long the action takes (default 5)."}
			},
			"additionalProperties": false
		}`),
	}
	KindDemoAsk = TaskKind{
		Name: "demo.ask",
		Description: "Pretend to perform an action that needs a decision from the user midway: " +
			"the task asks the question, waits for the answer and returns it.",
		Risk: RiskAct,
		InputSchema: json.RawMessage(`{
			"type": "object",
			"properties": {
				"question": {"type": "string", "minLength": 1, "maxLength": 500, "description": "The question the task will ask."},
				"options": {"type": "array", "items": {"type": "string", "maxLength": 100}, "maxItems": 10, "description": "Possible answers, if any."}
			},
			"required": ["question"],
			"additionalProperties": false
		}`),
	}
)

// MaxTimer is the longest a timer may count. It is a little under the
// longest a task may take, so a timer always ends before its task times
// out.
const MaxTimer = 24*time.Hour - time.Minute

// KindTimer counts a time down, or waits for a time of day, and ends when
// it comes.
var KindTimer = TaskKind{
	Name: "timer",
	Description: "Let the user know when a time is over or a time of day comes: a kitchen timer, \"tell me in ten minutes\", " +
		"\"tell me at half past seven\". Give it either seconds or at, never both, and a label, in the user's words, " +
		"when they say what it is for.",
	Risk: RiskAct,
	InputSchema: json.RawMessage(fmt.Sprintf(`{
		"type": "object",
		"properties": {
			"seconds": {"type": "integer", "minimum": 1, "maximum": %d, "description": "How long to count."},
			"at": {"type": "string", "pattern": "^([01]?[0-9]|2[0-3]):[0-5][0-9]$", "description": "The time of day to wait for, in the user's time zone and 24 hours, e.g. \"19:30\": the next time the clock shows it."},
			"label": {"type": "string", "maxLength": %d, "description": "What the timer is for, e.g. \"tea\"."},
			"sound": {"type": "string", "pattern": "^[a-z0-9][a-z0-9_-]{0,31}$", "description": "The sound it ends with, by name, one of the user's sounds you were told: only when the user asks for one. Leave it out for the usual one."}
		},
		"oneOf": [{"required": ["seconds"]}, {"required": ["at"]}],
		"additionalProperties": false
	}`, int(MaxTimer/time.Second), MaxTimerLabel)),
	Instructions: json.RawMessage(fmt.Sprintf(`{
		"type": "object",
		"properties": {
			"add_seconds": {"type": "integer", "minimum": %d, "maximum": %d, "description": "Seconds to add to the time it has left; negative to take time off."},
			"pause": {"enum": [true], "description": "Stop counting, keeping the time it has left."},
			"resume": {"enum": [true], "description": "Go on counting after a pause."}
		},
		"minProperties": 1,
		"maxProperties": 1,
		"additionalProperties": false
	}`, -int(MaxTimer/time.Second), int(MaxTimer/time.Second))),
	Resumable: true,
	Timeout:   24 * time.Hour,
}

// MaxTimerLabel bounds a timer's label, in characters.
const MaxTimerLabel = 80

// TimerResult is what a timer that ended tells: how long it counted, the
// time of day it waited for, if it did, and what for.
type TimerResult struct {
	Seconds int    `json:"seconds"`
	At      string `json:"at,omitempty"`
	Label   string `json:"label,omitempty"`
	// Sound is the sound the timer ends with, by name, when it was asked
	// for one; empty means the usual one.
	Sound string `json:"sound,omitempty"`
	// LateS is how long after its time the timer ended, in seconds, when
	// it was late enough to matter: DOGGIE was off, or the machine asleep.
	LateS int `json:"late_s,omitempty"`
}

// ParseClock reads a time of day as a timer takes it, "H:MM" or "HH:MM" in
// 24 hours.
func ParseClock(s string) (hour, minute int, ok bool) {
	h, m, found := strings.Cut(s, ":")
	if !found || len(h) < 1 || len(h) > 2 || len(m) != 2 {
		return 0, 0, false
	}
	hour, errH := strconv.Atoi(h)
	minute, errM := strconv.Atoi(m)
	if errH != nil || errM != nil || hour < 0 || hour > 23 || minute < 0 || minute > 59 || strings.ContainsAny(s, "+- ") {
		return 0, 0, false
	}
	return hour, minute, true
}

// TaskKinds returns the task kinds the brain may start.
func TaskKinds() []TaskKind {
	return []TaskKind{KindTimer, KindDemoSleep, KindDemoAsk}
}

// Resumable reports whether tasks of the named kind go on after a restart.
func Resumable(kind string) bool {
	for _, k := range TaskKinds() {
		if k.Name == kind {
			return k.Resumable
		}
	}
	return false
}

// TimeoutOf is how long a task of the named kind may take, or zero if the
// kind doesn't say or isn't one of TaskKinds.
func TimeoutOf(kind string) time.Duration {
	for _, k := range TaskKinds() {
		if k.Name == kind {
			return k.Timeout
		}
	}
	return 0
}

// PersonMustAnswer reports whether only a person may answer a task's
// questions, never the LLM for them, since an answer may confirm what the
// task does: the task is sensitive, or its kind is, or it isn't one of kinds,
// those the LLM may start.
func PersonMustAnswer(info TaskInfo, kinds []TaskKind) bool {
	if info.Sensitive {
		return true
	}
	for _, k := range kinds {
		if k.Name == info.Kind {
			return k.Risk == RiskSensitive
		}
	}
	return true
}
