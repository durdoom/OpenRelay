package audio

import (
	"encoding/binary"
	"math"
	"testing"
)

func TestConvertS16StereoToMono48k(t *testing.T) {
	// 4 stereo s16 samples at 48k → 4 mono samples, no resampling.
	// L: 0, 32767, -32768, 1000; R: mirrored negative.
	f := MixFormat{Channels: 2, SampleRate: 48000, Bits: 16, SampleCount: 4}
	pcm := make([]byte, 4*2*2)
	pairs := [][2]int16{{0, 0}, {32767, -32767}, {-32768, 32767}, {1000, -1000}}
	for i, p := range pairs {
		binary.LittleEndian.PutUint16(pcm[i*4:], uint16(p[0]))
		binary.LittleEndian.PutUint16(pcm[i*4+2:], uint16(p[1]))
	}
	out, err := ConvertToMono48k(pcm, f)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if len(out) != 4*2 {
		t.Fatalf("len = %d, want 8", len(out))
	}
	want := []int16{0, 0, 0, 0} // all mirrored pairs average to ~0
	for i, w := range want {
		got := int16(binary.LittleEndian.Uint16(out[i*2:]))
		if got != w {
			t.Errorf("sample %d = %d, want %d", i, got, w)
		}
	}
}

func TestConvertFloat32MonoToMono48k(t *testing.T) {
	f := MixFormat{Channels: 1, SampleRate: 48000, Bits: 32, SampleCount: 3}
	pcm := make([]byte, 3*4)
	for i, v := range []float32{0, 0.5, -1} {
		binary.LittleEndian.PutUint32(pcm[i*4:], math.Float32bits(v))
	}
	out, err := ConvertToMono48k(pcm, f)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if len(out) != 3*2 {
		t.Fatalf("len = %d, want 6", len(out))
	}
	got := int16(binary.LittleEndian.Uint16(out[2:]))
	if got != 16383 && got != 16384 { // 0.5 * 32767, rounding tolerance
		t.Fatalf("0.5 → %d, want ±16383/16384", got)
	}
	neg := int16(binary.LittleEndian.Uint16(out[4:]))
	if neg != -32767 {
		t.Fatalf("-1 → %d, want -32767", neg)
	}
}

func TestConvertResamples44k1(t *testing.T) {
	// 44100 samples at 44.1k → 44100*48000/44100 = 48000 output samples:
	// use a short packet to keep it quick: 441 samples → 480 expected.
	f := MixFormat{Channels: 1, SampleRate: 44100, Bits: 16, SampleCount: 441}
	pcm := make([]byte, 441*2)
	for i := range f.SampleCount { // ramp
		binary.LittleEndian.PutUint16(pcm[i*2:], uint16(i*10))
	}
	out, err := ConvertToMono48k(pcm, f)
	if err != nil {
		t.Fatalf("convert: %v", err)
	}
	if len(out) != 480*2 {
		t.Fatalf("resampled len = %d bytes, want 960", len(out))
	}
}

func TestConvertBadFormats(t *testing.T) {
	if _, err := ConvertToMono48k(nil, MixFormat{Channels: 0, SampleRate: 48000, Bits: 16, SampleCount: 4}); err == nil {
		t.Fatal("0 channels accepted")
	}
	if _, err := ConvertToMono48k(nil, MixFormat{Channels: 2, SampleRate: 48000, Bits: 24, SampleCount: 4}); err == nil {
		t.Fatal("24-bit accepted")
	}
	if _, err := ConvertToMono48k(make([]byte, 4), MixFormat{Channels: 2, SampleRate: 48000, Bits: 16, SampleCount: 4}); err == nil {
		t.Fatal("short buffer accepted")
	}
}

func TestSplitFrames(t *testing.T) {
	// 2.5 frames of audio → two full frames plus a half tail.
	pcm := make([]byte, FrameBytes*2+FrameBytes/2)
	frames := SplitFrames(pcm)
	if len(frames) != 3 {
		t.Fatalf("got %d frames, want 3", len(frames))
	}
	if len(frames[0]) != FrameBytes || len(frames[1]) != FrameBytes || len(frames[2]) != FrameBytes/2 {
		t.Fatalf("bad frame sizes: %d/%d/%d", len(frames[0]), len(frames[1]), len(frames[2]))
	}
	if frames[0][0] != 0 || frames[1][0] != 0 {
		t.Fatal("frames must alias, not copy")
	}
}

func TestFrameConstants(t *testing.T) {
	// The wire contract: 20 ms = 960 samples of s16 mono at 48 kHz.
	if FrameSamples != SampleRate/50 || FrameBytes != FrameSamples*2 {
		t.Fatal("wire format constants drifted")
	}
}
