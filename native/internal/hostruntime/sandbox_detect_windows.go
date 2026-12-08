//go:build windows

package hostruntime

import (
	"os"
	"strings"
	"syscall"
	"unsafe"
)

var (
	kernel32Sandbox     = syscall.NewLazyDLL("kernel32.dll")
	procGetModuleHandle = kernel32Sandbox.NewProc("GetModuleHandleW")
)

// detectExternalSandbox returns a concise tag when the current process is
// running inside an injected host sandbox (such as CodeBuddy LiteSandbox
// tsbx.dll) that blocks Frida/JobObject child spawning with ERROR_ACCESS_DENIED.
func detectExternalSandbox() string {
	if ptr, err := syscall.UTF16PtrFromString("tsbx.dll"); err == nil {
		if h, _, _ := procGetModuleHandle.Call(uintptr(unsafe.Pointer(ptr))); h != 0 {
			return "tsbx.dll/LiteSandbox"
		}
	}
	for _, k := range []string{"LSBOX_SHMEM_NAME", "LSBOX_AUDIT_SHMEM", "SANDBOX_CENTER_IPC_ADDRESS"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return k
		}
	}
	return ""
}
