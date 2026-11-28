package sound

import (
	"encoding/binary"
	"math"
	"time"
)

// sampleRate is how many samples a second every sound has.
const sampleRate = 44100

// partial is one of the tones a struck bell rings with: at ratio times its
// pitch, starting at gain and fading by e every decay.
type partial struct {
	ratio, gain float64
	decay       time.Duration
}

// The bell's shape. Its pitch is high, where small speakers are loudest
// and it cuts through speech; its higher tones die first, as on a bell
// of metal, whose tones are not whole multiples of the lowest.
const (
	bellPitch  = 1320.0 // Hz
	bellLength = 1500 * time.Millisecond
	// bellDrive rounds off the peaks so the bell can be louder for the same
	// peak, which is all a file can raise: the speakers' volume is the
	// user's.
	bellDrive = 2.5
)

var bellPartials = []partial{
	{ratio: 1, gain: 1, decay: 700 * time.Millisecond},
	{ratio: 2.76, gain: 0.6, decay: 300 * time.Millisecond},
	{ratio: 5.4, gain: 0.35, decay: 120 * time.Millisecond},
	{ratio: 8.93, gain: 0.2, decay: 50 * time.Millisecond},
}

// Fades at both ends, so the speaker doesn't click as the sound starts or
// stops.
const (
	attack  = 3 * time.Millisecond
	release = 60 * time.Millisecond
)

// bell is the bell's samples, as loud as they can be without clipping.
func bell() []float64 {
	n := sampleCount(bellLength)
	out := make([]float64, n)
	for i := range out {
		t := float64(i) / sampleRate
		var v float64
		for _, p := range bellPartials {
			v += p.gain * math.Exp(-t/p.decay.Seconds()) * math.Sin(2*math.Pi*bellPitch*p.ratio*t)
		}
		out[i] = math.Tanh(bellDrive*v) * fade(i, n)
	}
	return normalize(out)
}

// fade is how much of sample i of n is heard, after the fades at both ends.
func fade(i, n int) float64 {
	in, out := sampleCount(attack), sampleCount(release)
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
