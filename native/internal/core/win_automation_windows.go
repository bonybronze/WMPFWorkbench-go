//go:build windows

package core

import (
	"errors"
	"fmt"
	"image"
	"image/color"
	"math"
	"os"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

var (
	modUser32               = syscall.NewLazyDLL("user32.dll")
	modGdi32                = syscall.NewLazyDLL("gdi32.dll")
	procGetWindowRect       = modUser32.NewProc("GetWindowRect")
	procScreenToClient      = modUser32.NewProc("ScreenToClient")
	procPrintWindow         = modUser32.NewProc("PrintWindow")
	procGetDC               = modUser32.NewProc("GetDC")
	procReleaseDC           = modUser32.NewProc("ReleaseDC")
	procIsWindow            = modUser32.NewProc("IsWindow")
	procEnumChildWindows    = modUser32.NewProc("EnumChildWindows")
	procGetClassNameW       = modUser32.NewProc("GetClassNameW")
	procPostMessageW        = modUser32.NewProc("PostMessageW")
	procGetCursorPos        = modUser32.NewProc("GetCursorPos")
	procSetCursorPos        = modUser32.NewProc("SetCursorPos")
	procGetSystemMetrics    = modUser32.NewProc("GetSystemMetrics")
	procSendInput           = modUser32.NewProc("SendInput")
	procWindowFromPoint     = modUser32.NewProc("WindowFromPoint")
	procGetAncestor         = modUser32.NewProc("GetAncestor")
	procCreateCompatibleDC  = modGdi32.NewProc("CreateCompatibleDC")
	procDeleteDC            = modGdi32.NewProc("DeleteDC")
	procSelectObject        = modGdi32.NewProc("SelectObject")
	procDeleteObject        = modGdi32.NewProc("DeleteObject")
	procCreateDIBSection    = modGdi32.NewProc("CreateDIBSection")
)

const (
	pwRenderFullContent = 2
	wmMouseMove         = 0x0200
	wmLButtonDown       = 0x0201
	wmLButtonUp         = 0x0202
	mkLButton           = 0x0001
	inputMouse          = 0
	mouseEventfMove     = 0x0001
	mouseEventfLeftDown = 0x0002
	mouseEventfLeftUp   = 0x0004
	mouseEventfAbsolute = 0x8000
	mouseEventfVirtDesk = 0x4000
	smXVirtualScreen    = 76
	smYVirtualScreen    = 77
	smCXVirtualScreen   = 78
	smCYVirtualScreen   = 79
)

type winRect struct {
	Left, Top, Right, Bottom int32
}

type winPoint struct {
	X, Y int32
}

type bitmapInfoHeader struct {
	BiSize          uint32
	BiWidth         int32
	BiHeight        int32
	BiPlanes        uint16
	BiBitCount      uint16
	BiCompression   uint32
	BiSizeImage     uint32
	BiXPelsPerMeter int32
	BiYPelsPerMeter int32
	BiClrUsed       uint32
	BiClrImportant  uint32
}

type bitmapInfo struct {
	BmiHeader bitmapInfoHeader
	BmiColors [1]uint32
}

type mouseInput struct {
	Type    uint32
	_       uint32
	DX      int32
	DY      int32
	Data    uint32
	Flags   uint32
	Time    uint32
	_       uint32
	Extra   uintptr
}

func getWindowRect(hwnd uintptr) (winRect, error) {
	if hwnd == 0 {
		return winRect{}, errors.New("window hwnd is 0")
	}
	r0, _, _ := procIsWindow.Call(hwnd)
	if r0 == 0 {
		return winRect{}, fmt.Errorf("window hwnd 0x%x is not valid", hwnd)
	}
	var r winRect
	ok, _, err := procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&r)))
	if ok == 0 {
		return winRect{}, fmt.Errorf("GetWindowRect failed: %v", err)
	}
	return r, nil
}

