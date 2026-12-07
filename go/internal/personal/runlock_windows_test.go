//go:build windows

package personal

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWindowsPidAliveAndAccessDir(t *testing.T) {
	if !pidAlive(os.Getpid()) {
		t.Fatal("本进程应判为存活")
	}
	if pidAlive(0) || pidAlive(-1) {
		t.Fatal("非正进程号不应判为存活")
	}
	dir := t.TempDir()
	if err := accessDir(dir); err != nil {
		t.Fatalf("可写目录探针失败：%v", err)
	}
	if err := accessDir(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("不存在的目录探针应报错")
	}
}
