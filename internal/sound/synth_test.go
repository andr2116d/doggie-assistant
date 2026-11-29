package sound

import (
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Each of DOGGIE's sounds is a valid WAV file, as long as it should be,
// loud, never clipped, and silent at its ends, where it would click.
func TestOwnSoundsAreLoudCleanWAVs(t *testing.T) {
	for _, tt := range []struct {
		s      Sound
		length time.Duration
	}{{Bell, bellLength}, {Chime, chimeLength}, {Alarm, alarmLength}} {
		t.Run(tt.s.name, func(t *testing.T) {
			data := tt.s.wav()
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
			if got := time.Duration(size/2) * time.Second / sampleRate; got.Round(time.Millisecond) != tt.length {
				t.Errorf("it lasts %s, want %s", got, tt.length)
			}

			var peak, sum float64
			n := size / 2
			sample := func(i int) float64 {
				return float64(int16(binary.LittleEndian.Uint16(data[44+2*i:]))) / math.MaxInt16
			}
			for i := range n {
				peak = max(peak, math.Abs(sample(i)))
				sum += sample(i) * sample(i)
			}
			if peak > headroom+1e-4 || peak < headroom-1e-3 {
				t.Errorf("peak = %.4f, want %.2f", peak, headroom)
			}
			if first, last := sample(0), sample(n-1); first != 0 || math.Abs(last) > 0.01 {
				t.Errorf("it starts at %.3f and ends at %.3f: it would click", first, last)
			}
			// Loud for its peak: a plain sine wave is at 0.71.
			if rms := math.Sqrt(sum / float64(n)); rms < 0.15 {
				t.Errorf("RMS = %.3f, want it louder", rms)
			}
		})
	}
}

// The bell is the one the owner heard and chose: a change to it must be
// meant.
func TestBellStaysAsChosen(t *testing.T) {
	path, err := Bell.file(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := filepath.Base(path); got != "bell-64fe9af9.wav" {
		t.Errorf("the bell is %s now, want bell-64fe9af9.wav", got)
	}
}

// One of DOGGIE's sounds is written once and played from the same file
// after.
func TestOwnSoundIsKeptOnce(t *testing.T) {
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
	if left, _ := filepath.Glob(filepath.Join(dir, ".keeping-*")); len(left) > 0 {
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
