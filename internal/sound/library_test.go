package sound

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakePlayers puts players on PATH that write down each file they are
// given in the returned log, fail on a file whose name says "broken", and
// play a file whose name says "long" until they are stopped.
func fakePlayers(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake players are shell scripts")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "played")
	script := `#!/bin/sh
for f; do :; done
echo "$f" >> '` + log + `'
case "${f##*/}" in
*broken*) echo "cannot play" >&2; exit 1 ;;
*long*) exec sleep 30 ;;
esac
`
	for _, name := range []string{"afplay", "mpv", "ffplay", "pw-play", "paplay", "aplay"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+"/bin"+string(os.PathListSeparator)+"/usr/bin")
	return log
}

// played is every file the fake players were given, by name.
func played(t *testing.T, log string) []string {
	t.Helper()
	data, _ := os.ReadFile(log)
	var names []string
	for line := range strings.Lines(string(data)) {
		names = append(names, filepath.Base(strings.TrimSpace(line)))
	}
	return names
}

func audioFile(t *testing.T, name string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("audio"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNamesListDOGGIEsOwnFirst(t *testing.T) {
	got := Names(map[string]string{"song": "/a.mp3", "rooster": "https://example.com/r.mp3"})
	if want := []string{"bell", "chime", "alarm", "rooster", "song"}; !slices.Equal(got, want) {
		t.Errorf("Names = %v, want %v", got, want)
	}
}

func TestPlaysDOGGIEsAndTheUsersSounds(t *testing.T) {
	log := fakePlayers(t)
	l := NewLibrary(map[string]string{"song": audioFile(t, "song.mp3")}, t.TempDir())
	for _, name := range []string{"chime", "alarm", "song"} {
		if err := l.Play(context.Background(), name); err != nil {
			t.Errorf("Play(%s): %v", name, err)
		}
	}
	got := played(t, log)
	if len(got) != 3 || !strings.HasPrefix(got[0], "chime-") || !strings.HasPrefix(got[1], "alarm-") || got[2] != "song.mp3" {
		t.Errorf("played %v, want the chime, the alarm and song.mp3", got)
	}
}

// What can't be played has the bell stand in, and says why.
func TestBellStandsInForWhatCantPlay(t *testing.T) {
	for _, tt := range []struct {
		name, where, why string
	}{
		{"unknown", "", `no sound is called "unknown"`},
		{"gone", "/nowhere/gone.mp3", "no such file"},
		{"broken", "broken.mp3", "cannot play"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			log := fakePlayers(t)
			own := map[string]string{}
			switch tt.where {
			case "":
			case "broken.mp3":
				own[tt.name] = audioFile(t, tt.where)
			default:
				own[tt.name] = tt.where
			}
			err := NewLibrary(own, t.TempDir()).Play(context.Background(), tt.name)
			if _, ok := errors.AsType[*StandInError](err); !ok || !strings.Contains(err.Error(), tt.why) {
				t.Errorf("err = %v, want the bell to stand in because %s", err, tt.why)
			}
			if got := played(t, log); len(got) == 0 || !strings.HasPrefix(got[len(got)-1], "bell-") {
				t.Errorf("played %v, want the bell last", got)
			}
		})
	}
}

// A sound stopped while it plays is over: nothing stands in for it.
func TestStoppedSoundEnds(t *testing.T) {
	log := fakePlayers(t)
	l := NewLibrary(map[string]string{"long": audioFile(t, "long.mp3")}, t.TempDir())
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- l.Play(ctx, "long") }()
	for len(played(t, log)) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want it stopped", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the sound didn't stop")
	}
	if got := played(t, log); len(got) != 1 {
		t.Errorf("played %v, want only the long one", got)
	}
}

func TestNoPlayer(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if err := NewLibrary(nil, t.TempDir()).Play(context.Background(), "bell"); !errors.Is(err, ErrNoPlayer) {
		t.Errorf("err = %v, want ErrNoPlayer", err)
	}
}

