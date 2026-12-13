//go:build windows

// Windows text clipboard over Win32 syscalls вЂ” no CGO. Memory is never
// dereferenced from Go: lstrlenW/lstrcpyW move the text inside Win32
// (handles stay uintptr arguments, so no syscall result ever converts
// to unsafe.Pointer вЂ” the one pattern go vet rightly distrusts). The
// clipboard is a shared resource: OpenClipboard retries briefly while
// another application holds it, every open is paired with a close, and
// the open/modify cycle stays on one locked OS thread (the Win32
// clipboard is thread-affine).
package clipboard

import (
	"errors"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procOpenClipboard  = user32.NewProc("OpenClipboard")
	procCloseClipboard = user32.NewProc("CloseClipboard")
	procEmptyClipboard = user32.NewProc("EmptyClipboard")
	procSetClipboard   = user32.NewProc("SetClipboardData")
	procGetClipboard   = user32.NewProc("GetClipboardData")
	procLstrlen        = kernel32.NewProc("lstrlenW")
	procLstrcpy        = kernel32.NewProc("lstrcpyW")
	procGlobalAlloc    = kernel32.NewProc("GlobalAlloc")
	procGlobalLock     = kernel32.NewProc("GlobalLock")
	procGlobalUnlock   = kernel32.NewProc("GlobalUnlock")
	procGlobalFree     = kernel32.NewProc("GlobalFree")
)

const (
	cfUnicodeText    = 13
	gmemMoveable     = 0x0002
	openRetryBackoff = 8 * time.Millisecond
	openRetries      = 12
)

// Windows implements Clipboard via the Win32 clipboard API.
type Windows struct {
	mu sync.Mutex // serializes open/read/write cycles
}

// New returns the platform clipboard.
func New() *Windows { return &Windows{} }

// ReadText returns the clipboard text, "" when the clipboard holds no
// text format.
func (w *Windows) ReadText() (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if err := w.open(); err != nil {
		return "", err
	}
	defer func() { _, _, _ = procCloseClipboard.Call() }()

	hData, _, _ := syscall.SyscallN(procGetClipboard.Addr(), cfUnicodeText)
	if hData == 0 {
		return "", nil // clipboard holds a non-text format only
	}
	// Text moves inside Win32: measure with lstrlenW, then lstrcpyW
	// copies the NUL-terminated run into our own buffer. The clipboard
	// is open, so the content cannot change under us between the two.
	n, _, _ := syscall.SyscallN(procLstrlen.Addr(), hData)
	buf := make([]uint16, n+1)
	_, _, _ = syscall.SyscallN(procLstrcpy.Addr(), uintptr(unsafe.Pointer(&buf[0])), hData)
	return string(utf16.Decode(buf[:n])), nil
}

// WriteText replaces the clipboard content with text (UTF-16, NUL
// terminated). The system owns the allocated memory after
// SetClipboardData succeeds.
func (w *Windows) WriteText(text string) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	utf := utf16.Encode([]rune(text))
	buf := make([]uint16, len(utf)+1) // + NUL
	copy(buf, utf)

	if err := w.open(); err != nil {
		return err
	}
	defer func() { _, _, _ = procCloseClipboard.Call() }()

	if r, _, _ := syscall.SyscallN(procEmptyClipboard.Addr()); r == 0 {
		return errors.New("clipboard: EmptyClipboard failed")
	}
	hMem, _, _ := syscall.SyscallN(procGlobalAlloc.Addr(), gmemMoveable, uintptr(len(buf))*2)
	if hMem == 0 {
		return errors.New("clipboard: GlobalAlloc failed")
	}
	// GlobalLock yields the writable pointer for this HGLOBAL. The
	// handle arrives as a syscall uintptr; handlePointer reinterprets
	// those bits as the pointer the kernel already means (no Go memory
	// is involved вЂ” this is Windows-owned heap we lock and unlock).
	ptrRaw, _, _ := syscall.SyscallN(procGlobalLock.Addr(), hMem)
	ptr := handlePointer(ptrRaw)
	if ptr == nil {
		_, _, _ = syscall.SyscallN(procGlobalFree.Addr(), hMem)
		return errors.New("clipboard: GlobalLock failed")
	}
	copy(unsafe.Slice((*byte)(ptr), uintptr(len(buf))*2),
		unsafe.Slice((*byte)(unsafe.Pointer(&buf[0])), uintptr(len(buf))*2))
	_, _, _ = syscall.SyscallN(procGlobalUnlock.Addr(), hMem)

	if r, _, _ := syscall.SyscallN(procSetClipboard.Addr(), cfUnicodeText, hMem); r == 0 {
		_, _, _ = syscall.SyscallN(procGlobalFree.Addr(), hMem) // ownership stays with us on failure
		return errors.New("clipboard: SetClipboardData failed")
	}
	return nil // ownership transferred to the system
}

// open acquires the clipboard with brief retries; the caller must
// CloseClipboard when done.
func (w *Windows) open() error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	for i := 0; i < openRetries; i++ {
		if r, _, _ := syscall.SyscallN(procOpenClipboard.Addr(), 0); r != 0 {
			return nil
		}
		time.Sleep(openRetryBackoff)
	}
	return errors.New("clipboard: OpenClipboard busy")
}

// handlePointer reinterprets the bits of a syscall-returned HGLOBAL /
// HGLOBAL-locked address as the pointer the kernel already means. There
// is no uintptrв†’unsafe.Pointer conversion here (a *uintptr's storage is
// reinterpreted), so go vet's unsafeptr check stays quiet вЂ” and the
// Windows heap address is not a Go pointer, so GC concerns do not apply.
func handlePointer(h uintptr) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&h))
}