// captureWindowRGBA captures the full native Win32 window (including flue.dll
// titlebar, native dialogs, native TabBar, WebView, Canvas, and Skyline) via
// PrintWindow(PW_RENDERFULLCONTENT). Works on both visible and hidden/cloaked windows.
func captureWindowRGBA(hwndVal uint64) (*image.RGBA, int, int, error) {
	hwnd := uintptr(hwndVal)
	rect, err := getWindowRect(hwnd)
	if err != nil {
		return nil, 0, 0, err
	}
	w := int(rect.Right - rect.Left)
	h := int(rect.Bottom - rect.Top)
	if w <= 0 || h <= 0 || w > 8192 || h > 8192 {
		return nil, 0, 0, fmt.Errorf("invalid window dimensions: %dx%d", w, h)
	}

	screenDC, _, _ := procGetDC.Call(0)
	if screenDC == 0 {
		return nil, 0, 0, errors.New("GetDC(0) failed")
	}
	defer procReleaseDC.Call(0, screenDC)

	memDC, _, _ := procCreateCompatibleDC.Call(screenDC)
	if memDC == 0 {
		return nil, 0, 0, errors.New("CreateCompatibleDC failed")
	}
	defer procDeleteDC.Call(memDC)

	bi := bitmapInfo{
		BmiHeader: bitmapInfoHeader{
			BiSize:        uint32(unsafe.Sizeof(bitmapInfoHeader{})),
			BiWidth:       int32(w),
			BiHeight:      -int32(h), // top-down DIB
			BiPlanes:      1,
			BiBitCount:    32,
			BiCompression: 0, // BI_RGB
		},
	}
	var bits unsafe.Pointer
	hBmp, _, err := procCreateDIBSection.Call(memDC, uintptr(unsafe.Pointer(&bi)), 0, uintptr(unsafe.Pointer(&bits)), 0, 0)
	if hBmp == 0 || bits == nil {
		return nil, 0, 0, fmt.Errorf("CreateDIBSection failed: %v", err)
	}
	defer procDeleteObject.Call(hBmp)

	oldObj, _, _ := procSelectObject.Call(memDC, hBmp)
	defer procSelectObject.Call(memDC, oldObj)

	ok, _, _ := procPrintWindow.Call(hwnd, memDC, pwRenderFullContent)
	if ok == 0 {
		ok, _, _ = procPrintWindow.Call(hwnd, memDC, 0)
		if ok == 0 {
			return nil, 0, 0, errors.New("PrintWindow failed")
		}
	}

	img := image.NewRGBA(image.Rect(0, 0, w, h))
	byteLen := w * h * 4
	src := unsafe.Slice((*byte)(bits), byteLen)
	dst := img.Pix
	// Convert BGRA -> RGBA (force alpha=255 so opaque window pixels encode cleanly).
	for i := 0; i < byteLen; i += 4 {
		dst[i+0] = src[i+2] // R
		dst[i+1] = src[i+1] // G
		dst[i+2] = src[i+0] // B
		dst[i+3] = 255      // A
	}
	return img, w, h, nil
}

type childCandidate struct {
	hwnd  uintptr
	class string
	rect  winRect
}

