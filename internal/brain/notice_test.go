package brain

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/andr2116d/doggie-assistant/internal/bus"
	"github.com/andr2116d/doggie-assistant/internal/bus/events"
)

const teaIsOver = "Se acabó el tiempo: té (3 min)."

// startTimer starts a timer for thread with the given input, and waits
// until it runs.
func (h *harness) startTimer(thread, input string) string {
	h.t.Helper()
	ref, err := bus.Request(context.Background(), h.client, events.StartTask, events.TaskSpec{
		Kind: events.KindTimer.Name, Description: "Té", ThreadID: thread, Input: json.RawMessage(input),
	})
	if err != nil {
		h.t.Fatalf("start timer: %v", err)
	}
	h.waitStatus(ref.TaskID, events.StatusRunning)
	return ref.TaskID
}

// A timer's end is told at once in fixed words, with an alert and without
// the LLM, and the LLM learns of it on its next turn.
func TestTimerEndIsToldWithoutTheLLM(t *testing.T) {
	h := newHarness(t, Options{Language: "es"})
	h.say("th", "terminal", "hola")
	h.nextTurn()
	h.nextSpeak()
	id := h.startTimer("th", `{"seconds":180,"label":"té"}`)
	h.release <- struct{}{}

	said := h.nextSpeak()
	if d := said.Data; d.Text != teaIsOver || !d.Alert || d.Block != 0 || d.Channel != "terminal" || d.ThreadID != "th" {
		t.Errorf("said %+v, want %q with an alert", d, teaIsOver)
	}
	turn := h.nextTurn()
	d := turn.Data
	if !d.Notice || len(d.Replies) != 1 || d.Replies[0] != teaIsOver || len(d.Actions) != 0 || d.Provider != "" {
		t.Errorf("notice turn = %+v", d)
	}
	if len(d.Inputs) != 1 || d.Inputs[0].Task == nil || d.Inputs[0].Task.TaskID != id || d.Inputs[0].EventID != said.CausedBy {
		t.Errorf("notice inputs = %+v, said for %s", d.Inputs, said.CausedBy)
	}
	if n := len(h.fake.requests()); n != 1 {
		t.Fatalf("%d requests to the LLM, want 1: the notice needs none", n)
	}

	h.say("th", "terminal", "gracias")
	h.nextTurn()
	h.say("th", "terminal", "adiós")
	h.nextTurn()
	reqs := h.fake.requests()
	if len(reqs) != 3 {
		t.Fatalf("%d requests, want 3", len(reqs))
	}
	mustContain(t, reqs[1].Continue, "<told>\n<reply at=\"", "\">"+teaIsOver+"</reply>\n</told>")
	mustContain(t, reqs[1].Input, `<event type="task.done" task="`+id+`"`, "<reply>"+teaIsOver+"</reply>")
	if c := reqs[2].Continue; strings.Contains(c, "<told>") {
		t.Errorf("the notice is told again two turns later:\n%s", c)
	}
}

// A timer that ends while the thread's turn runs doesn't wait for it, and
// the LLM is told on the turn after.
func TestTimerEndingDuringATurnIsToldAtOnce(t *testing.T) {
	h := newHarness(t, Options{Language: "es"})
	h.say("th", "terminal", "hola")
	h.nextTurn()
	h.nextSpeak()
	gate := make(chan struct{})
	h.fake.set(func(f *fake) { f.gate = gate })
	h.say("th", "terminal", "cuéntame algo largo")
	h.waitRequest("cuéntame algo largo")
	h.startTimer("th", `{"seconds":180,"label":"té"}`)
	h.release <- struct{}{}

	if said := h.nextSpeak(); said.Data.Text != teaIsOver {
		t.Fatalf("said %q during the turn, want the notice", said.Data.Text)
	}
	if turn := h.nextTurn(); !turn.Data.Notice {
		t.Fatalf("turn = %+v, want the notice", turn.Data)
	}
	close(gate)
	if turn := h.nextTurn(); turn.Data.Notice || turn.Data.Inputs[0].Said == "" {
		t.Fatalf("turn = %+v, want the one that was running", turn.Data)
	}

	h.say("th", "terminal", "gracias")
	h.nextTurn()
	h.say("th", "terminal", "adiós")
	h.nextTurn()
	reqs := h.fake.requests()
	if len(reqs) != 4 {
		t.Fatalf("%d requests, want 4", len(reqs))
	}
	mustContain(t, reqs[2].Continue, "\">"+teaIsOver+"</reply>\n</told>")
	if c := reqs[3].Continue; strings.Contains(c, "<told>") {
		t.Errorf("the notice is told again two turns later:\n%s", c)
	}
}

// A timer's end rings with the sound it asked for, or else the config's.
func TestTimerEndRingsWithItsSound(t *testing.T) {
	h := newHarness(t, Options{Language: "es", TimerSound: "chime"})
	h.say("th", "terminal", "hola")
	h.nextTurn()
	h.nextSpeak()
	for _, tt := range []struct{ input, want string }{
		{`{"seconds":180,"label":"té"}`, "chime"},
		{`{"seconds":180,"label":"té","sound":"rooster"}`, "rooster"},
	} {
		h.startTimer("th", tt.input)
		h.release <- struct{}{}
		if said := h.nextSpeak(); said.Data.Sound != tt.want || !said.Data.Alert {
			t.Errorf("%s rang with %q (alert %v), want %q", tt.input, said.Data.Sound, said.Data.Alert, tt.want)
		}
		h.nextTurn()
	}
}

