//go:build windows

package core

import "testing"

// SendInput moves the real system cursor, so it must stay opt-in. The default
// MCP paths (message / cdp) never touch the cursor.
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
