// Package files implements the ADR-009 M4a file-transfer protocol over a
// dedicated DataChannel: JSON control envelopes (text frames) plus bare
// payload chunks (binary frames). The host side owns the storage policy —
// one transfer directory, sanitized names, no overwrite, size cap,
// mandatory sha256 — and treats everything else as protocol state.
package files

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"os"
	"path/filepath"
	"strings"
)

// ChunkSize is the payload size of one binary chunk (matches the frame
// protocol's chunking so BufferedAmount behavior is familiar).
const ChunkSize = 16 * 1024

// AckEvery is how many chunks between host→controller progress acks.
const AckEvery = 16

// DefaultMaxBytes is the per-file size cap (2 GiB) when the config
// leaves it unset.
const DefaultMaxBytes = int64(2) << 30

// Control is one JSON control envelope on the text side of the channel.
// Controller→host kinds: file-offer, file-list, file-fetch.
// Host→controller kinds: file-accept, file-progress, file-complete,
// file-error, file-list (reply; carries Dir and Entries).
type Control struct {
	Kind     string  `json:"kind"`
	ID       string  `json:"id"`
	Name     string  `json:"name,omitempty"`
	Size     int64   `json:"size,omitempty"`
	SHA256   string  `json:"sha256,omitempty"`
	Received int64   `json:"received,omitempty"`
	Error    string  `json:"error,omitempty"`
	Dir      string  `json:"dir,omitempty"`
	Entries  []Entry `json:"entries,omitempty"`
}

// Entry is one downloadable file in the transfer directory.
type Entry struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// ParseControl decodes one control envelope from the controller and
// allows only the three controller→host kinds.
func ParseControl(data []byte) (*Control, error) {
	if len(data) == 0 || len(data) > 16*1024 {
		return nil, fmt.Errorf("control size %d out of range", len(data))
	}
	var c Control
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	switch c.Kind {
	case "file-offer", "file-list", "file-fetch":
	default:
		return nil, fmt.Errorf("unexpected control kind %q from controller", c.Kind)
	}
	if c.Kind != "file-list" && c.ID == "" {
		return nil, fmt.Errorf("missing id")
	}
	return &c, nil
}

// Store is the host-side transfer sink and download source, rooted at one
// fixed directory. Safe for use by the single or-files handler goroutine.
type Store struct {
	dir      string
	maxBytes int64
}

// NewStore returns a Store rooted at dir (created on demand), enforcing
// maxBytes per transfer (<=0 → DefaultMaxBytes).
func NewStore(dir string, maxBytes int64) *Store {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	return &Store{dir: dir, maxBytes: maxBytes}
}

// Dir returns the transfer directory path.
func (s *Store) Dir() string { return s.dir }

// MaxBytes returns the per-file size cap.
func (s *Store) MaxBytes() int64 { return s.maxBytes }

// Upload is one in-progress controller→host transfer.
type Upload struct {
	id      string
	size    int64
	written int64
	f       *os.File
	tmp     string
	final   string
	hash    hash.Hash
	want    string // expected sha256 hex, lowercased
	lastAck uint64
}

// BeginUpload validates an offer and opens the temp sink file. On any
// error the returned Control carries a protocol-ready file-error.
func (s *Store) BeginUpload(id, name string, size int64, sha256Hex string) (*Upload, *Control) {
	fail := func(err error) (*Upload, *Control) {
		return nil, &Control{Kind: "file-error", ID: id, Error: err.Error()}
	}
	if id == "" || len(id) > 64 {
		return fail(fmt.Errorf("bad id"))
	}
	switch {
	case size <= 0:
		return fail(fmt.Errorf("size must be positive"))
	case size > s.maxBytes:
		return fail(fmt.Errorf("size %d exceeds cap %d", size, s.maxBytes))
	}
	want, err := hex.DecodeString(sha256Hex)
	if err != nil || len(want) != sha256.Size {
		return fail(fmt.Errorf("sha256 must be 32 bytes hex"))
	}
	clean := SanitizeName(name)
	if clean == "" {
		return fail(fmt.Errorf("bad name"))
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return fail(fmt.Errorf("mkdir: %w", err))
	}
	final := uniquify(filepath.Join(s.dir, clean))
	tmp := final + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fail(fmt.Errorf("open temp: %w", err))
	}
	return &Upload{
		id: id, size: size, f: f, tmp: tmp, final: final,
		hash: sha256.New(), want: strings.ToLower(sha256Hex),
	}, &Control{Kind: "file-accept", ID: id}
}

// Write appends one chunk, reporting whether a progress ack is due.
// A chunk that overruns the announced size fails the transfer.
func (u *Upload) Write(p []byte) (bool, error) {
	if u.written+int64(len(p)) > u.size {
		return false, fmt.Errorf("chunk overruns announced size")
	}
	if _, err := u.f.Write(p); err != nil {
		return false, fmt.Errorf("write: %w", err)
	}
	if _, err := u.hash.Write(p); err != nil {
		return false, fmt.Errorf("hash: %w", err)
	}
	u.written += int64(len(p))
	boundary := u.written / int64(AckEvery*ChunkSize)
	if uint64(boundary) > u.lastAck {
		u.lastAck = uint64(boundary)
		return true, nil
	}
	return false, nil
}

