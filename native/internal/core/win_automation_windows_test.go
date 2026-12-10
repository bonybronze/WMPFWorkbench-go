//go:build windows

package core

import (
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

var (
	procCreateWindowExW = modUser32.NewProc("CreateWindowExW")
	procDestroyWindow   = modUser32.NewProc("DestroyWindow")
)

// newTestWindow creates a hidden top-level STATIC window that PostMessage can
// target without appearing on screen.
func newTestWindow(t *testing.T) uintptr {
	t.Helper()
	class, err := syscall.UTF16PtrFromString("STATIC")
	if err != nil {
		t.Fatalf("class name: %v", err)
	}
	const wsPopup = 0x80000000
	hwnd, _, callErr := procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(class)), 0, wsPopup, 100, 100, 120, 80, 0, 0, 0, 0)
	if hwnd == 0 {
		t.Fatalf("CreateWindowExW: %v", callErr)
	}
	t.Cleanup(func() { _, _, _ = procDestroyWindow.Call(hwnd) })
	return hwnd
}

func cursorPos(t *testing.T) winPoint {
	t.Helper()
	var p winPoint
	if ok, _, err := procGetCursorPos.Call(uintptr(unsafe.Pointer(&p))); ok == 0 {
		t.Fatalf("GetCursorPos: %v", err)
	}
	return p
}

// The default (auto) path must always post window messages, never SendInput.
func TestAutoClickUsesMessagePath(t *testing.T) {
	hwnd := newTestWindow(t)
	before := cursorPos(t)
	res, err := clickWindowPoint(uint64(hwnd), 10, 10, "auto")
	if err != nil {
		t.Fatalf("auto click: %v", err)
	}
	if res["input_mode"] != "message" {
		t.Fatalf("auto must resolve to message mode, got %+v", res["input_mode"])
	}
	if after := cursorPos(t); after != before {
		t.Fatalf("message click moved the system cursor: %v -> %v", before, after)
	}
}

// SendInput moves the real cursor, so it must stay opt-in.
func TestOSInputRejectedByDefault(t *testing.T) {
	t.Setenv("WMPF_ALLOW_OS_INPUT", "")
	hwnd := newTestWindow(t)
	before := cursorPos(t)
	_, err := clickWindowPoint(uint64(hwnd), 10, 10, "os")
	if err == nil || !strings.Contains(err.Error(), "默认禁用") {
		t.Fatalf("expected os input to be rejected by default, got %v", err)
	}
	if after := cursorPos(t); after != before {
		t.Fatalf("rejected os input moved the cursor: %v -> %v", before, after)
	}
}

// Even when explicitly enabled, OS input is refused unless the target window is
// the topmost window at that screen point (here it is hidden, so it is not).
func TestOSInputRequiresTopmostWindow(t *testing.T) {
	t.Setenv("WMPF_ALLOW_OS_INPUT", "1")
	hwnd := newTestWindow(t)
	before := cursorPos(t)
	_, err := clickWindowPoint(uint64(hwnd), 10, 10, "os")
	if err == nil || !strings.Contains(err.Error(), "最顶层") {
		t.Fatalf("expected topmost-window guard, got %v", err)
	}
	if after := cursorPos(t); after != before {
		t.Fatalf("guarded os input moved the cursor: %v -> %v", before, after)
	}
}

func TestOSInputDisabledByDefault(t *testing.T) {
	t.Setenv("WMPF_ALLOW_OS_INPUT", "")
	if osInputAllowed() {
		t.Fatal("OS-level input must be disabled unless WMPF_ALLOW_OS_INPUT=1")
	}
	t.Setenv("WMPF_ALLOW_OS_INPUT", "1")
	if !osInputAllowed() {
		t.Fatal("WMPF_ALLOW_OS_INPUT=1 should enable OS-level input")
	}
	t.Setenv("WMPF_ALLOW_OS_INPUT", "0")
	if osInputAllowed() {
		t.Fatal("any value other than 1 must keep OS-level input disabled")
	}
}
