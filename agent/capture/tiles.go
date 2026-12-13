package capture

import (
	"bytes"
	"encoding/binary"
	"hash/fnv"
	"image"
	"image/jpeg"
	"sync"
	"time"
)

// Tiles-mode constants and the tile-delta encoder path. When Encoder.Tiles
// is set, Encode ships only changed 32x32-px tiles as a compact binary
// frame; the browser composites them onto its persistent copy (ADR: tile
// deltas). Keyframes stay plain JPEGs, so every existing consumer of
// Encode — static skip, keyframe floors, loss recovery — keeps working,
// and a controller that never announces tile support simply gets full
// frames, as before.
const (
	// tileSize is the edge of one delta tile: a multiple of the JPEG
	// 8x8 block so tile edges never cut through a DCT block.
	tileSize = 32
	// ortMagic identifies a tile-delta frame; a keyframe is a plain
	// JPEG the receiver sniffs by its FFD8 marker.
	ortMagic = "ORT1"
	// ortHeaderLen is the fixed part of a delta frame: magic(4) +
	// imgW(2) + imgH(2) + tile(1) + count(2), followed by count entries
	// of tx(2)+ty(2)+len(2) and the concatenated tile JPEGs.
	ortHeaderLen = 11
	// ortEntryLen is one tile entry: tx(2)+ty(2)+len(2).
	ortEntryLen = 6
)

// tileGrid returns the tile lattice covering w x h pixels.
func tileGrid(w, h int) (gw, gh int) {
	return (w + tileSize - 1) / tileSize, (h + tileSize - 1) / tileSize
}

// tileHash hashes one tile's pixels row by row (an RGBA stride is not
// contiguous across rows). The slice views into src; nothing copies.
func tileHash(src *image.RGBA, tx, ty int) uint64 {
	h := fnv.New64a()
	x0, y0 := tx*tileSize, ty*tileSize
	x1 := min(x0+tileSize, src.Bounds().Dx())
	y1 := min(y0+tileSize, src.Bounds().Dy())
	for y := y0; y < y1; y++ {
		off := src.PixOffset(x0, y)
		_, _ = h.Write(src.Pix[off : off+(x1-x0)*4])
	}
	return h.Sum64()
}

// encodeTiles is the Tiles-mode Encode body. It ships a tile-delta frame
// (ORT1) when only some tiles changed, a full JPEG when a keyframe is
// due (first frame, resolution change, keyframe request, static floor),
// and nil when nothing changed. The full-frame hash stays a fast reject:
// a pixel-identical frame short-circuits before any per-tile work.
func (e *Encoder) encodeTiles(src *image.RGBA) ([]byte, error) {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	gw, gh := tileGrid(w, h)

	// Full-frame fast path: unchanged pixels short-circuit exactly like
	// non-tile mode, including the keyframe floors on a static screen.
	fh := pixHash(src)
	since := e.sinceSent
	e.sinceSent++
	if e.hasTiles && e.hasHash && fh == e.lastHash {
		static := e.KeyframeInterval <= 0 || since < e.KeyframeInterval
		if e.KeyframeIntervalTime > 0 && time.Since(e.lastSent) >= e.KeyframeIntervalTime {
			static = false
		}
		if static {
			return nil, nil
		}
	}

	// No baseline yet, or the resolution changed: ship a full keyframe
	// and (re)build the tile hashes against it.
	if !e.hasTiles || e.tileW != gw || e.tileH != gh {
		return e.shipFull(src, fh, gw, gh)
	}

	// Diff every tile against the shipped state.
	type entry struct {
		tx, ty int
		jpg    []byte
	}
	var entries []entry
	for ty := 0; ty < gh; ty++ {
		for tx := 0; tx < gw; tx++ {
			i := ty*gw + tx
			th := tileHash(src, tx, ty)
			if th == e.tileHashes[i] {
				continue
			}
			jpg, err := e.encodeTile(src, tx, ty)
			if err != nil {
				return nil, err
			}
			entries = append(entries, entry{tx, ty, jpg})
		}
	}
	if len(entries) == 0 {
		// Either the static keyframe floor hit (hash unchanged, floor
		// elapsed) or a full-hash collision with all tiles matching:
		// both need a full frame to keep the client's copy honest.
		return e.shipFull(src, fh, gw, gh)
	}

	head := make([]byte, ortHeaderLen+len(entries)*ortEntryLen)
	copy(head, ortMagic)
	binary.LittleEndian.PutUint16(head[4:], uint16(w))
	binary.LittleEndian.PutUint16(head[6:], uint16(h))
	head[8] = tileSize
	binary.LittleEndian.PutUint16(head[9:], uint16(len(entries)))
	off := ortHeaderLen
	for _, en := range entries {
		binary.LittleEndian.PutUint16(head[off:], uint16(en.tx))
		binary.LittleEndian.PutUint16(head[off+2:], uint16(en.ty))
		binary.LittleEndian.PutUint16(head[off+4:], uint16(len(en.jpg)))
		off += ortEntryLen
	}
	// Record the shipped state, then assemble the payload.
	for _, en := range entries {
		e.tileHashes[en.ty*gw+en.tx] = tileHash(src, en.tx, en.ty)
	}
	e.lastHash = fh
	e.hasHash = true
	e.sinceSent = 0
	e.lastSent = time.Now()
	payload := make([]byte, 0, len(head)+len(entries)*64)
	payload = append(payload, head...)
	for _, en := range entries {
		payload = append(payload, en.jpg...)
	}
	return payload, nil
}

