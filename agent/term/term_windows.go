//go:build windows

// Package term runs a shell in a Windows PseudoConsole (ConPTY, ADR-009
// M4b) and exposes it as a byte pipe with resize. Pure Go via
// golang.org/x/sys/windows — no CGO, mirroring the input injector's
// approach. STARTUPINFOEXW sizing follows the local x/sys layout so the
// struct matches whatever this Windows build expects.
package term

import (
	"errors"
	"fmt"
	"io"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	kernel32         = windows.NewLazySystemDLL("kernel32.dll")
	procCreatePseudo = kernel32.NewProc("CreatePseudoConsole")
	procResizePseudo = kernel32.NewProc("ResizePseudoConsole")
	procClosePseudo  = kernel32.NewProc("ClosePseudoConsole")
	procUpdateAttr   = kernel32.NewProc("UpdateProcThreadAttribute")
)

// attrPseudoConsole is PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE.
const attrPseudoConsole = 0x00020016

// coord is the Win32 COORD packed as one DWORD (X low, Y high).
func coord(x, y uint16) uintptr { return uintptr(x) | uintptr(y)<<16 }

// Terminal is one ConPTY-backed shell session: one reader goroutine and
// one writer goroutine plus Close from the session teardown.
type Terminal struct {
	mu     sync.Mutex
	pc     windows.Handle
	inW    windows.Handle // the shell's stdin, our write end
	outR   windows.Handle // the shell's output, our read end
	procH  windows.Handle
	thread windows.Handle
	attrs  *windows.ProcThreadAttributeListContainer
	pi     windows.ProcessInformation
	closed bool
	exited chan struct{}
	once   sync.Once
}

// Start launches the shell command line in a cols×rows pseudoconsole.
func Start(shell string, cols, rows uint16) (*Terminal, error) {
	if cols == 0 {
		cols = 80
	}
	if rows == 0 {
		rows = 24
	}
	// ptyIn/ptyOut go to the pseudoconsole; cmdIn/cmdOut are ours.
	var ptyIn, cmdIn, cmdOut, ptyOut windows.Handle
	if err := windows.CreatePipe(&ptyIn, &cmdIn, nil, 0); err != nil {
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}
	if err := windows.CreatePipe(&cmdOut, &ptyOut, nil, 0); err != nil {
		_ = windows.CloseHandle(ptyIn)
		_ = windows.CloseHandle(cmdIn)
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}
	t := &Terminal{inW: cmdIn, outR: cmdOut, exited: make(chan struct{})}

	// CreatePseudoConsole returns HRESULT (0 = S_OK).
	hres, _, _ := procCreatePseudo.Call(coord(cols, rows), uintptr(ptyIn), uintptr(ptyOut), 0, uintptr(unsafe.Pointer(&t.pc)))
	_ = windows.CloseHandle(ptyIn)
	_ = windows.CloseHandle(ptyOut)
	if hres != 0 {
		_ = windows.CloseHandle(cmdIn)
		_ = windows.CloseHandle(cmdOut)
		return nil, fmt.Errorf("CreatePseudoConsole: HRESULT 0x%x", hres)
	}

	attrs, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		t.closeAll()
		return nil, fmt.Errorf("NewProcThreadAttributeList: %w", err)
	}
	t.attrs = attrs
	// The attribute value is the HPCON handle itself (MS ConPTY sample);
	// raw syscall keeps vet happy about the uintptr handle.
	if r1, _, callErr := procUpdateAttr.Call(
		uintptr(unsafe.Pointer(attrs.List())), 0, attrPseudoConsole,
		uintptr(t.pc), unsafe.Sizeof(t.pc), 0, 0); r1 != 1 {
		t.closeAll()
		return nil, fmt.Errorf("UpdateProcThreadAttribute: %v", callErr)
	}

	// The EX struct is passed as &si.StartupInfo: the kernel reads si.Cb
	// bytes, which covers the attribute list pointer right after the
	// base struct.
	var siEx windows.StartupInfoEx
	siEx.Cb = uint32(unsafe.Sizeof(siEx))
	siEx.Flags = windows.STARTF_USESTDHANDLES // ConPTY needs the flag; handles stay NULL
	siEx.ProcThreadAttributeList = attrs.List()

	cmd, err := windows.UTF16PtrFromString(shell)
	if err != nil {
		t.closeAll()
		return nil, fmt.Errorf("shell command: %w", err)
	}
	if err := windows.CreateProcess(nil, cmd, nil, nil, false,
		windows.EXTENDED_STARTUPINFO_PRESENT, nil, nil, &siEx.StartupInfo, &t.pi); err != nil {
		t.closeAll()
		return nil, fmt.Errorf("CreateProcess(%q): %w", shell, err)
	}
	t.procH = t.pi.Process
	t.thread = t.pi.Thread
	return t, nil
}