// soundServer serves audio at /song, and counts how often it is asked for.
func soundServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var asked atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		switch r.URL.Path {
		case "/song":
			w.Header().Set("Content-Type", "audio/mpeg")
			w.Write([]byte("an mp3"))
		case "/big":
			w.Write(make([]byte, 2048))
		case "/away":
			http.Redirect(w, r, "http://example.com/song?token=secret", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &asked
}

// fetchingFrom has l trust srv's certificate.
func fetchingFrom(l *Library, srv *httptest.Server) *Library {
	check := l.client.CheckRedirect
	l.client = srv.Client()
	l.client.CheckRedirect = check
	return l
}

// A sound at a URL is fetched once, kept with an extension a player knows
// it by, and played from there.
func TestSoundAtAURLIsFetchedOnce(t *testing.T) {
	log := fakePlayers(t)
	srv, asked := soundServer(t)
	l := fetchingFrom(NewLibrary(map[string]string{"rooster": srv.URL + "/song"}, t.TempDir()), srv)

	for range 2 {
		if err := l.Fetch(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := asked.Load(); n != 1 {
		t.Errorf("fetched %d times, want once", n)
	}
	if err := l.Play(context.Background(), "rooster"); err != nil {
		t.Fatal(err)
	}
	if got := played(t, log); len(got) != 1 || !strings.HasPrefix(got[0], "fetched-") || filepath.Ext(got[0]) != ".mp3" {
		t.Errorf("played %v, want the fetched mp3", got)
	}
}

// A sound not fetched yet has the bell stand in, and is fetched for the
// next time.
func TestSoundNotFetchedYetIsFetchedForNextTime(t *testing.T) {
	log := fakePlayers(t)
	srv, _ := soundServer(t)
	l := fetchingFrom(NewLibrary(map[string]string{"rooster": srv.URL + "/song"}, t.TempDir()), srv)

	if _, ok := errors.AsType[*StandInError](l.Play(context.Background(), "rooster")); !ok {
		t.Fatal("the bell didn't stand in")
	}
	for i := 0; ; i++ {
		if _, ok := l.fetched(srv.URL + "/song"); ok {
			break
		}
		if i == 200 {
			t.Fatal("it was never fetched")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := l.Play(context.Background(), "rooster"); err != nil {
		t.Fatal(err)
	}
	if got := played(t, log); len(got) != 2 || !strings.HasPrefix(got[1], "fetched-") {
		t.Errorf("played %v, want the bell, then the song", got)
	}
}

// What can't be fetched isn't kept, and the error keeps a URL's secrets.
func TestFetchRefuses(t *testing.T) {
	defer func(old int64) { maxFetch = old }(maxFetch)
	maxFetch = 1024
	for _, tt := range []struct{ path, why string }{
		{"/big", "over"},
		{"/missing?key=secret", "404"},
		{"/away", "not https"},
	} {
		t.Run(tt.path, func(t *testing.T) {
			srv, _ := soundServer(t)
			dir := t.TempDir()
			l := fetchingFrom(NewLibrary(map[string]string{"x": srv.URL + tt.path}, dir), srv)
			err := l.Fetch(context.Background())
			if err == nil || !strings.Contains(err.Error(), tt.why) {
				t.Errorf("err = %v, want %s", err, tt.why)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Errorf("the error tells a secret: %v", err)
			}
			if files, _ := os.ReadDir(dir); len(files) > 0 {
				t.Errorf("kept %v", files)
			}
		})
	}
}

// Plays the bell for real: DOGGIE_REAL_SOUND=1 go test -run Real ./internal/sound/
// DOGGIE_REAL_SOUND=chime plays another of DOGGIE's sounds.
func TestRealSoundPlays(t *testing.T) {
	name := os.Getenv("DOGGIE_REAL_SOUND")
	switch name {
	case "":
		t.Skip("set DOGGIE_REAL_SOUND=1, or to a sound's name, to hear it")
	case "1":
		name = "bell"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := NewLibrary(nil, t.TempDir()).Play(ctx, name); err != nil {
		t.Fatal(err)
	}
}
