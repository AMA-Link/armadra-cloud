// armadra-cloud 是 SaaS 控制面的命令行：serve、migrate、keys rotate、health、version。
// 其余子命令随后续批次加入。
package main

import (
	"os"
	"runtime/debug"

	"github.com/AMA-Link/armadra-cloud/go/internal/cloud/cli"
	"github.com/AMA-Link/armadra-cloud/go/internal/cloud/config"
)

// version 由构建注入（-ldflags "-X main.version=…"）。
var version = "dev"

func main() {
	tuneGC()
	os.Exit(cli.Run(os.Args[1:], config.OSEnv{}, os.Stdout, os.Stderr, cli.Options{Version: version}))
}

// tuneGC 把 GC 触发点从「存活堆翻倍」收到「涨一半」（环境里设了 GOGC 就听环境的）。
// 与 armadra-relay 一致，突发请求后及时回收堆内存。
func tuneGC() {
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(50)
	}
}
