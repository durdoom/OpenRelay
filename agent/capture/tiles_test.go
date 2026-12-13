package capture

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
	"time"
)

// tileImage builds a solid RGBA image of w x h painted with fill, with
// one 16x16 red square at (px, py).
func tileImage(w, h int, fill color.RGBA, px, py int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := img.PixOffset(x, y)
			img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = fill.R, fill.G, fill.B, 255
		}
	}
	for y := py; y < py+16 && y < h; y++ {
		for x := px; x < px+16 && x < w; x++ {
			i := img.PixOffset(x, y)
			img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = 255, 0, 0, 255
		}
	}
	return img
}

func tilesEncoder() *Encoder {
	e := NewEncoder(80)
	e.Tiles = true
	e.KeyframeIntervalTime = 0 // tick semantics in tests
	return e
}

func isJPEG(p []byte) bool {
	return len(p) > 2 && p[0] == 0xFF && p[1] == 0xD8
}

func isDelta(p []byte) bool {
	return len(p) > ortHeaderLen && string(p[:4]) == ortMagic
}

// parseDelta decodes the header and per-tile entries of an ORT1 frame.
func parseDelta(t *testing.T, p []byte) (w, h, tsz int, entries [][3]int, jpgs [][]byte) {
	t.Helper()
	w = int(binary.LittleEndian.Uint16(p[4:]))
	h = int(binary.LittleEndian.Uint16(p[6:]))
	tsz = int(p[8])
	n := int(binary.LittleEndian.Uint16(p[9:]))
	off := ortHeaderLen
	for i := 0; i < n; i++ {
		tx := int(binary.LittleEndian.Uint16(p[off:]))
		ty := int(binary.LittleEndian.Uint16(p[off+2:]))
		ln := int(binary.LittleEndian.Uint16(p[off+4:]))
		off += ortEntryLen
		entries = append(entries, [3]int{tx, ty, ln})
	}
	for _, en := range entries {
		jpgs = append(jpgs, p[off:off+en[2]])
		off += en[2]
	}
	if off != len(p) {
		t.Fatalf("delta frame trailing bytes: %d != %d", off, len(p))
	}
	return w, h, tsz, entries, jpgs
}

func TestTilesFirstFrameIsKeyframe(t *testing.T) {
	e := tilesEncoder()
	p, err := e.Encode(tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 40, 20))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isJPEG(p) {
		t.Fatalf("first frame must be a full JPEG, got %x", p[:4])
	}
}

func TestTilesStaticSkips(t *testing.T) {
	e := tilesEncoder()
	img := tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 40, 20)
	if _, err := e.Encode(img); err != nil {
		t.Fatalf("encode: %v", err)
	}
	p, err := e.Encode(img)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if p != nil {
		t.Fatal("static frame must return nil")
	}
}

func TestTilesDeltaShipsOnlyChangedTile(t *testing.T) {
	e := tilesEncoder()
	// Plain base (square coordinates off-canvas); the next frame draws
	// a square only inside tile (2, 1) of the 96x64 -> 3x2 grid.
	base := tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 500, 500)
	if _, err := e.Encode(base); err != nil {
		t.Fatalf("encode: %v", err)
	}
	next := tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 72, 40)
	p, err := e.Encode(next)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isDelta(p) {
		t.Fatalf("changed frame must be an ORT1 delta, got %x", p[:4])
	}
	w, h, tsz, entries, jpgs := parseDelta(t, p)
	if w != 96 || h != 64 || tsz != tileSize {
		t.Fatalf("header dims: %dx%d tile %d", w, h, tsz)
	}
	if len(entries) != 1 {
		t.Fatalf("want exactly 1 tile, got %d: %v", len(entries), entries)
	}
	if entries[0][0] != 2 || entries[0][1] != 1 {
		t.Fatalf("want tile (2,1), got (%d,%d)", entries[0][0], entries[0][1])
	}
	for _, j := range jpgs {
		if !isJPEG(j) {
			t.Fatalf("tile payload is not JPEG: %x", j[:2])
		}
		if _, err := jpeg.Decode(bytes.NewReader(j)); err != nil {
			t.Fatalf("tile jpeg decode: %v", err)
		}
	}
	// The delta must at least be smaller than a full frame (at this toy
	// scale JPEG overhead dominates; real frames shrink 50x+).
	full, err := NewEncoder(80).Encode(next)
	if err != nil {
		t.Fatalf("full encode: %v", err)
	}
	if len(p) >= len(full) {
		t.Fatalf("delta %d bytes is not smaller than full %d", len(p), len(full))
	}
}

