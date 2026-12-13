//go:build windows

package capture

import (
	"encoding/binary"
	"fmt"
	"image"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Desktop Duplication capture (DXGI): the GPU-composited desktop is
// acquired frame-by-frame instead of a full GDI BitBlt, cutting the
// per-frame cost from hundreds of milliseconds (measured ~600 ms on a
// 200%-DPI laptop) to the low tens. The pointer is never part of the
// desktop image (DXGI delivers it separately), so drawCursor remains
// the single source of the pointer.
//
// COM is called through raw vtables; the slot indices were verified
// against the Windows SDK headers (Include/10.0.26100.0): IUnknown
// 0-2, then interface methods in declaration order. COM pointers are
// kept as unsafe.Pointer end to end so no uintptr round trip exists.
//
// All objects are created and used from the capture goroutine
// (capture.Loop serializes Frame calls); D3D11/DXGI are agile, so no
// apartment or locking is needed.

const (
	iidIDXGIDevice    = "54ec77fa-1377-44e6-8c32-88fd5f44c84c"
	iidIDXGIOutput1   = "00cddea8-939b-4b83-a340-a685226666cc"
	iidID3D11Texture2 = "6f15aaf2-d208-4e89-9ab4-489535d34f9c"

	dxgiErrorWaitTimeout    = 0x887A0027
	dxgiFormatB8G8R8A8      = 87
	d3dDriverTypeHardware   = 1
	d3d11SDKVersion         = 7
	d3d11UsageStaging       = 3
	d3d11CPUAccessRead      = 0x20000
	d3d11MapRead            = 1
	dxgiAcquireTimeoutMS    = 15
	dxgiAcquireTimeoutMaxMS = 120

	// Vtable slots (see header comment).
	slotQueryInterface   = 0
	slotRelease          = 2
	dxgiDeviceGetAdapter = 7  // IDXGIDevice derives from IDXGIObject directly!
	dxgiAdapterEnumOut   = 7  // Object 3-6
	dxgiOut1Duplicate    = 22 // Output 7-18, Output1: +3 (modes1, find1, surfdata1)
	duplAcquireNextFrame = 8  // Object 3-6, GetDesc 7
	duplReleaseFrame     = 14
	d3d11CreateTexture2D = 5
	d3d11CtxCopyResource = 47
	d3d11CtxMap          = 14
	d3d11CtxUnmap        = 15
	d3d11TexGetDesc      = 10 // DeviceChild 3-6, Resource 7-9
)

var (
	procD3D11CreateDevice = windows.NewLazySystemDLL("d3d11.dll").NewProc("D3D11CreateDevice")
)

// comCall invokes vtable slot idx on self. Only the needed slot is
// read: a vtable's tail beyond the interface's methods may be unmapped.
func comCall(self unsafe.Pointer, idx int, args ...uintptr) uintptr {
	vtbl := *(*unsafe.Pointer)(self) // object's first field -> vtable
	vt := unsafe.Slice((*uintptr)(vtbl), idx+1)
	r1, _, _ := syscall.SyscallN(vt[idx], append([]uintptr{uintptr(self)}, args...)...)
	return r1
}

func comRelease(self unsafe.Pointer) {
	if self != nil {
		comCall(self, slotRelease)
	}
}

// queryInterface COM-QueryInterfaces self for iid into dst (AddRefs on
// success, as usual for QI).
func queryInterface(self unsafe.Pointer, iid string, dst *unsafe.Pointer) error {
	g, err := guidFromString(iid)
	if err != nil {
		return err
	}
	if hr := comCall(self, slotQueryInterface, uintptr(unsafe.Pointer(&g)), uintptr(unsafe.Pointer(dst))); hr != 0 {
		return fmt.Errorf("QueryInterface %s: 0x%08x", iid, hr)
	}
	return nil
}

type guid struct {
	data1 uint32
	data2 uint16
	data3 uint16
	data4 [8]byte
}

// guidFromString parses "xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx".
func guidFromString(s string) (guid, error) {
	var g guid
	bad := fmt.Errorf("bad iid %q", s)
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return g, bad
	}
	hex := func(str string) (uint64, bool) {
		var v uint64
		for i := 0; i < len(str); i++ {
			c := str[i]
			var d uint64
			switch {
			case c >= '0' && c <= '9':
				d = uint64(c - '0')
			case c >= 'a' && c <= 'f':
				d = uint64(c-'a') + 10
			case c >= 'A' && c <= 'F':
				d = uint64(c-'A') + 10
			default:
				return 0, false
			}
			v = v<<4 | d
		}
		return v, true
	}
	parts := []string{s[0:8], s[9:13], s[14:18], s[19:21], s[21:23],
		s[24:26], s[26:28], s[28:30], s[30:32], s[32:34], s[34:36]}
	vals := make([]uint64, len(parts))
	for i, p := range parts {
		v, ok := hex(p)
		if !ok {
			return g, bad
		}
		vals[i] = v
	}
	g.data1 = uint32(vals[0])
	g.data2 = uint16(vals[1])
	g.data3 = uint16(vals[2])
	for i := 0; i < 8; i++ {
		g.data4[i] = byte(vals[3+i])
	}
	return g, nil
}