// ID returns the transfer id from the offer.
func (u *Upload) ID() string { return u.id }

// Size returns the announced payload size.
func (u *Upload) Size() int64 { return u.size }

// Written reports how many payload bytes have been received.
func (u *Upload) Written() int64 { return u.written }

// Progress builds the ack envelope for the current offset.
func (u *Upload) Progress() *Control {
	return &Control{Kind: "file-progress", ID: u.id, Received: u.written}
}

// Commit closes the sink, verifies the digest, and renames the temp file
// into its final (already uniquified) name.
func (u *Upload) Commit() *Control {
	if u.written != u.size {
		u.Abandon()
		return &Control{Kind: "file-error", ID: u.id, Error: "incomplete transfer"}
	}
	if err := u.f.Close(); err != nil {
		u.Abandon()
		return &Control{Kind: "file-error", ID: u.id, Error: "close: " + err.Error()}
	}
	if got := hex.EncodeToString(u.hash.Sum(nil)); got != u.want {
		_ = os.Remove(u.tmp)
		return &Control{Kind: "file-error", ID: u.id, Error: "sha256 mismatch"}
	}
	if err := os.Rename(u.tmp, u.final); err != nil {
		_ = os.Remove(u.tmp)
		return &Control{Kind: "file-error", ID: u.id, Error: "rename: " + err.Error()}
	}
	return &Control{Kind: "file-complete", ID: u.id}
}

// Abandon closes and deletes the temp file.
func (u *Upload) Abandon() {
	_ = u.f.Close()
	_ = os.Remove(u.tmp)
}

// List returns the downloadable entries: regular files in the transfer
// directory (temp .part files excluded).
func (s *Store) List() ([]Entry, error) {
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir: %w", err)
	}
	dents, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("readdir: %w", err)
	}
	var entries []Entry
	for _, d := range dents {
		if d.IsDir() || strings.HasSuffix(d.Name(), ".part") {
			continue
		}
		info, err := d.Info()
		if err != nil {
			continue
		}
		entries = append(entries, Entry{Name: d.Name(), Size: info.Size()})
	}
	return entries, nil
}

// OpenDownload opens one file from the transfer directory for reading.
// The name is sanitized again and the resolved path is required to stay
// inside the directory — defense in depth over SanitizeName alone.
func (s *Store) OpenDownload(name string) (*os.File, int64, error) {
	clean := SanitizeName(name)
	if clean == "" {
		return nil, 0, fmt.Errorf("bad name")
	}
	root, err := filepath.Abs(s.dir)
	if err != nil {
		return nil, 0, err
	}
	path, err := filepath.Abs(filepath.Join(root, clean))
	if err != nil || !strings.HasPrefix(strings.ToLower(path), strings.ToLower(root)+string(os.PathSeparator)) {
		return nil, 0, fmt.Errorf("path escapes transfer directory")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, fmt.Errorf("open: %w", err)
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, 0, fmt.Errorf("not a regular file")
	}
	if info.Size() > s.maxBytes {
		_ = f.Close()
		return nil, 0, fmt.Errorf("size %d exceeds cap %d", info.Size(), s.maxBytes)
	}
	return f, info.Size(), nil
}

// SanitizeName strips everything that could move a file out of the
// transfer directory or confuse Windows: path separators, leading dots
// (".."), control characters, trailing dots/spaces, reserved device
// names. Empty result means the name was unusable.
func SanitizeName(name string) string {
	name = strings.TrimSpace(name)
	name = strings.Map(func(r rune) rune {
		switch r {
		case '/', '\\', ':', '*', '?', '"', '<', '>', '|':
			return -1
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, name)
	name = strings.TrimLeft(name, ".")
	name = strings.TrimRight(name, " .")
	if name == "" {
		return ""
	}
	base := name
	if i := strings.LastIndexByte(name, '.'); i > 0 {
		base = name[:i]
	}
	for _, res := range []string{"CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9"} {
		if strings.EqualFold(base, res) {
			name = "_" + name
			break
		}
	}
	if len(name) > 200 {
		name = name[:200]
	}
	return name
}

// uniquify returns path with " (n)" inserted before the extension for
// the lowest n making it unused (first candidate is the path itself).
func uniquify(path string) string {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return path
	}
	ext := filepath.Ext(path)
	base := strings.TrimSuffix(path, ext)
	for n := int64(2); ; n++ {
		cand := base + fmt.Sprintf(" (%d)", n) + ext
		if _, err := os.Stat(cand); os.IsNotExist(err) {
			return cand
		}
	}
}
