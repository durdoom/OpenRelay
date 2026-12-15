//go:build windows

package capture

import (
	"encoding/binary"
	"fmt"
	"image"
	"log/slog"
	"sync"
	"syscall"
	"time"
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
	dxgiErrorMoreData       = 0x887A0003
	dxgiFormatB8G8R8A8      = 87
	d3dDriverTypeHardware   = 1
	d3d11SDKVersion         = 7
	d3d11UsageStaging       = 3
	d3d11CPUAccessRead      = 0x20000
	d3d11MapRead            = 1
	dxgiAcquireTimeoutMS    = 15
	dxgiAcquireTimeoutMaxMS = 120
	dxgiMaxDirtyRects       = 4096

	// Vtable slots (see header comment).
	slotQueryInterface   = 0
	slotRelease          = 2
	dxgiDeviceGetAdapter = 7  // IDXGIDevice derives from IDXGIObject directly!
	dxgiAdapterEnumOut   = 7  // Object 3-6
	dxgiOutGetDesc       = 7  // IDXGIOutput::GetDesc (Object 3-6)
	dxgiOut1Duplicate    = 22 // Output 7-18, Output1: +3 (modes1, find1, surfdata1)
	duplAcquireNextFrame = 8  // Object 3-6, GetDesc 7
	duplGetDirtyRects    = 9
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
// A nil self returns 0 instead of dereferencing null: drivers have been
// observed returning S_OK with a NULL out-resource during desktop
// transitions, and one panic here kills the whole agent.
func comCall(self unsafe.Pointer, idx int, args ...uintptr) uintptr {
	if self == nil {
		return 0
	}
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

// dxgiRect mirrors DXGI_RECT.
type dxgiRect struct {
	left, top, right, bottom int32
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

// dxgiOutputDesc mirrors DXGI_OUTPUT_DESC (x64): DeviceName[32] WCHAR,
// AttachedToDesktop UINT, Rotation, DesktopCoordinates RECT, Monitor.
type dxgiOutputDesc struct {
	deviceName [32]uint16
	attached   uint32
	rotation   uint32
	coords     dxgiRect
	monitor    uintptr
}

// dxgiSource captures one desktop output through Desktop Duplication.
// Some drivers (MPO/panel-self-refresh on AMD iGPUs) do not keep the
// full duplicated texture valid — only the dirty-rect regions carry
// fresh content and the rest reads black. So the source never trusts a
// full-texture copy: the base image comes from one GDI capture and the
// desktop is maintained by applying AcquireNextFrame's dirty rects on
// top. Persistent DXGI failure falls back to the GDI source for a
// cooldown, then retries. Frames are cursor-free: the pointer position
// rides along as session cursor messages.
type dxgiSource struct {
	// gdi is the GDI fallback and base-capture source, pinned to the
	// same display (CursorPos normalization + rebase() reuse it).
	gdi ScreenSource

	// mu serializes the COM state machine: the source is shared across
	// sessions (Manager-level), and one session's teardown can overlap
	// the next session's first frames — unsynchronized dropDupl/acquire
	// interleavings there crashed the agent (nil deref mid-acquire).
	mu      sync.Mutex
	device  unsafe.Pointer // ID3D11Device
	context unsafe.Pointer // ID3D11DeviceContext
	output  unsafe.Pointer // IDXGIOutput1
	dupl    unsafe.Pointer // IDXGIOutputDuplication
	staging unsafe.Pointer // ID3D11Texture2D (CPU-readable)
	outIdx  int            // requested enumeration index (recreate path)

	clean      *image.RGBA // desktop (base + deltas), what Frame returns
	firstFrame bool
	needBase   bool
	failures   int
	gdiUntil   time.Time // failover window after persistent DXGI errors
}

// newDXGISourceAt builds a duplication capture for display index (the
// capture.Displays enumeration). On adapters where the DXGI output
// geometry disagrees with the capture path's physical bounds — or the
// desktop coordinates don't line up — it fails and the caller falls
// back to GDI for that display rather than capture the wrong screen.
func newDXGISourceAt(index int) (*dxgiSource, error) {
	if _, ok := displayByIndex(index); !ok {
		return nil, errNoDisplay{}
	}
	s := &dxgiSource{
		gdi:        ScreenSource{Display: index},
		outIdx:     index,
		firstFrame: true,
		needBase:   true,
	}
	if err := s.ensureDupl(); err != nil {
		s.destroy()
		return nil, err
	}
	// The duplication must show the requested display's pixels: an
	// output whose desktop coordinates don't match the capture bounds
	// means the enumerations disagree. DXGI stays only on an exact
	// match — GDI is always correct.
	if got := s.outputRect(); got != captureBounds(index) {
		s.destroy()
		return nil, fmt.Errorf("output %d covers %v, capture bounds are %v", s.outIdx, got, captureBounds(index))
	}
	return s, nil
}

// outputRect reads the current output's desktop coordinates (zero when
// the output is gone).
func (s *dxgiSource) outputRect() image.Rectangle {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.output == nil {
		return image.Rectangle{}
	}
	var desc dxgiOutputDesc
	if hr := comCall(s.output, dxgiOutGetDesc, uintptr(unsafe.Pointer(&desc))); hr != 0 {
		return image.Rectangle{}
	}
	return image.Rect(int(desc.coords.left), int(desc.coords.top), int(desc.coords.right), int(desc.coords.bottom))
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
	if hr := comCall(adapter, dxgiAdapterEnumOut, uintptr(s.outIdx), uintptr(unsafe.Pointer(&output))); hr != 0 {
		return fmt.Errorf("IDXGIAdapter.EnumOutputs(%d): 0x%08x", s.outIdx, hr)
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
	s.mu.Lock()
	defer s.mu.Unlock()
	comRelease(s.dupl)
	comRelease(s.staging)
	comRelease(s.output)
	comRelease(s.context)
	comRelease(s.device)
	s.dupl, s.staging, s.output, s.context, s.device = nil, nil, nil, nil, nil
}

// Close releases the duplication and the D3D11 device: per-request
// sources (device-list thumbnails) must not leak COM objects.
func (s *dxgiSource) Close() { s.destroy() }

// dropDupl releases just the duplication (access lost, mode change);
// the next Frame recreates it. The desktop must be reseeded from GDI:
// a recreated duplication's first texture is not an accumulation of
// everything missed.
func (s *dxgiSource) dropDupl() {
	comRelease(s.dupl)
	s.dupl = nil
	s.needBase = true
}

// Frame returns the current desktop. When the desktop is static
// (acquire timeout) the cached image is reused — pointer movement needs
// no new frame anyway, it travels as cursor messages. After 5
// consecutive DXGI errors the source serves plain GDI frames for a
// minute before retrying DXGI.
func (s *dxgiSource) Frame() (image.Image, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Now().Before(s.gdiUntil) {
		return s.gdi.Frame()
	}
	if err := s.ensureDupl(); err != nil {
		s.failAfterError()
		return nil, err
	}
	if err := s.acquire(); err != nil {
		s.dropDupl()
		s.failures++
		if s.failures >= 5 {
			s.gdiUntil = time.Now().Add(gdiFailoverCooldown)
			s.failures = 0
			slog.Warn("desktop duplication keeps failing; GDI capture for a while", "err", err)
		}
		return nil, err
	}
	s.failures = 0
	return s.clean, nil
}

func (s *dxgiSource) failAfterError() {
	s.failures++
	if s.failures >= 5 {
		s.gdiUntil = time.Now().Add(gdiFailoverCooldown)
		s.failures = 0
	}
}

// gdiFailoverCooldown is how long Frame serves GDI after persistent
// DXGI errors (secure desktop stuck, HDR switch, driver reset).
const gdiFailoverCooldown = time.Minute

// rebase reseeds clean from a GDI capture (a full correct desktop).
func (s *dxgiSource) rebase() {
	img, err := s.gdi.rawFrame()
	if err != nil || img.Rect.Dx() != s.clean.Rect.Dx() || img.Rect.Dy() != s.clean.Rect.Dy() {
		return // keep previous content; sizes reconciled on next makeStaging
	}
	copy(s.clean.Pix, img.Pix)
	s.needBase = false
}

// acquire pulls one desktop frame's dirty rects into the maintained
// image.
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
		if s.clean == nil {
			return fmt.Errorf("desktop duplication: no frame yet")
		}
		return nil // static desktop: keep serving the cached image
	}
	if hr != 0 {
		return fmt.Errorf("AcquireNextFrame: 0x%08x", hr)
	}
	if res == nil {
		// S_OK with a NULL resource: seen on rapid session churn
		// (drivers mid-transition). Not dereferenceable — treat like
		// an access loss: drop the duplication, caller backs off.
		return fmt.Errorf("AcquireNextFrame: ok but nil resource")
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
	if s.needBase {
		s.rebase() // fresh duplication or fresh size: full GDI base first
	}

	rects, fullRefresh, err := s.dirtyRects(info)
	if err != nil {
		return err
	}
	if fullRefresh {
		s.rebase()
		s.firstFrame = false
		return nil
	}

	if len(rects) > 0 {
		comCall(s.context, d3d11CtxCopyResource, uintptr(unsafe.Pointer(s.staging)), uintptr(unsafe.Pointer(tex)))
		var mapped d3d11Mapped
		if hr := comCall(s.context, d3d11CtxMap, uintptr(unsafe.Pointer(s.staging)), 0, d3d11MapRead, 0, uintptr(unsafe.Pointer(&mapped))); hr != 0 {
			return fmt.Errorf("map staging: 0x%08x", hr)
		}
		for _, r := range rects {
			copyRect(mapped, r, s.clean)
		}
		comCall(s.context, d3d11CtxUnmap, uintptr(unsafe.Pointer(s.staging)), 0)
	}

	s.firstFrame = false
	return nil
}

// dirtyRects fetches the frame's dirty rectangles (into a fixed-size
// buffer; more than that means a full-screen refresh — reseed instead).
// A zero-rect frame with accumulated content (mode change) also reports
// fullRefresh so the caller reseeds from GDI.
func (s *dxgiSource) dirtyRects(info dxgiFrameInfo) ([]dxgiRect, bool, error) {
	buf := make([]dxgiRect, 512)
	var required uint32
	hr := comCall(s.dupl, duplGetDirtyRects,
		uintptr(len(buf)), uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&required)))
	if hr == dxgiErrorMoreData {
		return nil, true, nil // more than 512 rects: reseed from GDI
	}
	if hr != 0 {
		return nil, false, fmt.Errorf("dirty rects: 0x%08x", hr)
	}
	if required == 0 {
		if info.accumulatedFrames > 0 && !s.firstFrame {
			return nil, true, nil
		}
		return nil, false, nil // pointer-only or no desktop change
	}
	return buf[:required], false, nil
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
	return nil
}

// copyRect converts one dirty rect from the mapped staging (BGRA,
// padded row pitch, undefined alpha) into the RGBA image, pinning the
// alpha opaque. Rect coordinates are clipped to the frame.
func copyRect(m d3d11Mapped, r dxgiRect, dst *image.RGBA) {
	w, h := dst.Rect.Dx(), dst.Rect.Dy()
	x0, y0 := max(int(r.left), 0), max(int(r.top), 0)
	x1, y1 := min(int(r.right), w), min(int(r.bottom), h)
	if x0 >= x1 || y0 >= y1 {
		return
	}
	src := unsafe.Slice((*byte)(m.data), int(m.rowPitch)*h)
	for y := y0; y < y1; y++ {
		srcRow := src[int(m.rowPitch)*y : int(m.rowPitch)*y+x1*4]
		dstRow := dst.Pix[dst.Stride*y : dst.Stride*y+x1*4]
		i := x0 * 4
		for ; i+8 <= x1*4; i += 8 {
			ab := binary.LittleEndian.Uint64(srcRow[i:])
			// BGRA -> RGBA: swap R and B, pin both alpha bytes to 0xFF.
			b := (ab & 0x00FF000000FF0000) >> 16
			rr := (ab & 0x000000FF000000FF) << 16
			sw := (ab &^ 0x000000FF000000FF &^ 0x00FF000000FF0000) | b | rr |
				0xFF000000FF000000
			binary.LittleEndian.PutUint64(dstRow[i:], sw)
		}
		for ; i < x1*4; i += 4 {
			dstRow[i], dstRow[i+1], dstRow[i+2] = srcRow[i+2], srcRow[i+1], srcRow[i]
			dstRow[i+3] = 0xFF
		}
	}
}