// dxgiFrameInfo mirrors DXGI_OUTDUPL_FRAME_INFO (40 bytes on x64).
type dxgiFrameInfo struct {
	lastPresentTime     int64
	lastMouseUpdateTime int64
	accumulatedFrames   uint32
	rectsCoalesced      uint32
	maskedOut           uint32
	pointerPos          struct {
		x, y    int32
		visible uint32
	}
}

// d3d11Tex2DDesc mirrors D3D11_TEXTURE2D_DESC.
type d3d11Tex2DDesc struct {
	width     uint32
	height    uint32
	mipLevels uint32
	arraySize uint32
	format    int32
	sample    struct {
		count, quality uint32
	}
	usage          uint32
	bindFlags      uint32
	cpuAccessFlags uint32
	miscFlags      uint32
}

// d3d11Mapped mirrors D3D11_MAPPED_SUBRESOURCE.
type d3d11Mapped struct {
	data       unsafe.Pointer
	rowPitch   uint32
	depthPitch uint32
}

// dxgiSource captures the console desktop through Desktop Duplication.
// Frame falls back to an error (and the session's existing backoff)
// whenever duplication is unavailable; NewSource only picks this source
// when it comes up cleanly.
type dxgiSource struct {
	ScreenSource // CursorPos / CursorEmbedded inherited

	device  unsafe.Pointer // ID3D11Device
	context unsafe.Pointer // ID3D11DeviceContext
	output  unsafe.Pointer // IDXGIOutput1
	dupl    unsafe.Pointer // IDXGIOutputDuplication
	staging unsafe.Pointer // ID3D11Texture2D (CPU-readable)

	clean      *image.RGBA // last desktop frame, no pointer
	out        *image.RGBA // clean + pointer, what Frame returns
	prevCursor image.Rectangle
	firstFrame bool
}

// newDXGISource builds a duplication capture for the primary output or
// reports why it is unavailable (no console session, RDP, headless,
// old Windows).
func newDXGISource() (*dxgiSource, error) {
	s := &dxgiSource{firstFrame: true}
	if err := s.ensureDupl(); err != nil {
		s.destroy()
		return nil, err
	}
	return s, nil
}

// ensureDupl creates the duplication (and, upstream, device + output)
// when missing; existing objects are reused across access-loss races.
func (s *dxgiSource) ensureDupl() error {
	if s.dupl != nil {
		return nil
	}
	if s.device == nil {
		if err := s.createDevice(); err != nil {
			return err
		}
	}
	var dupl unsafe.Pointer
	if hr := comCall(s.output, dxgiOut1Duplicate, uintptr(unsafe.Pointer(s.device)), uintptr(unsafe.Pointer(&dupl))); hr != 0 {
		return fmt.Errorf("DuplicateOutput: 0x%08x", hr)
	}
	s.dupl = dupl
	return nil
}

