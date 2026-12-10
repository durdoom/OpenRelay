// Package frames implements the M1 wire format for JPEG screen frames
// carried over a WebRTC DataChannel (ADR-003): one frame is split into
// ordered 16 KiB chunks with a 13-byte binary header, reassembled in the
// controller.
package frames

import (
	"encoding/binary"
	"errors"
)

// Header layout: [u32 seq][u8 flags][u16 chunkIdx][u16 chunkCount][u16 len]
const (
	HeaderSize = 13

	FlagFirst uint8 = 1 << 0
	FlagLast  uint8 = 1 << 1

	// ChunkSize is the payload size of one chunk. 16 KiB is far below every
	// SCTP user message limit in pion and browsers.
	ChunkSize = 16 * 1024

	// MaxFrameBytes guards against runaway allocations on reassembly.
	MaxFrameBytes = 8 * 1024 * 1024
)

// ErrTooLarge is returned by Chunk when a frame exceeds MaxFrameBytes.
var ErrTooLarge = errors.New("frame too large")

// Chunk splits one JPEG payload into wire chunks. All chunks of a frame
// share the same seq; the receiver concatenates chunkIdx 0..n-1 in order
// (the DataChannel is ordered and reliable, so no reordering occurs).
func Chunk(seq uint32, jpeg []byte) ([][]byte, error) {
	if len(jpeg) == 0 {
		return nil, errors.New("empty frame")
	}
	if len(jpeg) > MaxFrameBytes {
		return nil, ErrTooLarge
	}
	count := (len(jpeg) + ChunkSize - 1) / ChunkSize
	out := make([][]byte, count)
	for i := range count {
		start := i * ChunkSize
		end := start + ChunkSize
		if end > len(jpeg) {
			end = len(jpeg)
		}
		buf := make([]byte, HeaderSize, HeaderSize+(end-start))
		binary.BigEndian.PutUint32(buf[0:4], seq)
		buf[4] = 0
		if i == 0 {
			buf[4] |= FlagFirst
		}
		if i == count-1 {
			buf[4] |= FlagLast
		}
		binary.BigEndian.PutUint16(buf[5:7], uint16(i))
		binary.BigEndian.PutUint16(buf[7:9], uint16(count))
		binary.BigEndian.PutUint16(buf[11:13], uint16(end-start))
		out[i] = append(buf, jpeg[start:end]...)
	}
	return out, nil
}

// Reassembler collects chunks on the controller side. It is single-threaded
// by design: feed it exactly the ordered DataChannel messages.
type Reassembler struct {
	buf    []byte
	seq    uint32
	count  uint16
	got    uint16
	active bool
}

// NewReassembler returns a ready reassembler.
func NewReassembler() *Reassembler { return &Reassembler{} }

// ErrStaleFrame means a chunk belongs to an already-finished frame (dropped
// by backpressure on the sender). The chunk is ignored; receiving continues.
var ErrStaleFrame = errors.New("chunk from already-completed frame")

// Feed takes one wire chunk and returns a complete JPEG payload when the
// last chunk of a frame arrives, otherwise (nil, nil).
func (r *Reassembler) Feed(chunk []byte) ([]byte, error) {
	if len(chunk) < HeaderSize {
		return nil, errors.New("short chunk header")
	}
	seq := binary.BigEndian.Uint32(chunk[0:4])
	flags := chunk[4]
	idx := binary.BigEndian.Uint16(chunk[5:7])
	count := binary.BigEndian.Uint16(chunk[7:9])
	n := int(binary.BigEndian.Uint16(chunk[11:13]))
	if len(chunk)-HeaderSize != n {
		return nil, errors.New("chunk length mismatch")
	}
	if count == 0 || count > uint16(MaxFrameBytes/ChunkSize+1) {
		return nil, errors.New("chunk count out of range")
	}

	if !r.active {
		if flags&FlagFirst == 0 {
			return nil, ErrStaleFrame // mid-frame chunk after a drop
		}
		if count == 0 {
			return nil, errors.New("zero chunk count")
		}
		r.active = true
		r.seq = seq
		r.count = count
		r.got = 0
		r.buf = r.buf[:0]
	} else if seq != r.seq {
		// A frame boundary was missed (sender dropped mid-frame under
		// backpressure — never happens with the current sender, which only
		// drops whole frames). Resynchronize at the next first-chunk.
		r.active = false
		return r.Feed(chunk)
	}

	if idx != r.got {
		r.active = false
		return nil, errors.New("chunk out of order")
	}
	r.got++
	if len(r.buf)+n > MaxFrameBytes {
		r.active = false
		return nil, ErrTooLarge
	}
	r.buf = append(r.buf, chunk[HeaderSize:]...)

	if flags&FlagLast != 0 {
		frame := make([]byte, len(r.buf))
		copy(frame, r.buf)
		r.active = false
		return frame, nil
	}
	return nil, nil
}