// A timer that waited for a time of day says the time, not how long it
// counted.
func TestTimeOfDayIsToldByItsClock(t *testing.T) {
	h := newHarness(t, Options{Language: "es"})
	h.say("th", "terminal", "hola")
	h.nextTurn()
	h.nextSpeak()
	h.startTimer("th", `{"seconds":4000,"at":"19:30","label":"llamar al banco"}`)
	h.release <- struct{}{}
	if said := h.nextSpeak(); said.Data.Text != "Son las 19:30: llamar al banco." || !said.Data.Alert {
		t.Errorf("said %+v", said.Data)
	}
}

// A timer that ended late, as when DOGGIE was off at its time, says so.
func TestLateTimerSaysHowLate(t *testing.T) {
	h := newHarness(t, Options{Language: "es"})
	h.say("th", "terminal", "hola")
	h.nextTurn()
	h.nextSpeak()
	h.startTimer("th", `{"seconds":180,"label":"té","late_s":720}`)
	h.release <- struct{}{}
	if said := h.nextSpeak(); said.Data.Text != teaIsOver+" Te aviso con 12 min de retraso." {
		t.Errorf("said %q", said.Data.Text)
	}
}

// A delay no timer can have, as from a broken worker, is left unsaid.
func TestImpossibleDelayIsLeftOut(t *testing.T) {
	for _, late := range []string{"-5", "86400", "9000000000000000"} {
		h := newHarness(t, Options{Language: "es"})
		h.say("th", "terminal", "hola")
		h.nextTurn()
		h.nextSpeak()
		h.startTimer("th", `{"seconds":180,"label":"té","late_s":`+late+`}`)
		h.release <- struct{}{}
		if said := h.nextSpeak(); said.Data.Text != teaIsOver {
			t.Errorf("late_s %s: said %q", late, said.Data.Text)
		}
	}
}

// Several timers ending between two turns are all told to the LLM.
func TestSeveralNoticesAreToldToTheLLM(t *testing.T) {
	h := newHarness(t, Options{Language: "es"})
	h.say("th", "terminal", "hola")
	h.nextTurn()
	h.startTimer("th", `{"seconds":180,"label":"té"}`)
	h.release <- struct{}{}
	h.nextTurn()
	h.startTimer("th", `{"seconds":45}`)
	h.release <- struct{}{}
	h.nextTurn()
	h.say("th", "terminal", "gracias")
	h.nextTurn()
	c := h.fake.requests()[1].Continue
	first, second := strings.Index(c, teaIsOver), strings.Index(c, "terminó tu temporizador de 45 s.")
	if first < 0 || second < first {
		t.Errorf("what is new tells the notices out of order or not at all:\n%s", c)
	}
}

// A notice told before a restart is part of the conversation after it, and
// is not told again.
func TestNoticeSurvivesARestart(t *testing.T) {
	h := newHarness(t, Options{Language: "es"})
	h.say("th", "terminal", "hola")
	h.nextTurn()
	h.startTimer("th", `{"seconds":180,"label":"té"}`)
	h.release <- struct{}{}
	if turn := h.nextTurn(); !turn.Data.Notice {
		t.Fatalf("turn = %+v, want the notice", turn.Data)
	}
	h.stop()
	h.startBrain(Options{Language: "es"})
	h.noTurn(300 * time.Millisecond)
	h.say("th", "terminal", "gracias")
	h.nextTurn()
	reqs := h.fake.requests()
	mustContain(t, reqs[len(reqs)-1].Input, "<reply>"+teaIsOver+"</reply>")
	mustContain(t, reqs[len(reqs)-1].Continue, "\">"+teaIsOver+"</reply>\n</told>")
}

// Only a timer that ended well has fixed words: any other end, or a result
// that makes no sense, is left to the LLM.
func TestOtherEndsAreLeftToTheLLM(t *testing.T) {
	h := newHarness(t, Options{Language: "es"})
	h.say("th", "terminal", "hola")
	h.nextTurn()
	for _, input := range []string{`{"seconds":0}`, `{"seconds":86400}`, `"soon"`, `{"seconds":60,"at":"25:00"}`} {
		id := h.startTimer("th", input)
		h.release <- struct{}{}
		turn := h.nextTurn()
		if turn.Data.Notice || turn.Data.Provider != "fake" || turn.Data.Inputs[0].Task.TaskID != id {
			t.Errorf("input %s: turn = %+v, want one of the LLM's", input, turn.Data)
		}
	}
	id := h.startTimer("th", `{"seconds":180}`)
	bus.Request(context.Background(), h.client, events.CancelTask, events.TaskCancelRequest{TaskID: id, Reason: "stopped"})
	if turn := h.nextTurn(); turn.Data.Notice || turn.Data.Inputs[0].Task.Type != events.TaskCancelled.Type() {
		t.Errorf("cancelled: turn = %+v, want one of the LLM's", turn.Data)
	}
}

func TestLabelIsSaidOnOneLine(t *testing.T) {
	for in, want := range map[string]string{
		"té":                       "té",
		"  té \n verde\t\x1b[31m ": "té verde [31m",
		strings.Repeat("ñ", 200):   strings.Repeat("ñ", events.MaxTimerLabel),
		"\x00":                     "",
	} {
		if got := label(in); got != want {
			t.Errorf("label(%q) = %q, want %q", in, got, want)
		}
	}
}
