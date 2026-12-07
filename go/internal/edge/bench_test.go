package edge

import (
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AMA-Link/armadra-cloud/go/internal/netpoll"
	"github.com/AMA-Link/armadra-cloud/go/internal/obs"
	"github.com/AMA-Link/armadra-cloud/go/internal/protocol"
	"github.com/AMA-Link/armadra-cloud/go/internal/protocol/gen"
	"github.com/AMA-Link/armadra-cloud/go/internal/testutil/relayenv"
	"github.com/AMA-Link/armadra-cloud/go/internal/tunnel"
)

type hideTCP struct{ net.Conn }

type discardTransport struct{}

func (discardTransport) Send([]byte) error                { return nil }
func (discardTransport) Close(protocol.CloseCode, string) {}
func (discardTransport) Terminate()                       {}

type benchWaitHandler struct {
	netpoll.Handler
	acked atomic.Int64
	want  atomic.Int64
	done  chan struct{}
}

func (h *benchWaitHandler) OnSent(c netpoll.Conn, ack int) {
	h.Handler.OnSent(c, ack)
	if h.acked.Add(int64(ack)) >= h.want.Load() {
		select {
		case h.done <- struct{}{}:
		default:
		}
	}
}

// BenchmarkEdgeDownstream 度量 edgeConn.Data 下行热路径（编帧 + netpoll 写出 + 信用归还）。
func BenchmarkEdgeDownstream(b *testing.B) {
	for _, mode := range []struct {
		name string
		wrap bool
	}{
		{"epoll", false},
		{"gconn", true},
	} {
		for _, size := range []int{256, 4096, 16384, 65536} {
			b.Run(fmt.Sprintf("%s/size=%d", mode.name, size), func(b *testing.B) {
				env := relayenv.New(b, relayenv.Options{})
				cfg := tunnel.DefaultConfig()
				cfg.Heartbeat = time.Hour
				cfg.StreamWindow = 1 << 30
				cfg.TunnelWindow = 1 << 30
				tun := tunnel.New("tb", env.SourceID, "0.2.0", discardTransport{}, cfg, tunnel.Hooks{})
				tun.Start()
				b.Cleanup(func() { tun.Close(protocol.CloseNormal, "done") })

				poller, err := netpoll.New(1)
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(poller.Close)

				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					b.Fatal(err)
				}
				defer ln.Close()
				accCh := make(chan net.Conn, 1)
				go func() {
					c, err := ln.Accept()
					if err == nil {
						accCh <- c
					}
				}()
				client, err := net.Dial("tcp", ln.Addr().String())
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() { _ = client.Close() })
				go func() { _, _ = io.Copy(io.Discard, client) }()
				srvConn := <-accCh
				if mode.wrap {
					srvConn = hideTCP{srvConn}
				}

				e := &Edge{
					o:      Options{Log: obs.Nop(), WSPing: time.Hour, WSIdle: time.Hour},
					policy: NewPolicy(PolicyOptions{Control: env.Control}),
					wheel:  newWheel(),
				}
				b.Cleanup(e.policy.Close)
				ec := &edgeConn{e: e, sourceID: env.SourceID, subject: "acct", started: time.Now()}
				ec.lastSeen.Store(time.Now().UnixMilli())
				wh := &benchWaitHandler{Handler: ec, done: make(chan struct{}, 1)}
				nc, err := poller.Adopt(srvConn, wh)
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(nc.Close)
				ec.bind(nc)
				s, err := tun.OpenStream(&gen.OpenPayload{
					Kind: "e2e", Method: "GET", Path: gen.E2EPath,
					Headers: [][2]string{}, RemoteIP: "1.1.1.1", RelayNode: "n",
				}, ec, nil)
				if err != nil {
					b.Fatal(err)
				}
				ec.attach(s)

				payload := make([]byte, size)
				for i := range payload {
					payload[i] = byte(i)
				}
				b.SetBytes(int64(size))
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					ec.Data(s, payload)
				}
				target := int64(b.N) * int64(size)
				wh.want.Store(target)
				for wh.acked.Load() < target {
					<-wh.done
				}
				b.StopTimer()
			})
		}
	}
}
