//go:build unix

package personal

import (
	"errors"
	"syscall"
)

func pidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	// EPERM：进程在，只是不归我们管。
	return err == nil || errors.Is(err, syscall.EPERM)
}