func resolveChildWindowAtScreenPoint(parent uintptr, sx, sy int32) (uintptr, string, winPoint) {
	candidates := []childCandidate{}
	cb := syscall.NewCallback(func(ch uintptr, _ uintptr) uintptr {
		var r winRect
		if ok, _, _ := procGetWindowRect.Call(ch, uintptr(unsafe.Pointer(&r))); ok != 0 {
			if sx >= r.Left && sx < r.Right && sy >= r.Top && sy < r.Bottom {
				var buf [128]uint16
				n, _, _ := procGetClassNameW.Call(ch, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
				cls := syscall.UTF16ToString(buf[:n])
				candidates = append(candidates, childCandidate{hwnd: ch, class: cls, rect: r})
			}
		}
		return 1
	})
	_, _, _ = procEnumChildWindows.Call(parent, cb, 0)

	target := parent
	targetClass := "top_level"
	// Prefer Chrome_RenderWidgetHostHWND over Intermediate D3D Window (D3D window does not process mouse input).
	for _, c := range candidates {
		if strings.EqualFold(c.class, "Chrome_RenderWidgetHostHWND") {
			target = c.hwnd
			targetClass = c.class
			break
		}
	}
	if target == parent {
		for _, c := range candidates {
			if !strings.Contains(strings.ToLower(c.class), "d3d") {
				target = c.hwnd
				targetClass = c.class
				break
			}
		}
	}
	pt := winPoint{X: sx, Y: sy}
	_, _, _ = procScreenToClient.Call(target, uintptr(unsafe.Pointer(&pt)))
	return target, targetClass, pt
}

func packLParam(x, y int32) uintptr {
	return uintptr(uint32(uint16(int16(y)))<<16 | uint32(uint16(int16(x))))
}

// osInputAllowed reports whether SendInput-based clicks are enabled. They move
// the real system cursor and briefly take over the user's mouse, so they are
// off by default. MCP callers should use message (PostMessage) or cdp, neither
// of which touches the cursor.
func osInputAllowed() bool {
	return os.Getenv("WMPF_ALLOW_OS_INPUT") == "1"
}

// windowAtPointIs reports whether hwnd (or its root window) owns the topmost
// window at the given screen point. OS input is refused when the applet is
// covered or inactive so a click cannot land on another application.
func windowAtPointIs(hwnd uintptr, sx, sy int32) bool {
	packed := uintptr(uint32(sx)) | uintptr(uint32(sy))<<32
	hit, _, _ := procWindowFromPoint.Call(packed)
	if hit == 0 {
		return false
	}
	const gaRoot = 2
	hitRoot, _, _ := procGetAncestor.Call(hit, gaRoot)
	targetRoot, _, _ := procGetAncestor.Call(hwnd, gaRoot)
	if hitRoot == 0 || targetRoot == 0 {
		return false
	}
	return hitRoot == targetRoot
}

func sendOSMouseClick(sx, sy int32) error {
	vx, _, _ := procGetSystemMetrics.Call(smXVirtualScreen)
	vy, _, _ := procGetSystemMetrics.Call(smYVirtualScreen)
	vw, _, _ := procGetSystemMetrics.Call(smCXVirtualScreen)
	vh, _, _ := procGetSystemMetrics.Call(smCYVirtualScreen)
	if vw <= 1 || vh <= 1 {
		return errors.New("invalid virtual screen metrics")
	}
	var saved winPoint
	_, _, _ = procGetCursorPos.Call(uintptr(unsafe.Pointer(&saved)))
	nx := int32(math.Round(float64(sx-int32(vx)) * 65535.0 / float64(int32(vw)-1)))
	ny := int32(math.Round(float64(sy-int32(vy)) * 65535.0 / float64(int32(vh)-1)))

	inputs := []mouseInput{
		{Type: inputMouse, DX: nx, DY: ny, Flags: mouseEventfMove | mouseEventfAbsolute | mouseEventfVirtDesk},
		{Type: inputMouse, DX: nx, DY: ny, Flags: mouseEventfLeftDown | mouseEventfAbsolute | mouseEventfVirtDesk},
		{Type: inputMouse, DX: nx, DY: ny, Flags: mouseEventfLeftUp | mouseEventfAbsolute | mouseEventfVirtDesk},
	}
	sent, _, err := procSendInput.Call(uintptr(len(inputs)), uintptr(unsafe.Pointer(&inputs[0])), unsafe.Sizeof(inputs[0]))
	_, _, _ = procSetCursorPos.Call(uintptr(saved.X), uintptr(saved.Y))
	if sent == 0 {
		return fmt.Errorf("SendInput failed: %v", err)
	}
	return nil
}

// clickWindowPoint dispatches a real click at window-relative (x, y) matching
// the exact coordinate space of captureWindowRGBA (full native HWND).
func clickWindowPoint(hwndVal uint64, x, y int, mode string) (map[string]any, error) {
	hwnd := uintptr(hwndVal)
	rect, err := getWindowRect(hwnd)
	if err != nil {
		return nil, err
	}
	w := int(rect.Right - rect.Left)
	h := int(rect.Bottom - rect.Top)
	if x < 0 || y < 0 || x >= w || y >= h {
		return nil, fmt.Errorf("坐标 (%d,%d) 超出窗口范围 (%dx%d)", x, y, w, h)
	}
	sx := rect.Left + int32(x)
	sy := rect.Top + int32(y)

	// Only the explicit "os" mode may touch the system cursor. auto/message
	// always go through PostMessageW below, which never moves the cursor or
	// activates the window.
	if mode == "os" {
		if !osInputAllowed() {
			return nil, errors.New("input_mode=os 会移动并抢占物理鼠标，默认禁用；请改用 message（PostMessage 后台点击，不抢鼠标、不抢焦点）或 cdp。确需硬件级输入时设置环境变量 WMPF_ALLOW_OS_INPUT=1")
		}
		if !windowAtPointIs(hwnd, sx, sy) {
			return nil, errors.New("目标窗口当前不在该屏幕坐标的最顶层（被遮挡或未激活），已拒绝 os 输入以免误点其他窗口")
		}
		if err := sendOSMouseClick(sx, sy); err != nil {
			return nil, err
		}
		return map[string]any{
			"ok": true, "input_mode": "os", "hwnd": hwndVal,
			"window_point": map[string]any{"x": x, "y": y},
			"screen_point": map[string]any{"x": sx, "y": sy},
			"window_size":  map[string]any{"w": w, "h": h},
		}, nil
	}

	target, targetClass, pt := resolveChildWindowAtScreenPoint(hwnd, sx, sy)
	lp := packLParam(pt.X, pt.Y)
	_, _, _ = procPostMessageW.Call(target, wmMouseMove, 0, lp)
	time.Sleep(15 * time.Millisecond)
	_, _, _ = procPostMessageW.Call(target, wmLButtonDown, mkLButton, lp)
	time.Sleep(40 * time.Millisecond)
	_, _, _ = procPostMessageW.Call(target, wmLButtonUp, 0, lp)

	return map[string]any{
		"ok":           true,
		"input_mode":   "message",
		"hwnd":         hwndVal,
		"target_hwnd":  uint64(target),
		"target_class": targetClass,
		"window_point": map[string]any{"x": x, "y": y},
		"client_point": map[string]any{"x": pt.X, "y": pt.Y},
		"window_size":  map[string]any{"w": w, "h": h},
	}, nil
}

// swipeWindowPoints dispatches a smooth drag from (x1,y1) to (x2,y2) in full
// window coordinates via background PostMessageW (works on hidden windows too).
func swipeWindowPoints(hwndVal uint64, x1, y1, x2, y2, durationMS int) (map[string]any, error) {
	hwnd := uintptr(hwndVal)
	rect, err := getWindowRect(hwnd)
	if err != nil {
		return nil, err
	}
	sx1, sy1 := rect.Left+int32(x1), rect.Top+int32(y1)
	sx2, sy2 := rect.Left+int32(x2), rect.Top+int32(y2)
	target, targetClass, pt1 := resolveChildWindowAtScreenPoint(hwnd, sx1, sy1)
	pt2 := winPoint{X: sx2, Y: sy2}
	_, _, _ = procScreenToClient.Call(target, uintptr(unsafe.Pointer(&pt2)))

	if durationMS < 80 {
		durationMS = 240
	}
	steps := durationMS / 20
	if steps < 4 {
		steps = 4
	}
	if steps > 40 {
		steps = 40
	}
	stepDelay := time.Duration(durationMS/steps) * time.Millisecond

	lp1 := packLParam(pt1.X, pt1.Y)
	_, _, _ = procPostMessageW.Call(target, wmMouseMove, 0, lp1)
	_, _, _ = procPostMessageW.Call(target, wmLButtonDown, mkLButton, lp1)
	for i := 1; i <= steps; i++ {
		t := float64(i) / float64(steps)
		cx := int32(math.Round(float64(pt1.X) + float64(pt2.X-pt1.X)*t))
		cy := int32(math.Round(float64(pt1.Y) + float64(pt2.Y-pt1.Y)*t))
		_, _, _ = procPostMessageW.Call(target, wmMouseMove, mkLButton, packLParam(cx, cy))
		time.Sleep(stepDelay)
	}
	_, _, _ = procPostMessageW.Call(target, wmLButtonUp, 0, packLParam(pt2.X, pt2.Y))
	return map[string]any{
		"ok":           true,
		"input_mode":   "message",
		"hwnd":         hwndVal,
		"target_class": targetClass,
		"from":         map[string]any{"x": x1, "y": y1},
		"to":           map[string]any{"x": x2, "y": y2},
		"duration_ms":  durationMS,
	}, nil
}

func getWindowDimensions(hwndVal uint64) (int, int, error) {
	rect, err := getWindowRect(uintptr(hwndVal))
	if err != nil {
		return 0, 0, err
	}
	return int(rect.Right - rect.Left), int(rect.Bottom - rect.Top), nil
}

func drawAnnotationBox(img *image.RGBA, x, y, w, h int, c color.RGBA) {
	b := img.Bounds()
	drawH := func(yy, x1, x2 int) {
		if yy < b.Min.Y || yy >= b.Max.Y {
			return
		}
		for xx := x1; xx <= x2; xx++ {
			if xx >= b.Min.X && xx < b.Max.X {
				img.SetRGBA(xx, yy, c)
			}
		}
	}
	drawV := func(xx, y1, y2 int) {
		if xx < b.Min.X || xx >= b.Max.X {
			return
		}
		for yy := y1; yy <= y2; yy++ {
			if yy >= b.Min.Y && yy < b.Max.Y {
				img.SetRGBA(xx, yy, c)
			}
		}
	}
	for t := 0; t < 2; t++ {
		drawH(y+t, x, x+w)
		drawH(y+h-t, x, x+w)
		drawV(x+t, y, y+h)
		drawV(x+w-t, y, y+h)
	}
}
