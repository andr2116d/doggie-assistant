package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/andr2116d/doggie-assistant/internal/sound"
)

// Sounds configures the sounds DOGGIE plays where the user is.
type Sounds struct {
	// Timer is the sound a timer ends with, unless it was asked for
	// another.
	Timer string `yaml:"timer"`
	// MaxPlay bounds how long a sound plays, unless a key stops it first.
	MaxPlay time.Duration `yaml:"max_play"`
	// Own is the user's own sounds, by name: where each is, a file on this
	// machine (an absolute path, or one from ~/) or an https URL.
	Own map[string]string `yaml:"own"`
}

func defaultSounds() Sounds {
	return Sounds{Timer: sound.Bell.Name(), MaxPlay: 30 * time.Second}
}

// soundName is what a sound of the user's may be called: short, and safe
// to say in a prompt or a task's input.
var soundName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// maxOwnSounds bounds the user's sounds: every prompt lists them.
const maxOwnSounds = 50

// Bounds of Sounds.MaxPlay.
const (
	minPlay = time.Second
	maxPlay = 10 * time.Minute
)

// expand resolves a sound's path from ~/ to the user's home.
func (s *Sounds) expand() error {
	for name, where := range s.Own {
		rest, ok := strings.CutPrefix(where, "~/")
		if !ok {
			continue
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return fmt.Errorf("config: sounds.own.%s: %w", name, err)
		}
		s.Own[name] = filepath.Join(home, rest)
	}
	return nil
}

func (s Sounds) validate() error {
	if s.MaxPlay < minPlay || s.MaxPlay > maxPlay {
		return fmt.Errorf("config: sounds.max_play %s must be between %s and %s", s.MaxPlay, minPlay, maxPlay)
	}
	if len(s.Own) > maxOwnSounds {
		return fmt.Errorf("config: sounds.own has %d sounds, at most %d", len(s.Own), maxOwnSounds)
	}
	for name, where := range s.Own {
		if !soundName.MatchString(name) || sound.Builtin(name) {
			return fmt.Errorf("config: sounds.own.%s: a sound's name must be up to 32 lowercase letters, digits, - or _, and not one of DOGGIE's own (%s)",
				name, strings.Join(sound.Names(nil), ", "))
		}
		if err := checkWhere(where); err != nil {
			return fmt.Errorf("config: sounds.own.%s: %w", name, err)
		}
	}
	if !sound.Builtin(s.Timer) && s.Own[s.Timer] == "" {
		return fmt.Errorf("config: sounds.timer %q is not a sound: it can be %s", s.Timer, strings.Join(sound.Names(s.Own), ", "))
	}
	return nil
}

// checkWhere reports whether where can hold a sound: an absolute path or
// an https URL.
func checkWhere(where string) error {
	if strings.HasPrefix(where, "https://") {
		if u, err := url.Parse(where); err != nil || u.Host == "" {
			return fmt.Errorf("%q is not a valid URL", where)
		}
		return nil
	}
	if strings.Contains(where, "://") {
		return fmt.Errorf("%q: a sound on the internet must be at an https URL", where)
	}
	if !filepath.IsAbs(where) {
		return fmt.Errorf("%q must be an absolute path, one from ~/, or an https URL", where)
	}
	return nil
}
