package netpoll_test

import (
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"

	"github.com/AMA-Link/armadra-cloud/go/internal/netpoll"
)

type benchHandler struct {
	acked atomic.Int64
	done  chan struct{}
	want  atomic.Int64
}

func (h *benchHandler) OnRead(netpoll.Conn, []byte) {}

func (h *benchHandler) OnSent(_ netpoll.Conn, ack int) {
	if h.acked.Add(int64(ack)) >= h.want.Load() {
		select {
		case h.done <- struct{}{}:
		default:
		}
	}
}

func (h *benchHandler) OnClose(netpoll.Conn, error) {}

func benchPair(b *testing.B, wrap bool, h netpoll.Handler) (netpoll.Conn, net.Conn) {
	b.Helper()
	p, err := netpoll.New(1)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(p.Close)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	defer ln.Close()
	type res struct {
		c   net.Conn
		err error
	}
	ch := make(chan res, 1)
	go func() { c, err := ln.Accept(); ch <- res{c, err} }()
	client, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = client.Close() })
	r := <-ch
	if r.err != nil {
		b.Fatal(r.err)
	}
	var nc net.Conn = r.c
	if wrap {
		nc = hide{r.c}
	}
	c, err := p.Adopt(nc, h)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(c.Close)
	return c, client
}

// BenchmarkBurstWriteFlush 度量写队列拥塞后的批量排空性能：每轮连续排队 64 帧并等对端读空。
func BenchmarkBurstWriteFlush(b *testing.B) {
	const burst = 64
	for _, size := range []int{256, 4096, 16384} {
		b.Run(fmt.Sprintf("size=%d", size), func(b *testing.B) {
			h := &benchHandler{done: make(chan struct{}, 1)}
			c, client := benchPair(b, false, h)
			// 压小对端读缓冲，让突发写进入写队列以真实触发 EPOLLOUT + flush 排空路径。
			if tc, ok := client.(*net.TCPConn); ok {
				_ = tc.SetReadBuffer(16 << 10)
			}
			frame := make([]byte, size)
			for i := range frame {
				frame[i] = byte(i)
			}
			drainReq := make(chan int, 1)
			drainDone := make(chan error, 1)
			go func() {
				buf := make([]byte, 64<<10)
				for need := range drainReq {
					rem := need
					for rem > 0 {
						n, err := client.Read(buf[:min(len(buf), rem)])
						if err != nil {
							drainDone <- err
							return
						}
						rem -= n
					}
					drainDone <- nil
				}
			}()
			b.Cleanup(func() { close(drainReq) })

			const batchBytes = burst * 1
			_ = batchBytes
			b.SetBytes(int64(burst * size))
			b.ReportAllocs()
			b.ResetTimer()
			var target int64
			for i := 0; i < b.N; i++ {
				target += int64(burst * size)
				h.want.Store(target)
				for j := 0; j < burst; j++ {
					if !c.Write(frame, size) {
						b.Fatal("Write 被拒")
					}
				}
				drainReq <- burst * size
				if err := <-drainDone; err != nil {
					b.Fatal(err)
				}
				for h.acked.Load() < target {
					<-h.done
				}
			}
			b.StopTimer()
		})
	}
}

// BenchmarkWriteStream 度量无拥塞流式写吞吐（Linux epoll 与每连接协程对照）。
func BenchmarkWriteStream(b *testing.B) {
	for _, tc := range []struct {
		name string
		wrap bool
	}{
		{"epoll", false},
		{"gconn", true},
	} {
		for _, size := range []int{256, 4096, 16384} {
			b.Run(fmt.Sprintf("%s/size=%d", tc.name, size), func(b *testing.B) {
				h := &benchHandler{done: make(chan struct{}, 1)}
				c, client := benchPair(b, tc.wrap, h)
				go func() { _, _ = io.Copy(io.Discard, client) }()
				frame := make([]byte, size)
				b.SetBytes(int64(size))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if !c.Write(frame, size) {
						b.Fatal("Write 被拒")
					}
				}
				target := int64(b.N) * int64(size)
				h.want.Store(target)
				for h.acked.Load() < target {
					<-h.done
				}
				b.StopTimer()
			})
		}
	}
}
