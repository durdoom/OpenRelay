//go:build windows

// WASAPI loopback capture via raw COM vtables (pure Go, no CGO), in the
// spirit of the input injector's syscall approach. Shared-mode loopback
// of the default render endpoint; frames converted to 48 kHz mono s16le
// (see audio.go).
package audio

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	ole32              = windows.NewLazySystemDLL("ole32.dll")
	procCoInitialize   = ole32.NewProc("CoInitializeEx")
	procCoUninitialize = ole32.NewProc("CoUninitialize")
	procCoCreateInst   = ole32.NewProc("CoCreateInstance")
)

const (
	coinitMultithreaded = 0x0
	clsctxAll           = 0x17 // CLSCTX_INPROC_SERVER|LOCAL_SERVER|REMOTE_SERVER
	// Loopback flag: capture what the render endpoint plays.
	audclntStreamFlagsLoopback = 0x00020000
	// 1 second of buffer in 100 ns units.
	bufferDurationHNS = 10_000_000
)

var (
	// CLSID_MMDeviceEnumerator {BCDE0395-E52F-467C-8E3D-C4579291692E}
	clsidMMDeviceEnumerator = windows.GUID{
		Data1: 0xBCDE0395, Data2: 0xE52F, Data3: 0x467C,
		Data4: [8]byte{0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E},
	}
	// IID_IMMDeviceEnumerator {A95664D2-9614-4F35-A746-DE8DB63617E4}
	iidMMDeviceEnumerator = windows.GUID{
		Data1: 0xA95664D2, Data2: 0x9614, Data3: 0x4F35,
		Data4: [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE4},
	}
	// IID_IAudioClient {1CB9AD4C-DBFA-4C32-B178-C2F568A703B2}
	iidIAudioClient = windows.GUID{
		Data1: 0x1CB9AD4C, Data2: 0xDBFA, Data3: 0x4C32,
		Data4: [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2},
	}
	// IID_IAudioCaptureClient {C8ADBD64-E71E-48A0-A4DE-185C395CD317}
	iidIAudioCaptureClient = windows.GUID{
		Data1: 0xC8ADBD64, Data2: 0xE71E, Data3: 0x48A0,
		Data4: [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17},
	}
)

// vtable is a COM interface pointer: *object → vtable → method pointers.
func vtable(obj unsafe.Pointer, index int) uintptr {
	vt := *(*unsafe.Pointer)(obj)
	return *(*uintptr)(unsafe.Add(vt, uintptr(index)*unsafe.Sizeof(uintptr(0))))
}

func call(obj unsafe.Pointer, index int, args ...uintptr) (uintptr, uintptr, error) {
	return syscall.SyscallN(vtable(obj, index), append([]uintptr{uintptr(obj)}, args...)...)
}

// waveFormatEx mirrors WAVEFORMATEX.
type waveFormatEx struct {
	FormatTag      uint16
	Channels       uint16
	SamplesPerSec  uint32
	AvgBytesPerSec uint32
	BlockAlign     uint16
	BitsPerSample  uint16
	ExtraSize      uint16
}

// Capture is one loopback capture session.
type Capture struct {
	mu      sync.Mutex
	started bool
	stopped bool
	client  unsafe.Pointer // IAudioClient*
	capture unsafe.Pointer // IAudioCaptureClient*
	mix     MixFormat
	release func() // uninitializes COM when the capture ends
}

func init() { LoopbackProvider = loopbackProvider }

// LoopbackProvider wires Config.Audio: it constructs one loopback
// capture session on demand.
func loopbackProvider() (Source, error) { return StartLoopback() }

