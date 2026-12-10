package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"

	"openrelay/agent/files"
)

// filesState is the per-session or-files channel handler (ADR-009 M4a).
// One transfer per direction at a time: chunks are bare payload, so the
// active transfer is unambiguous. State is touched from the channel's
// OnMessage goroutine (pion delivers ordered) and from OnClose; the
// download loop communicates via its done channel and stopped flag.
type filesState struct {
	act   *activeSession
	store *files.Store
	dc    *webrtc.DataChannel

	mu  sync.Mutex
	up  *files.Upload // controller→host transfer in flight (nil = none)
	dl  *download     // host→controller transfer in flight (nil = none)
	bad atomic.Int64
}

// download describes one host→controller transfer.
type download struct {
	id      string
	cancel  context.CancelFunc
	done    chan struct{} // closed when the send loop exits
	stopped atomic.Bool   // set on cleanup to stop the loop
}

// running reports whether a download is active.
func (d *download) running() bool { return d != nil }

// serveFiles wires the or-files channel handlers.
func (m *Manager) serveFiles(act *activeSession, dc *webrtc.DataChannel) {
	st := &filesState{act: act, store: m.cfg.Files, dc: dc}
	dc.OnMessage(func(msg webrtc.DataChannelMessage) {
		if msg.IsString {
			st.onControl(msg.Data)
			return
		}
		st.onChunk(msg.Data)
	})
	dc.OnClose(func() { st.cleanup() })
}

// send marshals and delivers one control envelope.
func (st *filesState) send(c *files.Control) {
	b, err := json.Marshal(c)
	if err != nil {
		return
	}
	if err := st.dc.SendText(string(b)); err != nil {
		st.bad.Add(1)
	}
}

// fileError replies with a protocol error and aborts the matching
// in-flight upload.
func (st *filesState) fileError(id, format string, args ...any) {
	st.mu.Lock()
	if st.up != nil && st.up.ID() == id {
		st.up.Abandon()
		st.up = nil
	}
	st.mu.Unlock()
	st.send(&files.Control{Kind: "file-error", ID: id, Error: fmt.Sprintf(format, args...)})
}

// onControl handles one text frame: offer, list, or fetch.
func (st *filesState) onControl(data []byte) {
	c, err := files.ParseControl(data)
	if err != nil {
		st.bad.Add(1)
		return
	}
	switch c.Kind {
	case "file-offer":
		st.onOffer(c)
	case "file-list":
		st.onList()
	case "file-fetch":
		st.onFetch(c)
	}
}

// onOffer validates and accepts one upload.
func (st *filesState) onOffer(c *files.Control) {
	st.mu.Lock()
	if st.up != nil {
		st.mu.Unlock()
		st.fileError(c.ID, "another upload is in progress")
		return
	}
	up, acc := st.store.BeginUpload(c.ID, c.Name, c.Size, c.SHA256)
	if acc.Kind != "file-accept" {
		st.mu.Unlock()
		st.send(acc)
		return
	}
	st.up = up
	st.mu.Unlock()
	st.send(acc)
}

// onList replies with the transfer directory contents.
func (st *filesState) onList() {
	entries, err := st.store.List()
	if err != nil {
		st.send(&files.Control{Kind: "file-error", ID: "", Error: err.Error()})
		return
	}
	st.send(&files.Control{Kind: "file-list", Dir: st.store.Dir(), Entries: entries})
}

// onFetch starts one host→controller transfer (single pass: accept with
// the size, stream chunks, complete with the digest the controller
// verifies).
func (st *filesState) onFetch(c *files.Control) {
	st.mu.Lock()
	if st.dl.running() {
		st.mu.Unlock()
		st.fileError(c.ID, "another download is in progress")
		return
	}
	f, size, err := st.store.OpenDownload(c.Name)
	if err != nil {
		st.mu.Unlock()
		st.fileError(c.ID, "%s", err.Error())
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	dl := &download{id: c.ID, cancel: cancel, done: make(chan struct{})}
	st.dl = dl
	st.mu.Unlock()

	st.send(&files.Control{Kind: "file-accept", ID: c.ID, Name: files.SanitizeName(c.Name), Size: size})
	go func() {
		defer close(dl.done)
		st.pumpDownload(ctx, dl, f, size)
	}()
}

// pumpDownload streams the file in ChunkSize pieces with a
// BufferedAmount backpressure guard, then sends file-complete with the
// sha256 for the controller to verify.
func (st *filesState) pumpDownload(ctx context.Context, dl *download, f *os.File, size int64) {
	defer func() { _ = f.Close() }()
	hash := sha256.New()
	buf := make([]byte, files.ChunkSize)
	var sent int64
	stop := func() bool {
		select {
		case <-ctx.Done():
			return true
		default:
		}
		return dl.stopped.Load()
	}
	for sent < size {
		if stop() {
			return
		}
		// Backpressure: wait while the channel is congested.
		for st.dc.BufferedAmount() > 4*1024*1024 {
			if stop() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		n, err := f.Read(buf)
		if n > 0 {
			if st.dc.Send(buf[:n]) != nil {
				return
			}
			_, _ = hash.Write(buf[:n])
			sent += int64(n)
			boundary := int64(files.AckEvery * files.ChunkSize)
			if sent/boundary != (sent-int64(n))/boundary {
				st.send(&files.Control{Kind: "file-progress", ID: dl.id, Received: sent})
			}
		}
		if err != nil {
			break
		}
	}
	if sent != size {
		st.send(&files.Control{Kind: "file-error", ID: dl.id, Error: "read failed"})
		return
	}
	st.act.transfers.Add(1)
	st.send(&files.Control{Kind: "file-complete", ID: dl.id, SHA256: hex.EncodeToString(hash.Sum(nil))})
}

// onChunk appends one binary chunk to the active upload, committing when
// the announced size is reached.
func (st *filesState) onChunk(data []byte) {
	st.mu.Lock()
	up := st.up
	if up == nil {
		st.mu.Unlock()
		st.bad.Add(1)
		return
	}
	ack, err := up.Write(data)
	if err != nil {
		up.Abandon()
		st.up = nil
		st.mu.Unlock()
		st.fileError(up.ID(), "%s", err.Error())
		return
	}
	complete := up.Written() == up.Size()
	if complete {
		st.up = nil
	}
	st.mu.Unlock()

	if ack {
		st.send(up.Progress())
	}
	if complete {
		st.send(up.Commit())
		st.act.transfers.Add(1)
	}
}

// cleanup aborts both directions when the channel dies (also fired by
// pc.Close during session teardown).
func (st *filesState) cleanup() {
	st.mu.Lock()
	if st.up != nil {
		st.up.Abandon()
		st.up = nil
	}
	dl := st.dl
	st.dl = nil
	st.mu.Unlock()
	if dl == nil {
		return
	}
	dl.stopped.Store(true)
	if dl.cancel != nil {
		dl.cancel()
	}
	if dl.done != nil {
		select {
		case <-dl.done:
		case <-time.After(2 * time.Second):
		}
	}
}
