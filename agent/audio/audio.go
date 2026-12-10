// Package audio captures host audio for the or-audio channel (ADR-009
// M4c). Frames are 48 kHz mono signed 16-bit little-endian PCM, ~20 ms
// each (960 samples = 1920 bytes ≈ 768 kbps) — played back in the
// browser via WebAudio. Capture itself is Windows-only WASAPI loopback
// (wasapi_windows.go); this file holds the pure, testable conversion
// between the mix format and that wire format.
package audio

import (
	"encoding/binary"
	"errors"
	"math"
)

// SampleRate and FrameSamples define the wire format: one frame is
// FrameSamples mono samples at SampleRate (20 ms), s16le encoded.
const (
	SampleRate   = 48000
	FrameSamples = 960              // 20 ms of mono audio
	FrameBytes   = FrameSamples * 2 // s16le
)

// Source is one running capture session (WASAPI loopback on Windows).
type Source interface {
	// ReadPacket returns one captured packet converted to the wire
	// format (48 kHz mono s16le), or nil when nothing is pending.
	ReadPacket() ([]byte, error)
	// Stop ends the capture and releases system resources.
	Stop()
}

// Provider constructs a capture Source on demand; nil means this
// platform has no capture support (the or-audio channel is then
// unavailable).
type Provider func() (Source, error)

// LoopbackProvider is the platform capture constructor: set by init on
// Windows (wasapi_windows.go), nil elsewhere.
var LoopbackProvider Provider //nolint:gochecknoglobals // build-tag wiring

// MixFormat describes the WASAPI mix format a capture stream delivers
// when native 48 kHz mono s16 could not be negotiated.
type MixFormat struct {
	Channels    int // 1..8
	SampleRate  int // engine rate (may differ from 48k)
	Bits        int // 16 (s16le) or 32 (float32le)
	SampleCount int // samples per channel in the packet just read
}

// ErrBadFormat reports a mix format this converter does not handle.
var ErrBadFormat = errors.New("unsupported mix format")

// ConvertToMono48k converts one capture packet to 48 kHz mono s16le,
// downmixing channels and linearly resampling when the engine rate
// differs. Output length is ceil(samples * 48000 / rate) samples.
func ConvertToMono48k(pcm []byte, f MixFormat) ([]byte, error) {
	if f.Channels < 1 || f.Channels > 8 || f.SampleRate <= 0 || f.SampleCount <= 0 {
		return nil, ErrBadFormat
	}
	switch f.Bits {
	case 16:
		if len(pcm) < f.SampleCount*f.Channels*2 {
			return nil, ErrBadFormat
		}
		mono := make([]int64, 0, f.SampleCount)
		for i := 0; i < f.SampleCount; i++ {
			var sum int64
			for c := 0; c < f.Channels; c++ {
				off := (i*f.Channels + c) * 2
				sum += int64(int16(binary.LittleEndian.Uint16(pcm[off:])))
			}
			mono = append(mono, sum/int64(f.Channels))
		}
		return resampleAndPack(mono, f.SampleRate), nil
	case 32:
		if len(pcm) < f.SampleCount*f.Channels*4 {
			return nil, ErrBadFormat
		}
		mono := make([]int64, 0, f.SampleCount)
		for i := 0; i < f.SampleCount; i++ {
			var sum float64
			for c := 0; c < f.Channels; c++ {
				off := (i*f.Channels + c) * 4
				sum += float64(math.Float32frombits(binary.LittleEndian.Uint32(pcm[off:])))
			}
			avg := sum / float64(f.Channels)
			mono = append(mono, int64(math.Round(clampf(avg)*32767)))
		}
		return resampleAndPack(mono, f.SampleRate), nil
	default:
		return nil, ErrBadFormat
	}
}

// resampleAndPack linearly resamples mono samples from srcRate to 48 kHz
// and packs them s16le.
func resampleAndPack(mono []int64, srcRate int) []byte {
	if srcRate <= 0 {
		return nil
	}
	outN := len(mono) * SampleRate / srcRate
	if outN <= 0 {
		return nil
	}
	out := make([]byte, outN*2)
	for i := 0; i < outN; i++ {
		pos := float64(i) * float64(srcRate) / float64(SampleRate)
		i0 := int(pos)
		var v float64
		if i0+1 < len(mono) {
			frac := pos - float64(i0)
			v = float64(mono[i0])*(1-frac) + float64(mono[i0+1])*frac
		} else {
			v = float64(mono[i0])
		}
		binary.LittleEndian.PutUint16(out[i*2:], packSample(clampf(v/32767)))
	}
	return out
}

// PackMonoS16 packs already-mono float samples [-1, 1] as s16le.
func PackMonoS16(samples []float64) []byte {
	out := make([]byte, len(samples)*2)
	for i, s := range samples {
		binary.LittleEndian.PutUint16(out[i*2:], packSample(s))
	}
	return out
}

func packSample(v float64) uint16 {
	return uint16(int16(math.Round(clampf(v) * 32767)))
}

func clampf(v float64) float64 {
	return math.Max(-1, math.Min(1, v))
}

// SplitFrames chops one s16le mono stream into wire frames of FrameBytes,
// returning the trailing partial frame (shorter than FrameBytes) last.
func SplitFrames(pcm []byte) [][]byte {
	var frames [][]byte
	for len(pcm) >= FrameBytes {
		frames = append(frames, pcm[:FrameBytes])
		pcm = pcm[FrameBytes:]
	}
	if len(pcm) > 0 {
		frames = append(frames, pcm)
	}
	return frames
}
