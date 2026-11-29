package sound

import (
	"encoding/binary"
	"math"
	"time"
)

// sampleRate is how many samples a second DOGGIE's own sounds have.
const sampleRate = 44100

// partial is one of the tones a struck bell rings with: at ratio times its
// pitch, starting at gain and fading by e every decay.
type partial struct {
	ratio, gain float64
	decay       time.Duration
}

// The bell: a small bell of metal, struck once. Its pitch is high, where
// small speakers are loudest and it cuts through speech; its higher tones,
// not whole multiples of the lowest as on a bell of metal, die first.
const (
	bellPitch  = 1320.0 // Hz
	bellLength = 1500 * time.Millisecond
)

var bellPartials = []partial{
	{ratio: 1, gain: 1, decay: 700 * time.Millisecond},
	{ratio: 2.76, gain: 0.6, decay: 300 * time.Millisecond},
	{ratio: 5.4, gain: 0.35, decay: 120 * time.Millisecond},
	{ratio: 8.93, gain: 0.2, decay: 50 * time.Millisecond},
}

// The chime: two notes going down, as a door chime, softer than the bell:
// its tones are whole multiples of its pitch.
const (
	chimeHigh   = 1318.5 // Hz, an E
	chimeLow    = 1046.5 // Hz, the C below
	chimeSecond = 450 * time.Millisecond
	chimeLength = 2200 * time.Millisecond
)

var chimePartials = []partial{
	{ratio: 1, gain: 1, decay: 900 * time.Millisecond},
	{ratio: 2, gain: 0.3, decay: 400 * time.Millisecond},
	{ratio: 3, gain: 0.12, decay: 200 * time.Millisecond},
}

// The alarm: three pairs of quick beeps, nearly square, the most urgent.
const (
	alarmPitch  = 2000.0 // Hz
	alarmBeep   = 100 * time.Millisecond
	alarmGap    = 50 * time.Millisecond  // between the two beeps of a pair
	alarmEvery  = 600 * time.Millisecond // from one pair to the next
	alarmPairs  = 3
	alarmLength = 1600 * time.Millisecond
)

// How hard each sound is driven: rounding off its peaks makes it louder for
// the same peak, which is all a sound can raise, since the speakers' volume
// is the user's. The more, the harsher.
const (
	bellDrive  = 2.5
	chimeDrive = 1.5
	alarmDrive = 4
)

func bell() []float64 {
	out := make([]float64, sampleCount(bellLength))
	strike(out, 0, bellPitch, bellPartials)
	return finish(out, bellDrive)
}

func chime() []float64 {
	out := make([]float64, sampleCount(chimeLength))
	strike(out, 0, chimeHigh, chimePartials)
	strike(out, chimeSecond, chimeLow, chimePartials)
	return finish(out, chimeDrive)
}

func alarm() []float64 {
	out := make([]float64, sampleCount(alarmLength))
	for pair := range alarmPairs {
		start := time.Duration(pair) * alarmEvery
		beep(out, start)
		beep(out, start+alarmBeep+alarmGap)
	}
	return finish(out, alarmDrive)
}

// strike adds to out a bell with partials around pitch, struck at.
func strike(out []float64, at time.Duration, pitch float64, partials []partial) {
	for i := sampleCount(at); i < len(out); i++ {
		t := float64(i-sampleCount(at)) / sampleRate
		for _, p := range partials {
			out[i] += p.gain * math.Exp(-t/p.decay.Seconds()) * math.Sin(2*math.Pi*pitch*p.ratio*t)
		}
	}
}

// beep adds to out one of the alarm's beeps, starting at.
func beep(out []float64, at time.Duration) {
	start, n := sampleCount(at), sampleCount(alarmBeep)
	for i := range n {
		if start+i >= len(out) {
			return
		}
		t := float64(i) / sampleRate
		out[start+i] += fade(i, n) * (math.Sin(2*math.Pi*alarmPitch*t) + 0.3*math.Sin(2*math.Pi*2*alarmPitch*t))
	}
}

// finish drives s, fades its ends and makes it as loud as it can be without
// clipping.
func finish(s []float64, drive float64) []float64 {
	for i, v := range s {
		s[i] = math.Tanh(drive*v) * fade(i, len(s))
	}
	return normalize(s)
}

// Fades at both ends of a sound, or of one of its beeps, so the speaker
// doesn't click as it starts or stops.
const (
	attack  = 3 * time.Millisecond
	release = 5 * time.Millisecond
	// tail is the release at the end of a whole sound, still ringing there.
	tail = 60 * time.Millisecond
)

// fade is how much of sample i of n is heard, after the fades at both ends.
func fade(i, n int) float64 {
	in, out := sampleCount(attack), sampleCount(release)
	if n > sampleCount(time.Second) {
		out = sampleCount(tail)
	}
	switch {
	case i < in:
		return float64(i) / float64(in)
	case i >= n-out:
		return float64(n-i) / float64(out)
	}
	return 1
}

func sampleCount(d time.Duration) int { return int(d.Seconds() * sampleRate) }

// headroom is how far below full scale a sound peaks: some players clip
// right at it.
const headroom = 0.98

// normalize scales s so its loudest sample is at the headroom.
func normalize(s []float64) []float64 {
	var peak float64
	for _, v := range s {
		peak = max(peak, math.Abs(v))
	}
	if peak == 0 {
		return s
	}
	for i := range s {
		s[i] *= headroom / peak
	}
	return s
}

// encodeWAV is samples, between -1 and 1, as a mono 16-bit WAV file.
func encodeWAV(samples []float64) []byte {
	const (
		channels   = 1
		bits       = 16
		blockAlign = channels * bits / 8
	)
	size := len(samples) * blockAlign
	b := make([]byte, 0, 44+size)
	b = append(b, "RIFF"...)
	b = binary.LittleEndian.AppendUint32(b, uint32(36+size))
	b = append(b, "WAVEfmt "...)
	b = binary.LittleEndian.AppendUint32(b, 16) // the size of what follows
	b = binary.LittleEndian.AppendUint16(b, 1)  // PCM
	b = binary.LittleEndian.AppendUint16(b, channels)
	b = binary.LittleEndian.AppendUint32(b, sampleRate)
	b = binary.LittleEndian.AppendUint32(b, sampleRate*blockAlign)
	b = binary.LittleEndian.AppendUint16(b, blockAlign)
	b = binary.LittleEndian.AppendUint16(b, bits)
	b = append(b, "data"...)
	b = binary.LittleEndian.AppendUint32(b, uint32(size))
	for _, v := range samples {
		b = binary.LittleEndian.AppendUint16(b, uint16(int16(math.Round(max(-1, min(1, v))*math.MaxInt16))))
	}
	return b
}
