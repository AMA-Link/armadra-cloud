//go:build unix

package personal

import "syscall"

// accessDir 数据目录可读可写（/ready 的探针）。
func accessDir(dir string) error {
	return syscall.Access(dir, 0x4|0x2)
}