// StartLoopback initializes COM, binds to the default render endpoint and
// starts a shared-mode loopback capture.
func StartLoopback() (*Capture, error) {
	if r1, _, _ := procCoInitialize.Call(0, coinitMultithreaded); r1 != 0 {
		// S_FALSE (1) = already initialized — fine. Real failures are
		// RPC_E_CHANGED_MODE (0x80010106) and worse.
		if r1 != 1 {
			return nil, fmt.Errorf("CoInitializeEx: 0x%x", r1)
		}
	}
	c := &Capture{release: func() { _, _, _ = procCoUninitialize.Call() }}

	var enum unsafe.Pointer
	r1, _, _ := procCoCreateInst.Call(
		uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, clsctxAll,
		uintptr(unsafe.Pointer(&iidMMDeviceEnumerator)), uintptr(unsafe.Pointer(&enum)))
	if r1 != 0 {
		c.finishCOM()
		return nil, fmt.Errorf("CoCreateInstance(MMDeviceEnumerator): 0x%x", r1)
	}

	// IMMDeviceEnumerator::GetDefaultAudioEndpoint = vtable[4]
	// (eRender=0, eMultimedia=1).
	var dev unsafe.Pointer
	if r1, _, _ := call(enum, 4, 0, 1, uintptr(unsafe.Pointer(&dev))); r1 != 0 {
		releaseCOM(enum)
		c.finishCOM()
		return nil, fmt.Errorf("GetDefaultAudioEndpoint: 0x%x", r1)
	}
	releaseCOM(enum) // the device holds its own reference chain

	// IMMDevice::Activate = vtable[3].
	var client unsafe.Pointer
	if r1, _, _ := call(dev, 3, uintptr(unsafe.Pointer(&iidIAudioClient)), clsctxAll, 0, uintptr(unsafe.Pointer(&client))); r1 != 0 {
		releaseCOM(dev)
		c.finishCOM()
		return nil, fmt.Errorf("IMMDevice::Activate: 0x%x", r1)
	}
	releaseCOM(dev)

	// Try the wire format natively (48 kHz mono s16); the shared engine
	// converts. Fall back to the mix format + Go-side conversion.
	native := waveFormatEx{
		FormatTag:      1, // WAVE_FORMAT_PCM
		Channels:       1,
		SamplesPerSec:  SampleRate,
		AvgBytesPerSec: SampleRate * 2,
		BlockAlign:     2,
		BitsPerSample:  16,
	}
	mix := MixFormat{Channels: 1, SampleRate: SampleRate, Bits: 16}
	if r1, _, _ := call(client, 3, 0, audclntStreamFlagsLoopback, bufferDurationHNS, 0, uintptr(unsafe.Pointer(&native)), 0); r1 != 0 {
		// AUDCLNT_E_UNSUPPORTED_FORMAT or anything else: use the mix format.
		var mixFmt *waveFormatEx
		if r1, _, _ := call(client, 8, uintptr(unsafe.Pointer(&mixFmt))); r1 != 0 || mixFmt == nil {
			releaseCOM(client)
			c.finishCOM()
			return nil, fmt.Errorf("GetMixFormat: 0x%x", r1)
		}
		defer coTaskMemFree(uintptr(unsafe.Pointer(mixFmt)))
		if r1, _, _ := call(client, 3, 0, audclntStreamFlagsLoopback, bufferDurationHNS, 0, uintptr(unsafe.Pointer(mixFmt)), 0); r1 != 0 {
			releaseCOM(client)
			c.finishCOM()
			return nil, fmt.Errorf("Initialize(loopback, mix format): 0x%x", r1)
		}
		mix = MixFormat{
			Channels:   int(mixFmt.Channels),
			SampleRate: int(mixFmt.SamplesPerSec),
			Bits:       int(mixFmt.BitsPerSample),
		}
	}
	c.mix = mix

	// IAudioClient::GetService = vtable[14] → IAudioCaptureClient.
	var capture unsafe.Pointer
	if r1, _, _ := call(client, 14, uintptr(unsafe.Pointer(&iidIAudioCaptureClient)), uintptr(unsafe.Pointer(&capture))); r1 != 0 {
		releaseCOM(client)
		c.finishCOM()
		return nil, fmt.Errorf("GetService(IAudioCaptureClient): 0x%x", r1)
	}

	// IAudioClient::Start = vtable[10].
	if r1, _, _ := call(client, 10); r1 != 0 {
		releaseCOM(capture)
		releaseCOM(client)
		c.finishCOM()
		return nil, fmt.Errorf("IAudioClient::Start: 0x%x", r1)
	}
	c.client = client
	c.capture = capture
	c.started = true
	return c, nil
}

// ReadPacket returns one capture packet converted to 48 kHz mono s16le,
// or nil when no audio is pending (poll again shortly).
func (c *Capture) ReadPacket() ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stopped || c.capture == nil {
		return nil, errors.New("capture stopped")
	}
	// IAudioCaptureClient::GetNextPacketSize = vtable[5].
	var packets uint32
	if r1, _, _ := call(c.capture, 5, uintptr(unsafe.Pointer(&packets))); r1 != 0 {
		return nil, fmt.Errorf("GetNextPacketSize: 0x%x", r1)
	}
	if packets == 0 {
		return nil, nil
	}
	// IAudioCaptureClient::GetBuffer = vtable[3].
	var data *byte
	var frames, flags uint32
	if r1, _, _ := call(c.capture, 3, uintptr(unsafe.Pointer(&data)),
		uintptr(unsafe.Pointer(&frames)), uintptr(unsafe.Pointer(&flags)),
		uintptr(unsafe.Pointer(&flags)) /* devPos aliased; unused */); r1 != 0 {
		return nil, fmt.Errorf("GetBuffer: 0x%x", r1)
	}
	pkt := MixFormat{
		Channels:    c.mix.Channels,
		SampleRate:  c.mix.SampleRate,
		Bits:        c.mix.Bits,
		SampleCount: int(frames),
	}
	var out []byte
	if data != nil && frames > 0 {
		buf := unsafe.Slice(data, int(frames)*pkt.Channels*(pkt.Bits/8))
		var err error
		out, err = ConvertToMono48k(buf, pkt)
		if err != nil {
			out = nil
		}
	}
	// IAudioCaptureClient::ReleaseBuffer = vtable[4].
	_, _, _ = call(c.capture, 4, uintptr(frames))
	return out, nil
}

// Stop ends the capture and releases every COM object.
func (c *Capture) Stop() {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return
	}
	c.stopped = true
	client, capture := c.client, c.capture
	c.client, c.capture = nil, nil
	c.mu.Unlock()
	if client != nil {
		_, _, _ = call(client, 11) // Stop
	}
	if capture != nil {
		releaseCOM(capture)
	}
	if client != nil {
		releaseCOM(client)
	}
	c.finishCOM()
}

func (c *Capture) finishCOM() {
	if c.release != nil {
		c.release()
		c.release = nil
	}
}

func releaseCOM(obj unsafe.Pointer) {
	if obj == nil {
		return
	}
	_, _, _ = call(obj, 2) // IUnknown::Release
}

func coTaskMemFree(p uintptr) {
	_, _, _ = ole32.NewProc("CoTaskMemFree").Call(p)
}

// SilenceDetector is a cheap test helper: reports whether the frame
// carries any non-zero sample.
func SilenceDetector(frame []byte) bool {
	for i := 0; i+1 < len(frame); i += 2 {
		if binary.LittleEndian.Uint16(frame[i:]) != 0 {
			return false
		}
	}
	return true
}
