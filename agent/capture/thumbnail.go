package capture

import (
	"bytes"
	"image/jpeg"
)

// Default thumbnail parameters (roadmap device-list previews): a tiny
// JPEG, cheap to poll and small enough for the signaling round-trip.
const (
	ThumbWidth   = 240
	ThumbQuality = 40
)

// Thumbnail captures one frame of the primary display and encodes it as
// a small JPEG (device-list preview thumbnails). The capture source is
// built per call: preview polls are seconds apart, so there is nothing
// to keep alive between them.
func Thumbnail(width, quality int) ([]byte, error) {
	if width <= 0 {
		width = ThumbWidth
	}
	if quality <= 0 {
		quality = ThumbQuality
	}
	src := NewSource()
	if c, ok := src.(interface{ Close() }); ok {
		defer c.Close()
	}
	img, err := src.Frame()
	if err != nil {
		return nil, err
	}
	img = decimated(img, width)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
