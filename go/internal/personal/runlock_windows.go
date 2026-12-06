//go:build windows

package personal

import (
	"errors"

	"golang.org/x/sys/windows"
)

// statusStillActive 表示进程仍在运行（Windows 的 STILL_ACTIVE = 259）。
const statusStillActive = 259

func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		// ERROR_ACCESS_DENIED：进程在，只是权限不够（对应 Unix 的 EPERM）。
		return errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var code uint32
	if err := windows.GetExitCodeProcess(h, &code); err != nil {
		return false
	}
	return code == statusStillActive
}