// mkPipe-free: pipes come from windows.CreatePipe above.

// Read reads shell output. Returns io.EOF after the shell exits or the
// terminal is closed.
func (t *Terminal) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	t.mu.Lock()
	h := t.outR
	t.mu.Unlock()
	if h == 0 {
		return 0, io.EOF
	}
	var got uint32
	err := windows.ReadFile(h, b, &got, nil)
	if err != nil || got == 0 {
		return 0, io.EOF
	}
	return int(got), nil
}

// Write feeds the shell's stdin.
func (t *Terminal) Write(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	t.mu.Lock()
	h := t.inW
	t.mu.Unlock()
	if h == 0 {
		return 0, errors.New("terminal stdin closed")
	}
	var put uint32
	if err := windows.WriteFile(h, b, &put, nil); err != nil {
		return 0, errors.New("terminal stdin closed")
	}
	return int(put), nil
}

// Resize resizes the pseudoconsole.
func (t *Terminal) Resize(cols, rows uint16) error {
	if cols == 0 || rows == 0 {
		return errors.New("bad terminal size")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.pc == 0 {
		return errors.New("terminal closed")
	}
	hres, _, _ := procResizePseudo.Call(uintptr(t.pc), coord(cols, rows))
	if hres != 0 {
		return fmt.Errorf("ResizePseudoConsole: HRESULT 0x%x", hres)
	}
	return nil
}

// Done is closed when the shell process exits or the terminal is closed.
func (t *Terminal) Done() <-chan struct{} { return t.exited }

// ExitCode reports the shell's exit code, or -1 while it is running.
func (t *Terminal) ExitCode() int32 {
	t.mu.Lock()
	h := t.procH
	t.mu.Unlock()
	if h == 0 {
		return -1
	}
	event, err := windows.WaitForSingleObject(h, 0)
	if err != nil || event != windows.WAIT_OBJECT_0 {
		return -1
	}
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return -1
	}
	return int32(code)
}

// Close kills the shell and tears the pseudoconsole down. Idempotent.
func (t *Terminal) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	pc, procH, thread, inW, outR, attrs := t.pc, t.procH, t.thread, t.inW, t.outR, t.attrs
	t.pc, t.procH, t.thread, t.inW, t.outR, t.attrs = 0, 0, 0, 0, 0, nil
	t.mu.Unlock()

	t.once.Do(func() { close(t.exited) })
	// Closing the pseudoconsole first breaks the pipes (conhost exits),
	// which wakes a blocked ReadFile with EOF.
	if pc != 0 {
		_, _, _ = procClosePseudo.Call(uintptr(pc))
	}
	if procH != 0 {
		_ = windows.TerminateProcess(procH, 1)
		_, _ = windows.WaitForSingleObject(procH, 5000)
	}
	if inW != 0 {
		_ = windows.CloseHandle(inW)
	}
	if outR != 0 {
		_ = windows.CloseHandle(outR)
	}
	if thread != 0 {
		_ = windows.CloseHandle(thread)
	}
	if procH != 0 {
		_ = windows.CloseHandle(procH)
	}
	if attrs != nil {
		attrs.Delete()
	}
	return nil
}

// closeAll is the Start failure path: everything is still open.
func (t *Terminal) closeAll() {
	t.mu.Lock()
	pc, inW, outR, attrs := t.pc, t.inW, t.outR, t.attrs
	t.pc, t.inW, t.outR, t.attrs = 0, 0, 0, nil
	t.mu.Unlock()
	t.once.Do(func() { close(t.exited) })
	if pc != 0 {
		_, _, _ = procClosePseudo.Call(uintptr(pc))
	}
	if inW != 0 {
		_ = windows.CloseHandle(inW)
	}
	if outR != 0 {
		_ = windows.CloseHandle(outR)
	}
	if attrs != nil {
		attrs.Delete()
	}
}