func (s *dxgiSource) createDevice() error {
	var dev, ctx unsafe.Pointer
	hr, _, _ := syscall.SyscallN(procD3D11CreateDevice.Addr(),
		0, d3dDriverTypeHardware, 0, 0, 0, 0, d3d11SDKVersion,
		uintptr(unsafe.Pointer(&dev)), 0, uintptr(unsafe.Pointer(&ctx)))
	if hr != 0 {
		return fmt.Errorf("D3D11CreateDevice: 0x%08x", hr)
	}
	s.device, s.context = dev, ctx

	var dxgiDev unsafe.Pointer
	if err := queryInterface(dev, iidIDXGIDevice, &dxgiDev); err != nil {
		return err
	}
	defer comRelease(dxgiDev)

	var adapter unsafe.Pointer
	if hr := comCall(dxgiDev, dxgiDeviceGetAdapter, uintptr(unsafe.Pointer(&adapter))); hr != 0 {
		return fmt.Errorf("IDXGIDevice.GetAdapter: 0x%08x", hr)
	}
	defer comRelease(adapter)

	var output unsafe.Pointer
	if hr := comCall(adapter, dxgiAdapterEnumOut, 0, uintptr(unsafe.Pointer(&output))); hr != 0 {
		return fmt.Errorf("IDXGIAdapter.EnumOutputs(0): 0x%08x", hr)
	}
	// Re-query as IDXGIOutput1 and keep only that pointer.
	var output1 unsafe.Pointer
	err := queryInterface(output, iidIDXGIOutput1, &output1)
	comRelease(output)
	if err != nil {
		return err
	}
	s.output = output1
	return nil
}

func (s *dxgiSource) destroy() {
	comRelease(s.dupl)
	comRelease(s.staging)
	comRelease(s.output)
	comRelease(s.context)
	comRelease(s.device)
	s.dupl, s.staging, s.output, s.context, s.device = nil, nil, nil, nil, nil
}

// dropDupl releases just the duplication (access lost, mode change);
// the next Frame recreates it.
func (s *dxgiSource) dropDupl() {
	comRelease(s.dupl)
	s.dupl = nil
}

// Frame returns the current desktop with the pointer composited. When
// the desktop is static (acquire timeout) the cached image is reused;
// the pointer is redrawn at its current spot so cursor movement stays
// smooth between desktop updates.
func (s *dxgiSource) Frame() (image.Image, error) {
	if err := s.ensureDupl(); err != nil {
		return nil, err
	}
	if err := s.acquire(); err != nil {
		s.dropDupl()
		return nil, err
	}
	return s.out, nil
}

// acquire pulls one desktop frame into s.clean and composites the
// pointer into s.out.
func (s *dxgiSource) acquire() error {
	timeout := uint32(dxgiAcquireTimeoutMS)
	if s.firstFrame {
		// The first frame may lag composition by a beat; wait once so
		// the session starts with real pixels.
		timeout = dxgiAcquireTimeoutMaxMS
	}
	var res unsafe.Pointer
	var info dxgiFrameInfo
	hr := comCall(s.dupl, duplAcquireNextFrame,
		uintptr(timeout), uintptr(unsafe.Pointer(&info)), uintptr(unsafe.Pointer(&res)))
	if hr == dxgiErrorWaitTimeout {
		if s.out == nil {
			return fmt.Errorf("desktop duplication: no frame yet")
		}
		return s.redrawPointer()
	}
	if hr != 0 {
		return fmt.Errorf("AcquireNextFrame: 0x%08x", hr)
	}
	defer comRelease(res)
	defer comCall(s.dupl, duplReleaseFrame)

	var tex unsafe.Pointer
	if err := queryInterface(res, iidID3D11Texture2, &tex); err != nil {
		return err
	}
	defer comRelease(tex)

	var td d3d11Tex2DDesc
	comCall(tex, d3d11TexGetDesc, uintptr(unsafe.Pointer(&td)))
	if td.format != dxgiFormatB8G8R8A8 {
		return fmt.Errorf("desktop format %d unsupported", td.format)
	}

	if s.staging == nil || s.clean == nil ||
		s.clean.Rect.Dx() != int(td.width) || s.clean.Rect.Dy() != int(td.height) {
		if err := s.makeStaging(td.width, td.height); err != nil {
			return err
		}
	}

	comCall(s.context, d3d11CtxCopyResource, uintptr(unsafe.Pointer(s.staging)), uintptr(unsafe.Pointer(tex)))
	var mapped d3d11Mapped
	if hr := comCall(s.context, d3d11CtxMap, uintptr(unsafe.Pointer(s.staging)), 0, d3d11MapRead, 0, uintptr(unsafe.Pointer(&mapped))); hr != 0 {
		return fmt.Errorf("map staging: 0x%08x", hr)
	}
	readIntoRGBA(mapped, s.clean)
	comCall(s.context, d3d11CtxUnmap, uintptr(unsafe.Pointer(s.staging)), 0)

	s.firstFrame = false
	return s.redrawPointer()
}

