// Package sound plays DOGGIE's own sounds on this machine's speakers. It
// hands them to the system's player, so it needs no audio library, and it
// doesn't depend on a terminal's bell, which most terminals keep silent.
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

// Sound is one of DOGGIE's sounds.
type Sound struct {
	name string
	wav  func() []byte
}

// Bell is a small bell struck once, to call the user to something that
// just happened.
var Bell = Sound{name: "bell", wav: sync.OnceValue(func() []byte { return encodeWAV(bell()) })}

// ErrNoPlayer means this machine has none of the players a sound is
// handed to.
var ErrNoPlayer = errors.New("sound: no sound player found")

// Play plays s and returns once it has been heard, or why it couldn't be.
func Play(ctx context.Context, s Sound) error {
	cache, err := os.UserCacheDir()
	if err != nil {
		return fmt.Errorf("sound: %w", err)
	}
	path, err := s.file(filepath.Join(cache, "doggie", "sounds"))
	if err != nil {
		return err
	}
	name, args, ok := player(path)
	if !ok {
		return ErrNoPlayer
	}
	if out, err := exec.CommandContext(ctx, name, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("sound: %s: %w: %s", name, err, bytes.TrimSpace(out))
	}
	return nil
}

// file is where s is kept in dir for a player to read, written there the
// first time. Its name changes with what it sounds like, so a changed
// sound is never played from an old file.
func (s Sound) file(dir string) (string, error) {
	data := s.wav()
	path := filepath.Join(dir, fmt.Sprintf("%s-%08x.wav", s.name, crc32.ChecksumIEEE(data)))
	if info, err := os.Stat(path); err == nil && info.Size() == int64(len(data)) {
		return path, nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("sound: %w", err)
	}
	// Whole or not at all: a player may read it while another chat writes.
	f, err := os.CreateTemp(dir, s.name+"-*.tmp")
	if err != nil {
		return "", fmt.Errorf("sound: %w", err)
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		return "", fmt.Errorf("sound: keep %s: %w", s.name, err)
	}
	return path, nil
}

// player is the command that plays the WAV file at path on this machine,
// if it has one.
func player(path string) (string, []string, bool) {
	var tries [][]string
	switch runtime.GOOS {
	case "darwin":
		tries = [][]string{{"afplay", path}}
	case "windows":
		quoted := "'" + strings.ReplaceAll(path, "'", "''") + "'"
		tries = [][]string{{"powershell", "-NoProfile", "-NonInteractive", "-Command",
			"(New-Object Media.SoundPlayer " + quoted + ").PlaySync()"}}
	default:
		tries = [][]string{{"pw-play", path}, {"paplay", path}, {"aplay", "-q", path}}
	}
	for _, t := range tries {
		if _, err := exec.LookPath(t[0]); err == nil {
			return t[0], t[1:], true
		}
	}
	return "", nil, false
}
