package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/andr2116d/doggie-assistant/internal/config"
	"github.com/andr2116d/doggie-assistant/internal/sound"
)

// chatBell rings the chat's alerts with their sound on this machine's
// speakers: one at a time, for at most maxPlay, until a key stops it. Where
// a sound can't play at all, the terminal's bell rings instead. Its methods
// may be called from any goroutine.
type chatBell struct {
	// play plays a sound by name, returning once it is over or ctx is
	// done.
	play    func(ctx context.Context, sound string) error
	fetch   func(ctx context.Context) error
	maxPlay time.Duration

	mu sync.Mutex
	// playing is the sound that plays, if one does.
	playing *playing
}

// playing is a sound as it plays.
type playing struct {
	stop context.CancelFunc
}

// newChatBell is the bell of a chat with the config cfg, or nil where the
// speakers aren't the user's: over SSH, they are on another machine.
func newChatBell(cfg config.Config) *chatBell {
	if os.Getenv("SSH_CONNECTION") != "" {
		return nil
	}
	dir, err := sound.Dir()
	if err != nil {
		return nil
	}
	sounds := sound.NewLibrary(cfg.Sounds.Own, dir)
	return &chatBell{play: sounds.Play, fetch: sounds.Fetch, maxPlay: cfg.Sounds.MaxPlay}
}

// usualSound is what an alert that names no sound rings with.
var usualSound = sound.Bell.Name()

// ring plays name, or the usual sound if it is empty, unless a sound
// already plays. Why a sound didn't play is told on ui; if nothing could
// play, the terminal's bell rings.
func (b *chatBell) ring(ui chatUI, tr translator, name string) {
	if name == "" {
		name = usualSound
	}
	b.mu.Lock()
	if b.playing != nil {
		b.mu.Unlock()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), b.maxPlay)
	p := &playing{stop: cancel}
	b.playing = p
	b.mu.Unlock()
	// Ends with the sound, by maxPlay at the latest.
	go func() {
		err := b.play(ctx, name)
		b.mu.Lock()
		if b.playing == p { // else it was silenced, and another may play
			b.playing = nil
		}
		b.mu.Unlock()
		over := ctx.Err() != nil // stopped, or played its longest
		cancel()
		if err == nil || over {
			return
		}
		if stood, ok := errors.AsType[*sound.StandInError](err); ok {
			fmt.Fprintln(ui, "· "+tr.f("%s could not play, so the bell rang: %v", name, stood.Err))
			return
		}
		if r, ok := ui.(ringUI); ok {
			r.Ring()
		}
	}()
}

// silence stops the sound that plays, reporting whether one did.
func (b *chatBell) silence() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.playing == nil {
		return false
	}
	b.playing.stop()
	b.playing = nil
	return true
}

// keep fetches the user's sounds at URLs, so they play at once when their
// time comes, telling on ui those that can't be.
func (b *chatBell) keep(ctx context.Context, ui chatUI, tr translator) {
	if err := b.fetch(ctx); err != nil && ctx.Err() == nil {
		fmt.Fprintln(ui, "· "+tr.f("could not fetch a sound: %v", err))
	}
}