func TestTilesResolutionChangeShipsFull(t *testing.T) {
	e := tilesEncoder()
	if _, err := e.Encode(tileImage(96, 64, color.RGBA{10, 10, 10, 255}, 0, 0)); err != nil {
		t.Fatalf("encode: %v", err)
	}
	p, err := e.Encode(tileImage(128, 64, color.RGBA{10, 10, 10, 255}, 0, 0))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isJPEG(p) {
		t.Fatal("resolution change must ship a full keyframe")
	}
}

func TestTilesKeyframeIntervalShipsFull(t *testing.T) {
	e := tilesEncoder()
	e.KeyframeInterval = 2 // after the static-tick budget ship a full frame
	img := tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 500, 500)
	if _, err := e.Encode(img); err != nil {
		t.Fatalf("encode: %v", err)
	}
	var p []byte
	var err error
	for i := 0; i < 6 && p == nil; i++ {
		p, err = e.Encode(img)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
	}
	if p == nil {
		t.Fatal("static keyframe floor never shipped")
	}
	if !isJPEG(p) {
		t.Fatal("keyframe interval must ship a full JPEG")
	}
}

func TestTilesRequestKeyframeShipsFull(t *testing.T) {
	e := tilesEncoder()
	img := tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 40, 20)
	if _, err := e.Encode(img); err != nil {
		t.Fatalf("encode: %v", err)
	}
	e.RequestKeyframe()
	p, err := e.Encode(img)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isJPEG(p) {
		t.Fatal("keyframe request must ship a full JPEG")
	}
	// And the baseline must be rebuilt: next delta works again.
	next := tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 8, 8)
	p, err = e.Encode(next)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isDelta(p) {
		t.Fatal("baseline must rebuild after a requested keyframe")
	}
}

func TestTilesDecimatedDimsInHeader(t *testing.T) {
	e := tilesEncoder()
	e.MaxWidth = 64 // 96 -> factor 2 -> 48x32
	p, err := e.Encode(tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 40, 20))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isJPEG(p) {
		t.Fatalf("first frame must be full JPEG, got %x", p[:4])
	}
	next := tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 72, 40)
	p, err = e.Encode(next)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isDelta(p) {
		t.Fatalf("want delta, got %x", p[:4])
	}
	w, h, _, _, _ := parseDelta(t, p)
	if w != 48 || h != 32 {
		t.Fatalf("header must carry decimated dims 48x32, got %dx%d", w, h)
	}
}

func TestTilesEdgeTilePartial(t *testing.T) {
	// 70x50: tiles (2,*) and (*,1) are partial (6x32, 32x18, 6x18).
	e := tilesEncoder()
	if _, err := e.Encode(tileImage(70, 50, color.RGBA{30, 30, 30, 255}, 500, 500)); err != nil {
		t.Fatalf("encode: %v", err)
	}
	next := tileImage(70, 50, color.RGBA{30, 30, 30, 255}, 66, 44) // in tile (2,1)
	p, err := e.Encode(next)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isDelta(p) {
		t.Fatalf("want delta, got %x", p[:4])
	}
	_, _, _, entries, jpgs := parseDelta(t, p)
	if len(entries) != 1 || entries[0][0] != 2 || entries[0][1] != 1 {
		t.Fatalf("want single partial tile (2,1), got %v", entries)
	}
	if _, err := jpeg.Decode(bytes.NewReader(jpgs[0])); err != nil {
		t.Fatalf("partial tile decode: %v", err)
	}
}

func TestTilesStaticFloorShipsFullAfterTime(t *testing.T) {
	e := tilesEncoder()
	e.KeyframeIntervalTime = 30 * time.Millisecond
	img := tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 40, 20)
	if _, err := e.Encode(img); err != nil {
		t.Fatalf("encode: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	p, err := e.Encode(img)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isJPEG(p) {
		t.Fatal("wall-clock floor must ship a full frame on a static screen")
	}
}
