package sound

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Library is the sounds that can be played by name: DOGGIE's own, and the
// user's own, each a file on this machine or audio at a URL, which is
// fetched once and kept. Its methods may be called from any goroutine.
type Library struct {
	// own is the user's sounds: where each is, by name.
	own map[string]string
	// dir is where sounds are kept: DOGGIE's own as files, and those
	// fetched.
	dir    string
	client *http.Client

	mu       sync.Mutex
	fetching map[string]bool // URLs being fetched
}

// NewLibrary returns the library of DOGGIE's own sounds and the user's in
// own: where each is, by name, as an absolute path or an https URL. Sounds
// are kept in dir.
func NewLibrary(own map[string]string, dir string) *Library {
	client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return fmt.Errorf("redirected to %s, not https", redacted(req.URL.String()))
		}
		if len(via) >= maxRedirects {
			return errors.New("too many redirects")
		}
		return nil
	}}
	return &Library{own: maps.Clone(own), dir: dir, client: client, fetching: make(map[string]bool)}
}

const maxRedirects = 5

// Dir is where sounds are kept on this machine: the user's cache.
func Dir() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("sound: %w", err)
	}
	return filepath.Join(cache, "doggie", "sounds"), nil
}

// Names lists the sounds a library with the user's sounds in own has,
// DOGGIE's own first.
func Names(own map[string]string) []string {
	names := make([]string, 0, len(builtins)+len(own))
	for _, s := range builtins {
		names = append(names, s.name)
	}
	return append(names, slices.Sorted(maps.Keys(own))...)
}

// StandInError means the sound asked for couldn't be played, and the bell
// played instead.
type StandInError struct {
	// Err is why the sound couldn't be played.
	Err error
}

func (e *StandInError) Error() string { return "the bell played instead: " + e.Err.Error() }

func (e *StandInError) Unwrap() error { return e.Err }

// Play plays the sound called name and returns once it is over, or ctx is
// done. A sound that can't be played has the bell stand in for it, which
// Play reports with a [StandInError].
func (l *Library) Play(ctx context.Context, name string) error {
	s, err := l.find(name)
	if err == nil {
		if err = play(ctx, s, l.dir); err == nil || ctx.Err() != nil || s.name == Bell.name {
			return err
		}
	}
	if berr := play(ctx, Bell, l.dir); berr != nil {
		return errors.Join(err, berr)
	}
	return &StandInError{Err: err}
}

// find is the sound called name, if it can be played now. One at a URL
// not kept yet starts being fetched, for the next time.
func (l *Library) find(name string) (Sound, error) {
	if s, ok := builtin(name); ok {
		return s, nil
	}
	where, ok := l.own[name]
	switch {
	case !ok:
		return Sound{}, fmt.Errorf("no sound is called %q", name)
	case isURL(where):
		file, ok := l.fetched(where)
		if !ok {
			go l.fetchLater(where)
			return Sound{}, fmt.Errorf("%s is still being fetched from %s", name, redacted(where))
		}
		where = file
	}
	if _, err := os.Stat(where); err != nil {
		return Sound{}, fmt.Errorf("%s: %w", name, err)
	}
	return Sound{name: name, path: where}, nil
}

func isURL(s string) bool { return strings.HasPrefix(s, "https://") }

// maxFetch bounds one sound fetched, in bytes: a song of some minutes
// fits. A variable so tests can shrink it.
var maxFetch int64 = 50 << 20

// fetchTimeout bounds fetching one sound.
const fetchTimeout = 2 * time.Minute

// Fetch keeps every sound of the user's at a URL, and returns once each
// is kept or failed, telling why.
func (l *Library) Fetch(ctx context.Context) error {
	var errs []error
	for _, name := range Names(l.own) {
		if where := l.own[name]; isURL(where) {
			if err := l.fetch(ctx, where); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", name, err))
			}
		}
	}
	return errors.Join(errs...)
}

// fetchLater fetches the sound at u in the background; it ends by
// fetchTimeout.
func (l *Library) fetchLater(u string) {
	ctx, cancel := context.WithTimeout(context.Background(), fetchTimeout)
	defer cancel()
	l.fetch(ctx, u)
}

// fetch keeps the sound at u, unless it is kept already or being fetched.
func (l *Library) fetch(ctx context.Context, u string) error {
	if _, ok := l.fetched(u); ok {
		return nil
	}
	l.mu.Lock()
	if l.fetching[u] {
		l.mu.Unlock()
		return nil
	}
	l.fetching[u] = true
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.fetching, u)
		l.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := l.client.Do(req)
	if err != nil {
		// Its own error tells the whole URL, which may hold a secret.
		if uerr, ok := errors.AsType[*url.Error](err); ok {
			err = uerr.Err
		}
		return fmt.Errorf("fetch %s: %w", redacted(u), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s answered %s", redacted(u), resp.Status)
	}
	if resp.ContentLength > maxFetch {
		return fmt.Errorf("%s is over %d MB", redacted(u), maxFetch>>20)
	}
	file := fetchedName(u) + extension(u, resp.Header.Get("Content-Type"))
	return keep(l.dir, filepath.Join(l.dir, file), resp.Body, maxFetch)
}

// fetched is where the sound at u is kept, if it is.
func (l *Library) fetched(u string) (string, bool) {
	files, _ := filepath.Glob(filepath.Join(l.dir, fetchedName(u)+"*"))
	if len(files) == 0 {
		return "", false
	}
	return files[0], true
}

// fetchedName starts the name of the file the sound at u is kept in.
func fetchedName(u string) string {
	sum := sha256.Sum256([]byte(u))
	return "fetched-" + hex.EncodeToString(sum[:8])
}

// audioTypes are the extensions players know audio files by, for the
// media types a URL may send.
var audioTypes = map[string]string{
	"audio/mpeg": ".mp3", "audio/mp3": ".mp3", "audio/mp4": ".m4a", "audio/x-m4a": ".m4a",
	"audio/aac": ".aac", "audio/wav": ".wav", "audio/x-wav": ".wav", "audio/wave": ".wav",
	"audio/ogg": ".ogg", "audio/opus": ".opus", "audio/flac": ".flac", "audio/x-flac": ".flac",
	"audio/aiff": ".aiff", "audio/x-aiff": ".aiff",
}

// extension is the extension a sound fetched from u, sent as contentType,
// is kept with: a player may need it to tell its format.
func extension(u, contentType string) string {
	if parsed, err := url.Parse(u); err == nil {
		ext := strings.ToLower(path.Ext(parsed.Path))
		for _, known := range audioTypes {
			if ext == known {
				return ext
			}
		}
	}
	if media, _, err := mime.ParseMediaType(contentType); err == nil {
		return audioTypes[media]
	}
	return ""
}

// redacted is u without what may be secret in it: a password or a query.
func redacted(u string) string {
	parsed, err := url.Parse(u)
	if err != nil {
		return "the URL"
	}
	parsed.RawQuery, parsed.Fragment = "", ""
	return parsed.Redacted()
}

// keep writes what r has, up to limit bytes, to path in dir: whole or not
// at all, as a player may read it while another writes it.
func keep(dir, path string, r io.Reader, limit int64) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".keeping-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	n, err := io.Copy(f, io.LimitReader(r, limit+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > limit {
		err = fmt.Errorf("over %d MB", limit>>20)
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