// shipFull encodes a full-frame keyframe and records it as the tile
// baseline: the next delta frame diffs against exactly these pixels.
func (e *Encoder) shipFull(src *image.RGBA, fh uint64, gw, gh int) ([]byte, error) {
	e.buf.Reset()
	if err := jpeg.Encode(&e.buf, src, &jpeg.Options{Quality: e.Quality}); err != nil {
		return nil, err
	}
	if cap(e.tileHashes) < gw*gh {
		e.tileHashes = make([]uint64, gw*gh)
	} else {
		e.tileHashes = e.tileHashes[:gw*gh]
	}
	for ty := 0; ty < gh; ty++ {
		for tx := 0; tx < gw; tx++ {
			e.tileHashes[ty*gw+tx] = tileHash(src, tx, ty)
		}
	}
	e.tileW, e.tileH = gw, gh
	e.lastHash = fh
	e.hasHash = true
	e.hasTiles = true
	e.sinceSent = 0
	e.lastSent = time.Now()
	return e.buf.Bytes(), nil
}

// tileBufs recycles the tileSize x tileSize scratchpad images for tile
// JPEG encodes (encodeTile copies pixels in; the jpeg encoder wants a
// tightly packed image with the origin at (0, 0)).
var tileBufs = sync.Pool{
	New: func() interface{} { return image.NewRGBA(image.Rect(0, 0, tileSize, tileSize)) },
}

// encodeTile JPEG-compresses one tile into a fresh byte slice.
func (e *Encoder) encodeTile(src *image.RGBA, tx, ty int) ([]byte, error) {
	buf := tileBufs.Get().(*image.RGBA)
	defer tileBufs.Put(buf)
	x0, y0 := tx*tileSize, ty*tileSize
	w := min(tileSize, src.Bounds().Dx()-x0)
	h := min(tileSize, src.Bounds().Dy()-y0)
	for y := 0; y < h; y++ {
		off := src.PixOffset(x0, y0+y)
		row := buf.Pix[y*tileSize*4 : y*tileSize*4+w*4]
		copy(row, src.Pix[off:off+w*4])
	}
	var out bytes.Buffer
	if err := jpeg.Encode(&out, buf, &jpeg.Options{Quality: e.Quality}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
