// Package sound plays sounds on this machine's speakers, by name: DOGGIE's
// own, and the user's, from a file or a URL. It hands them to the system's
// player, so it needs no audio library, and it doesn't depend on a
// terminal's bell, which many terminals keep silent.
package sound

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// Sound is a sound that can be played: one of DOGGIE's own or a file.
type Sound struct {
	name string
	wav  func() []byte // DOGGIE's own sound
	path string        // or the file it is in
}

// DOGGIE's own sounds.
var (
	// Bell is a small bell struck once: what plays when nothing else is
	// asked for, or what was can't be played.
	Bell = synthesized("bell", bell)
	// Chime is two softer notes, as a door chime.
	Chime = synthesized("chime", chime)
	// Alarm is three pairs of quick beeps, the most urgent.
	Alarm = synthesized("alarm", alarm)
)

var builtins = []Sound{Bell, Chime, Alarm}

// Name is what the sound is called.
func (s Sound) Name() string { return s.name }

func synthesized(name string, synth func() []float64) Sound {
	return Sound{name: name, wav: sync.OnceValue(func() []byte { return encodeWAV(synth()) })}
}

// Builtin reports whether name is one of DOGGIE's own sounds.
func Builtin(name string) bool {
	_, ok := builtin(name)
	return ok
}

func builtin(name string) (Sound, bool) {
	for _, s := range builtins {
		if s.name == name {
			return s, true
		}
	}
	return Sound{}, false
}

// play plays s and returns once it has been heard, or why it couldn't be.
// DOGGIE's own sounds are kept in dir for the player to read.
func play(ctx context.Context, s Sound, dir string) error {
	path := s.path
	if s.wav != nil {
		var err error
		if path, err = s.file(dir); err != nil {
			return err
		}
	}
	name, args, ok := player(path)
	if !ok {
		return ErrNoPlayer
	}
	if out, err := exec.CommandContext(ctx, name, args...).CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err() // stopped, not failed
		}
		return fmt.Errorf("sound: %s: %w: %s", name, err, bytes.TrimSpace(out))
	}
	return nil
}

// ErrNoPlayer means this machine has none of the players a sound is
// handed to.
var ErrNoPlayer = errors.New("sound: no sound player found")

// file is where s, one of DOGGIE's own, is kept in dir for a player to
// read, written there the first time. Its name changes with what it sounds
// like, so a changed sound is never played from an old file.
func (s Sound) file(dir string) (string, error) {
	data := s.wav()
	path := filepath.Join(dir, fmt.Sprintf("%s-%08x.wav", s.name, crc32.ChecksumIEEE(data)))
	if info, err := os.Stat(path); err == nil && info.Size() == int64(len(data)) {
		return path, nil
	}
	if err := keep(dir, path, bytes.NewReader(data), int64(len(data))); err != nil {
		return "", fmt.Errorf("sound: keep %s: %w", s.name, err)
	}
	return path, nil
}

// player is the command that plays the audio file at path on this machine,
// if it has one. Each system's own player comes first; on Linux, those
// that play any format before those that play only some.
func player(path string) (string, []string, bool) {
	var tries [][]string
	switch runtime.GOOS {
	case "darwin":
		tries = [][]string{{"afplay", path}}
	case "windows":
		// It plays only WAV files.
		quoted := "'" + strings.ReplaceAll(path, "'", "''") + "'"
		tries = [][]string{{"powershell", "-NoProfile", "-NonInteractive", "-Command",
			"(New-Object Media.SoundPlayer " + quoted + ").PlaySync()"}}
	default:
		tries = [][]string{
			{"mpv", "--no-config", "--no-video", "--no-terminal", "--", path},
			{"ffplay", "-nodisp", "-autoexit", "-loglevel", "quiet", path},
			{"pw-play", path}, {"paplay", path}, {"aplay", "-q", path},
		}
	}
	for _, t := range tries {
		if _, err := exec.LookPath(t[0]); err == nil {
			return t[0], t[1:], true
		}
	}
	return "", nil, false
}
