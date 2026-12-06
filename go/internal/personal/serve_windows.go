//go:build windows

package personal

import "os"

// accessDir 数据目录可读可写（/ready 的探针）。
func accessDir(dir string) error {
	f, err := os.CreateTemp(dir, ".armadra-probe-*")
	if err != nil {
		return err
	}
	name := f.Name()
	_ = f.Close()
	return os.Remove(name)
}
