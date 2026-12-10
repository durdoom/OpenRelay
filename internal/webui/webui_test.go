package webui

import (
	"io/fs"
	"testing"
)

func TestEmbeddedClientContainsIndex(t *testing.T) {
	data, err := fs.ReadFile(FS(), "index.html")
	if err != nil {
		t.Fatalf("index.html must exist in embedded dist: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("index.html must not be empty")
	}
}
