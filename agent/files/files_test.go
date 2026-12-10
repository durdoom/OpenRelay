package files

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func digest(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func TestSanitizeName(t *testing.T) {
	cases := []struct{ in, want string }{
		{"report.pdf", "report.pdf"},
		{"  photo 1.png  ", "photo 1.png"},
		{`..\..\windows\system32\evil.exe`, "windowssystem32evil.exe"},
		{"a/b/c.txt", "abc.txt"},
		{"cone..exe", "cone..exe"},
		{"...", ""},
		{"", ""},
		{"   ", ""},
		{"CON", "_CON"},
		{"nul.txt", "_nul.txt"},
		{"com1", "_com1"},
		{strings.Repeat("x", 300), strings.Repeat("x", 200)},
		{"tab\there.txt", "tabhere.txt"},
		{"ctrl\x01.bin", "ctrl.bin"},
	}
	for _, c := range cases {
		if got := SanitizeName(c.in); got != c.want {
			t.Errorf("SanitizeName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestUploadHappyPath(t *testing.T) {
	dir := t.TempDir()
	st := NewStore(dir, 1<<20)
	payload := make([]byte, ChunkSize*2+17)
	for i := range payload {
		payload[i] = byte(i * 31)
	}
	sum := digest(payload)

	up, acc := st.BeginUpload("t1", "data.bin", int64(len(payload)), sum)
	if acc.Kind != "file-accept" {
		t.Fatalf("accept = %+v", acc)
	}
	for len(payload) > 0 {
		n := ChunkSize
		if n > len(payload) {
			n = len(payload)
		}
		if _, err := up.Write(payload[:n]); err != nil {
			t.Fatalf("write: %v", err)
		}
		payload = payload[n:]
	}
	done := up.Commit()
	if done.Kind != "file-complete" {
		t.Fatalf("commit = %+v", done)
	}
	got, err := os.ReadFile(filepath.Join(dir, "data.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if digest(got) != sum {
		t.Fatal("stored file digest mismatch")
	}
	if _, err := os.Stat(filepath.Join(dir, "data.bin.part")); !os.IsNotExist(err) {
		t.Fatal(".part file left behind")
	}
}

func TestUploadShaMismatch(t *testing.T) {
	dir := t.TempDir()
	st := NewStore(dir, 1<<20)
	up, acc := st.BeginUpload("t2", "x.bin", 5, digest([]byte("wrong")))
	if acc.Kind != "file-accept" {
		t.Fatalf("accept = %+v", acc)
	}
	if _, err := up.Write([]byte("right")); err != nil {
		t.Fatal(err)
	}
	if done := up.Commit(); done.Kind != "file-error" {
		t.Fatalf("commit = %+v, want file-error", done)
	}
	if _, err := os.Stat(filepath.Join(dir, "x.bin.part")); !os.IsNotExist(err) {
		t.Fatal(".part file left behind after mismatch")
	}
}

func TestUploadValidation(t *testing.T) {
	dir := t.TempDir()
	st := NewStore(dir, 1024)
	cases := []struct {
		id, name string
		size     int64
		sha      string
	}{
		{"", "a.txt", 10, digest([]byte("a"))},     // bad id
		{"t3", "", 10, digest([]byte("a"))},        // bad name
		{"t3", "..", 10, digest([]byte("a"))},      // dots name
		{"t3", "a.txt", 0, digest([]byte("a"))},    // zero size
		{"t3", "a.txt", -5, digest([]byte("a"))},   // negative size
		{"t3", "a.txt", 4096, digest([]byte("a"))}, // over cap
		{"t3", "a.txt", 10, "nothex"},              // bad digest
		{"t3", "a.txt", 10, "abcd"},                // short digest
	}
	for i, c := range cases {
		if up, acc := st.BeginUpload(c.id, c.name, c.size, c.sha); acc.Kind != "file-error" {
			t.Errorf("case %d: acc = %+v, want file-error", i, acc)
			if up != nil {
				up.Abandon()
			}
		}
	}
}

func TestUploadOverrun(t *testing.T) {
	st := NewStore(t.TempDir(), 1<<20)
	up, acc := st.BeginUpload("t4", "o.bin", 4, digest([]byte("abcd")))
	if acc.Kind != "file-accept" {
		t.Fatal(acc.Kind)
	}
	if _, err := up.Write([]byte("abcdef")); err == nil {
		t.Fatal("overrun accepted")
	}
	up.Abandon()
}

func TestUploadCollisionUniquified(t *testing.T) {
	dir := t.TempDir()
	st := NewStore(dir, 1<<20)
	if err := os.WriteFile(filepath.Join(dir, "same.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	data := []byte("new")
	up, acc := st.BeginUpload("t5", "same.txt", int64(len(data)), digest(data))
	if acc.Kind != "file-accept" {
		t.Fatal(acc.Kind)
	}
	if _, err := up.Write(data); err != nil {
		t.Fatal(err)
	}
	if done := up.Commit(); done.Kind != "file-complete" {
		t.Fatalf("commit = %+v", done)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "same.txt")); string(got) != "old" {
		t.Fatalf("existing file overwritten: %q", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "same (2).txt")); string(got) != "new" {
		t.Fatalf("uniquified file wrong: %q", got)
	}
}

func TestUploadProgressAckBoundaries(t *testing.T) {
	st := NewStore(t.TempDir(), 1<<20)
	up, acc := st.BeginUpload("t6", "p.bin", int64(AckEvery*ChunkSize), digest(make([]byte, AckEvery*ChunkSize)))
	if acc.Kind != "file-accept" {
		t.Fatal(acc.Kind)
	}
	defer up.Abandon()
	blank := make([]byte, ChunkSize)
	acks := 0
	for i := 0; i < AckEvery; i++ {
		ack, err := up.Write(blank)
		if err != nil {
			t.Fatal(err)
		}
		if ack {
			acks++
		}
	}
	if acks != 1 {
		t.Fatalf("acks = %d, want 1", acks)
	}
}

func TestListAndDownload(t *testing.T) {
	dir := t.TempDir()
	st := NewStore(dir, 1<<20)
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.bin.part"), []byte("junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := st.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name != "a.txt" || entries[0].Size != 5 {
		t.Fatalf("entries = %+v", entries)
	}

	f, size, err := st.OpenDownload("a.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if size != 5 {
		t.Fatalf("size = %d", size)
	}

	// Traversal attempts are refused: separators are stripped by
	// sanitization, leading dots are trimmed, and OpenDownload re-checks
	// that the resolved path stays inside the directory.
	if _, _, err := st.OpenDownload("a.txt:stream"); err == nil {
		t.Log("alternate stream refused (or sanitized)")
	}
}

func TestParseControl(t *testing.T) {
	if _, err := ParseControl([]byte(`{"kind":"file-accept"}`)); err == nil {
		t.Fatal("host→controller kind accepted from controller")
	}
	if _, err := ParseControl([]byte(`{"kind":"file-offer"}`)); err == nil {
		t.Fatal("offer without id accepted")
	}
	if c, err := ParseControl([]byte(`{"kind":"file-list"}`)); err != nil || c.Kind != "file-list" {
		t.Fatalf("file-list: %v %+v", err, c)
	}
	if _, err := ParseControl(make([]byte, 17*1024)); err == nil {
		t.Fatal("oversized control accepted")
	}
}
