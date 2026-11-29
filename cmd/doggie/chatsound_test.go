package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/andr2116d/doggie-assistant/internal/sound"
)

// fakeSounds plays sounds for a chatBell: each play is sent on started
// with the sound's name, and lasts until it is released or its context
// ends.
type fakeSounds struct {
	started chan string
	release chan error
	// ignoreStop has a play go on after its context ends, until released.
	ignoreStop bool
}

func newFakeSounds() *fakeSounds {
	return &fakeSounds{started: make(chan string, 8), release: make(chan error, 8)}
}

func (f *fakeSounds) play(ctx context.Context, name string) error {
	f.started <- name
	if f.ignoreStop {
		return <-f.release
	}
	select {
	case err := <-f.release:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func testBell(f *fakeSounds) *chatBell {
	return &chatBell{play: f.play, maxPlay: 5 * time.Second}
}

func recvName(t *testing.T, c <-chan string, what string) string {
	t.Helper()
	select {
	case name := <-c:
		return name
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return ""
	}
}

func noneOn(t *testing.T, c <-chan string, what string) {
	t.Helper()
	select {
	case name := <-c:
		t.Fatalf("%s: %s", what, name)
	case <-time.After(50 * time.Millisecond):
	}
}

// An alert plays its sound, or the bell if it names none, one at a time.
func TestChatBellRingsOneSoundAtATime(t *testing.T) {
	f := newFakeSounds()
	b, ui := testBell(f), newFakeScreen()
	tr := words("es").tr

	b.ring(ui, tr, "")
	if got := recvName(t, f.started, "the bell"); got != "bell" {
		t.Errorf("played %q, want the usual bell", got)
	}
	b.ring(ui, tr, "rooster")
	noneOn(t, f.started, "a sound started while another played")
	f.release <- nil

	for b.busy() {
		time.Sleep(time.Millisecond)
	}
	b.ring(ui, tr, "rooster")
	if got := recvName(t, f.started, "the rooster"); got != "rooster" {
		t.Errorf("played %q, want rooster", got)
	}
}

func (b *chatBell) busy() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.playing != nil
}

// A key stops the sound, once.
func TestChatBellIsSilenced(t *testing.T) {
	f := newFakeSounds()
	b, ui := testBell(f), newFakeScreen()
	if b.silence() {
		t.Error("silenced with nothing playing")
	}
	b.ring(ui, words("es").tr, "song")
	recvName(t, f.started, "the song")
	if !b.silence() {
		t.Fatal("the song wasn't silenced")
	}
	if b.silence() {
		t.Error("silenced twice")
	}
}

// A sound that goes on after it was silenced doesn't keep the next one
// from being silenced, nor from playing.
func TestChatBellSilencedSoundEndingLate(t *testing.T) {
	f := newFakeSounds()
	f.ignoreStop = true
	b, ui := testBell(f), newFakeScreen()
	tr := words("es").tr
	b.ring(ui, tr, "song")
	recvName(t, f.started, "the song")
	b.silence()
	b.ring(ui, tr, "rooster")
	recvName(t, f.started, "the rooster")

	f.release <- nil // the song ends now
	time.Sleep(20 * time.Millisecond)
	if !b.silence() {
		t.Error("the rooster can't be silenced: the song's end forgot it")
	}
	f.release <- nil
}

// A sound plays at most maxPlay, and ends quietly then.
func TestChatBellStopsAtItsLongest(t *testing.T) {
	f := newFakeSounds()
	b, ui := testBell(f), newFakeScreen()
	b.maxPlay = 30 * time.Millisecond
	b.ring(ui, words("es").tr, "song")
	recvName(t, f.started, "the song")
	for i := 0; b.busy(); i++ {
		if i == 500 {
			t.Fatal("the song played past its longest")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if out := ui.printed(); out != "" {
		t.Errorf("told %q, want nothing", out)
	}
	ui.cmu.Lock()
	defer ui.cmu.Unlock()
	if len(ui.calls) > 0 {
		t.Errorf("calls %v, want none", ui.calls)
	}
}

// The chat tells why a sound didn't play when the bell stood in, and rings
// the terminal when nothing played.
func TestChatBellTellsWhatDidntPlay(t *testing.T) {
	f := newFakeSounds()
	b, ui := testBell(f), newFakeScreen()
	tr := words("es").tr

	b.ring(ui, tr, "song")
	recvName(t, f.started, "the song")
	f.release <- &sound.StandInError{Err: errors.New("song: no such file")}
	for i := 0; !strings.Contains(ui.printed(), "no pude tocar song, así que sonó la campana: song: no such file"); i++ {
		if i == 500 {
			t.Fatalf("told %q, want why the song didn't play", ui.printed())
		}
		time.Sleep(10 * time.Millisecond)
	}

	b.ring(ui, tr, "song")
	recvName(t, f.started, "the song")
	f.release <- sound.ErrNoPlayer
	ui.waitCalls(t, "ring")
}
