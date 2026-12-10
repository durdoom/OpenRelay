package frames

import (
	"bytes"
	"crypto/rand"
	"testing"
)

func randBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestChunkReassembleRoundTrip(t *testing.T) {
	payload := randBytes(t, 100*1024+123)
	chunks, err := Chunk(7, payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) < 2 {
		t.Fatalf("want multiple chunks, got %d", len(chunks))
	}
	r := NewReassembler()
	var got []byte
	for i, c := range chunks {
		frame, err := r.Feed(c)
		if err != nil {
			t.Fatalf("chunk %d: %v", i, err)
		}
		if i < len(chunks)-1 && frame != nil {
			t.Fatalf("chunk %d produced a frame early", i)
		}
		if i == len(chunks)-1 {
			got = frame
		}
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("round trip mismatch: got %d bytes, want %d", len(got), len(payload))
	}
}

func TestSingleChunkFrame(t *testing.T) {
	payload := randBytes(t, 1024)
	chunks, err := Chunk(1, payload)
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 1 {
		t.Fatalf("want 1 chunk, got %d", len(chunks))
	}
	if chunks[0][4] != FlagFirst|FlagLast {
		t.Fatalf("flags = %#x, want first|last", chunks[0][4])
	}
	frame, err := NewReassembler().Feed(chunks[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(frame, payload) {
		t.Fatal("payload mismatch")
	}
}

func TestChunkEmptyFrame(t *testing.T) {
	if _, err := Chunk(1, nil); err == nil {
		t.Fatal("want error for empty frame")
	}
}

func TestChunkTooLarge(t *testing.T) {
	if _, err := Chunk(1, make([]byte, MaxFrameBytes+1)); err != ErrTooLarge {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
}

func TestReassemblerStaleMidChunk(t *testing.T) {
	payload := randBytes(t, ChunkSize*3) // 3 chunks
	chunks, _ := Chunk(5, payload)
	r := NewReassembler()
	if _, err := r.Feed(chunks[1]); err != ErrStaleFrame {
		t.Fatalf("want ErrStaleFrame, got %v", err)
	}
	// A subsequent first chunk must still be accepted (resync).
	frame, err := r.Feed(chunks[0])
	if err != nil {
		t.Fatal(err)
	}
	if frame != nil {
		t.Fatal("first chunk must not complete a frame")
	}
	frame, err = r.Feed(chunks[1])
	if err != nil {
		t.Fatal(err)
	}
	if frame != nil {
		t.Fatal("second chunk must not complete a frame")
	}
	frame, err = r.Feed(chunks[2])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(frame, payload) {
		t.Fatal("payload mismatch after resync")
	}
}

func TestReassemblerRejectsOutOfOrder(t *testing.T) {
	payload := randBytes(t, ChunkSize*3)
	chunks, _ := Chunk(3, payload)
	r := NewReassembler()
	if _, err := r.Feed(chunks[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Feed(chunks[1]); err != nil {
		t.Fatal(err)
	}
	// got is now 2; feeding chunk idx=1 again must fail.
	if _, err := r.Feed(chunks[1]); err == nil {
		t.Fatal("duplicate idx must fail")
	}
	// After the failure the reassembler is inactive; a full fresh frame works.
	chunks2, _ := Chunk(4, payload)
	for i, c := range chunks2 {
		frame, err := r.Feed(c)
		if err != nil {
			t.Fatalf("fresh frame chunk %d: %v", i, err)
		}
		if i == len(chunks2)-1 && !bytes.Equal(frame, payload) {
			t.Fatal("payload mismatch")
		}
	}
}

func TestReassemblerShortHeader(t *testing.T) {
	if _, err := NewReassembler().Feed([]byte{0, 1, 2}); err == nil {
		t.Fatal("short chunk must fail")
	}
}
