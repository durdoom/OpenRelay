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

// ship mimics the stream loop: Encode, then commit on success. A test
// that skips the commit simulates a frame the transport dropped.
func ship(e *Encoder, img image.Image) ([]byte, error) {
	p, err := e.Encode(img)
	if err != nil {
		return nil, err
	}
	if p != nil {
		e.CommitTiles()
	}
	return p, nil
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
	p, err := ship(e, tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 500, 500))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isJPEG(p) {
		t.Fatalf("first frame must be a full JPEG, got %x", p[:4])
	}
}

func TestTilesStaticSkips(t *testing.T) {
	e := tilesEncoder()
	img := tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 500, 500)
	if _, err := ship(e, img); err != nil {
		t.Fatalf("encode: %v", err)
	}
	p, err := ship(e, img)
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
	if _, err := ship(e, base); err != nil {
		t.Fatalf("encode: %v", err)
	}
	next := tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 72, 40)
	p, err := ship(e, next)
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

func TestTilesUncommittedFrameReships(t *testing.T) {
	// A frame the transport dropped must not consume the tile state:
	// re-encoding the same image re-ships the same tiles, and the
	// static-skip must not trigger until a commit lands.
	e := tilesEncoder()
	if _, err := ship(e, tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 500, 500)); err != nil {
		t.Fatalf("encode: %v", err)
	}
	dropped := tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 72, 40)
	p1, err := e.Encode(dropped) // no commit: the transport dropped it
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isDelta(p1) {
		t.Fatalf("want delta, got %x", p1[:4])
	}
	p2, err := e.Encode(dropped)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isDelta(p2) {
		t.Fatalf("dropped tiles must re-ship, got %x", p2[:4])
	}
	// After a commit the same image is static.
	e.CommitTiles()
	if p, _ := e.Encode(dropped); p != nil {
		t.Fatal("committed state must static-skip identical frames")
	}
}

func TestTilesHighDirtyShipsFull(t *testing.T) {
	// 96x64 -> 3x2 grid; repaint everything = 100% dirty > 30% cutoff.
	e := tilesEncoder()
	if _, err := ship(e, tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 500, 500)); err != nil {
		t.Fatalf("encode: %v", err)
	}
	next := tileImage(96, 64, color.RGBA{200, 190, 180, 255}, 500, 500)
	p, err := ship(e, next)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isJPEG(p) {
		t.Fatalf("a >30%% dirty frame must ship a full JPEG, got %x", p[:4])
	}
}

func TestTilesQualityStepShipsFull(t *testing.T) {
	// The adaptive quality changed since the baseline was built: a
	// delta would seam against the baseline's quantization, so a full
	// frame must rebuild it. 320x192 -> 10x6 tiles: a single square is
	// well below the 30% dirty cutoff, so the full frame here is due to
	// the quality step alone.
	e := tilesEncoder()
	if _, err := ship(e, tileImage(320, 192, color.RGBA{40, 60, 80, 255}, 500, 500)); err != nil {
		t.Fatalf("encode: %v", err)
	}
	e.Quality = 70
	next := tileImage(320, 192, color.RGBA{40, 60, 80, 255}, 288, 160)
	p, err := ship(e, next)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isJPEG(p) {
		t.Fatalf("quality step must ship a full JPEG, got %x", p[:4])
	}
	// And the baseline now carries the new quality: deltas flow again.
	p, err = ship(e, tileImage(320, 192, color.RGBA{40, 60, 80, 255}, 8, 8))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isDelta(p) {
		t.Fatalf("deltas must resume after the rebuild, got %x", p[:4])
	}
}

func TestTilesResolutionChangeShipsFull(t *testing.T) {
	e := tilesEncoder()
	if _, err := ship(e, tileImage(96, 64, color.RGBA{10, 10, 10, 255}, 500, 500)); err != nil {
		t.Fatalf("encode: %v", err)
	}
	p, err := ship(e, tileImage(128, 64, color.RGBA{10, 10, 10, 255}, 500, 500))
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
	if _, err := ship(e, img); err != nil {
		t.Fatalf("encode: %v", err)
	}
	var p []byte
	var err error
	for i := 0; i < 6 && p == nil; i++ {
		p, err = ship(e, img)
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
	img := tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 500, 500)
	if _, err := ship(e, img); err != nil {
		t.Fatalf("encode: %v", err)
	}
	e.RequestKeyframe()
	p, err := ship(e, img)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isJPEG(p) {
		t.Fatal("keyframe request must ship a full JPEG")
	}
	// And the baseline must be rebuilt: next delta works again.
	next := tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 8, 8)
	p, err = ship(e, next)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isDelta(p) {
		t.Fatal("baseline must rebuild after a requested keyframe")
	}
}

func TestTilesDecimatedDimsInHeader(t *testing.T) {
	e := tilesEncoder()
	e.MaxWidth = 64 // 320 -> factor 5 -> 64x... wait: factor 5 -> 64x38
	// Use a width that decimates exactly: 320/64 = 5 -> 64x38 (192/5=38).
	p, err := ship(e, tileImage(320, 192, color.RGBA{40, 60, 80, 255}, 500, 500))
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isJPEG(p) {
		t.Fatalf("first frame must be full JPEG, got %x", p[:4])
	}
	next := tileImage(320, 192, color.RGBA{40, 60, 80, 255}, 288, 160)
	p, err = ship(e, next)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isDelta(p) {
		t.Fatalf("want delta, got %x", p[:4])
	}
	w, h, _, _, _ := parseDelta(t, p)
	if w != 64 || h != 38 {
		t.Fatalf("header must carry decimated dims 64x38, got %dx%d", w, h)
	}
}

func TestTilesEdgeTilePartial(t *testing.T) {
	// 70x50: tiles (2,*) and (*,1) are partial (6x32, 32x18, 6x18).
	e := tilesEncoder()
	if _, err := ship(e, tileImage(70, 50, color.RGBA{30, 30, 30, 255}, 500, 500)); err != nil {
		t.Fatalf("encode: %v", err)
	}
	next := tileImage(70, 50, color.RGBA{30, 30, 30, 255}, 66, 44) // in tile (2,1)
	p, err := ship(e, next)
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
	img := tileImage(96, 64, color.RGBA{40, 60, 80, 255}, 500, 500)
	if _, err := ship(e, img); err != nil {
		t.Fatalf("encode: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	p, err := ship(e, img)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !isJPEG(p) {
		t.Fatal("wall-clock floor must ship a full frame on a static screen")
	}
}
