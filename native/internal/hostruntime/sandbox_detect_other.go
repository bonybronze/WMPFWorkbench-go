//go:build !windows

package hostruntime

import (
	"os"
	"strings"
)

func detectExternalSandbox() string {
	for _, k := range []string{"LSBOX_SHMEM_NAME", "LSBOX_AUDIT_SHMEM", "SANDBOX_CENTER_IPC_ADDRESS"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return k
		}
	}
	return ""
}