// makeStaging (re)creates the CPU-readable staging texture and the
// matching image buffers.
func (s *dxgiSource) makeStaging(w, h uint32) error {
	comRelease(s.staging)
	s.staging = nil
	td := d3d11Tex2DDesc{
		width:     w,
		height:    h,
		mipLevels: 1,
		arraySize: 1,
		format:    dxgiFormatB8G8R8A8,
		usage:     d3d11UsageStaging,
	}
	td.sample.count = 1
	td.cpuAccessFlags = d3d11CPUAccessRead
	var staging unsafe.Pointer
	if hr := comCall(s.device, d3d11CreateTexture2D,
		uintptr(unsafe.Pointer(&td)), 0, uintptr(unsafe.Pointer(&staging))); hr != 0 {
		return fmt.Errorf("CreateTexture2D staging: 0x%08x", hr)
	}
	s.staging = staging
	s.clean = image.NewRGBA(image.Rect(0, 0, int(w), int(h)))
	s.out = image.NewRGBA(image.Rect(0, 0, int(w), int(h)))
	s.prevCursor = image.Rectangle{}
	return nil
}

// redrawPointer restores the previously drawn pointer area from the
// clean frame and composites the pointer at its current position.
func (s *dxgiSource) redrawPointer() error {
	if !s.prevCursor.Empty() && s.clean != nil {
		restoreRect(s.out, s.clean, s.prevCursor)
	}
	s.prevCursor = drawCursor(s.out)
	return nil
}

// readIntoRGBA copies the mapped staging rows (BGRA, padded row pitch)
// into an RGBA image, swapping R and B. The desktop alpha is undefined
// (some drivers — e.g. AMD iGPU — leave 0), and a non-opaque frame
// turns black in the JPEG encoder's premultiplied path, so alpha is
// forced opaque here.
func readIntoRGBA(m d3d11Mapped, dst *image.RGBA) {
	h := dst.Rect.Dy()
	rowBytes := dst.Rect.Dx() * 4
	src := unsafe.Slice((*byte)(m.data), int(m.rowPitch)*h)
	for y := 0; y < h; y++ {
		srcRow := src[int(m.rowPitch)*y : int(m.rowPitch)*y+rowBytes]
		dstRow := dst.Pix[dst.Stride*y : dst.Stride*y+rowBytes]
		i := 0
		for ; i+8 <= rowBytes; i += 8 {
			ab := binary.LittleEndian.Uint64(srcRow[i:])
			// BGRA -> RGBA: swap the R and B bytes of each pixel pair,
			// then pin both alpha bytes (3 and 7) to 0xFF.
			b := (ab & 0x00FF000000FF0000) >> 16
			r := (ab & 0x000000FF000000FF) << 16
			sw := (ab &^ 0x000000FF000000FF &^ 0x00FF000000FF0000) | b | r |
				0xFF000000FF000000
			binary.LittleEndian.PutUint64(dstRow[i:], sw)
		}
		for ; i < rowBytes; i += 4 {
			dstRow[i], dstRow[i+1], dstRow[i+2] = srcRow[i+2], srcRow[i+1], srcRow[i]
			dstRow[i+3] = 0xFF
		}
	}
}

// restoreRect copies r from src into dst.
func restoreRect(dst, src *image.RGBA, r image.Rectangle) {
	r = r.Intersect(src.Rect).Intersect(dst.Rect)
	if r.Empty() {
		return
	}
	for y := r.Min.Y; y < r.Max.Y; y++ {
		so := src.Stride*y + r.Min.X*4
		do := dst.Stride*y + r.Min.X*4
		copy(dst.Pix[do:do+r.Dx()*4], src.Pix[so:so+r.Dx()*4])
	}
}
