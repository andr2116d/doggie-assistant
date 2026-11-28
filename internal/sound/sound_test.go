package sound

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The bell is a valid WAV file, as long as it should be, loud and never
// clipped.
func TestBellIsALoudCleanWAV(t *testing.T) {
	data := Bell.wav()
	if string(data[:4]) != "RIFF" || string(data[8:16]) != "WAVEfmt " || string(data[36:40]) != "data" {
		t.Fatalf("not a WAV file: % x", data[:44])
	}
	if got := binary.LittleEndian.Uint32(data[4:]); int(got) != len(data)-8 {
		t.Errorf("RIFF size = %d, want %d", got, len(data)-8)
	}
	size := int(binary.LittleEndian.Uint32(data[40:]))
	if size != len(data)-44 {
		t.Errorf("data size = %d, want %d", size, len(data)-44)
	}
	if got, want := time.Duration(size/2)*time.Second/sampleRate, bellLength; got.Round(time.Millisecond) != want {
		t.Errorf("it lasts %s, want %s", got, want)
	}

	var peak, sum float64
	n := size / 2
	for i := range n {
		v := float64(int16(binary.LittleEndian.Uint16(data[44+2*i:]))) / math.MaxInt16
		peak = max(peak, math.Abs(v))
		sum += v * v
	}
	if peak > headroom+1e-4 || peak < headroom-1e-3 {
		t.Errorf("peak = %.4f, want %.2f", peak, headroom)
	}
	if first, last := int16(binary.LittleEndian.Uint16(data[44:])), int16(binary.LittleEndian.Uint16(data[len(data)-2:])); first != 0 || last > 100 || last < -100 {
		t.Errorf("it starts at %d and ends at %d: it would click", first, last)
	}
	// Loud for its peak: a plain sine wave is at 0.71.
	if rms := math.Sqrt(sum / float64(n)); rms < 0.25 {
		t.Errorf("RMS = %.3f, want it louder", rms)
	}
}

// A sound is written once and played from the same file after.
func TestSoundIsKeptOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sounds")
	path, err := Bell.file(dir)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != string(Bell.wav()) {
		t.Fatalf("kept %d bytes (%v), want the bell's %d", len(data), err, len(Bell.wav()))
	}
	stat, _ := os.Stat(path)
	again, err := Bell.file(dir)
	if err != nil || again != path {
		t.Fatalf("second time at %q (%v), want %q", again, err, path)
	}
	if now, _ := os.Stat(again); !now.ModTime().Equal(stat.ModTime()) {
		t.Error("the sound was written again")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.tmp")); len(left) > 0 {
		t.Errorf("left behind %v", left)
	}
}

// A file cut short, as by a crash while another chat wrote it, is written
// whole again.
func TestCutSoundIsWrittenAgain(t *testing.T) {
	dir := t.TempDir()
	path, err := Bell.file(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := Bell.file(dir); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); len(data) != len(Bell.wav()) {
		t.Errorf("kept %d bytes, want %d", len(data), len(Bell.wav()))
	}
}

// Plays the bell for real: DOGGIE_REAL_SOUND=1 go test -run Real ./internal/sound/
func TestRealBellPlays(t *testing.T) {
	if os.Getenv("DOGGIE_REAL_SOUND") == "" {
		t.Skip("set DOGGIE_REAL_SOUND=1 to hear the bell")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := Play(ctx, Bell); err != nil {
		t.Fatal(err)
	}
}
