package dataplane_test

import (
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/AMA-Link/armadra-cloud/go/internal/dataplane"
	"github.com/AMA-Link/armadra-cloud/go/internal/edge"
	"github.com/AMA-Link/armadra-cloud/go/internal/obs"
	"github.com/AMA-Link/armadra-cloud/go/internal/testutil/relayenv"
)

// BenchmarkEchoThroughput 度量端到端回显吞吐（客户端 WS ↔ Edge/netpoll ↔ Tunnel ↔ 假源回显）。
func BenchmarkEchoThroughput(b *testing.B) {
	for _, size := range []int{256, 4096, 16384, 65536} {
		b.Run(fmt.Sprintf("size=%d", size), func(b *testing.B) {
			env := relayenv.New(b, relayenv.Options{})
			plane, err := dataplane.New(dataplane.Options{
				Mode: "personal", NodeID: "relay-bench", Version: "0.0.0",
				Control:    env.Control,
				Addressing: edge.PathAddressing(),
				Log:        obs.Nop(),
			})
			if err != nil {
				b.Fatal(err)
			}
			srv := httptest.NewServer(plane)
			b.Cleanup(func() {
				srv.CloseClientConnections()
				plane.Shutdown(0)
				srv.Close()
			})
			env.StartCore(b, srv.URL, relayenv.CoreOptions{Capabilities: []string{"e2e"}})
			tok := env.RelayToken(b, nil)
			u := relayenv.WSURL(srv.URL, "/s/"+env.SourceID+"/_relay/e2e")
			d := websocket.Dialer{
				Subprotocols:     []string{"armadra-e2e.1", "armadra-relay." + tok},
				HandshakeTimeout: 5 * time.Second,
			}
			c, _, err := d.Dial(u, nil)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() { _ = c.Close() })

			payload := make([]byte, size)
			for i := range payload {
				payload[i] = byte(i)
			}
			// 预热一帧确保端到端流已建立。
			if err := c.WriteMessage(websocket.BinaryMessage, payload[:min(64, size)]); err != nil {
				b.Fatal(err)
			}
			if _, _, err := c.ReadMessage(); err != nil {
				b.Fatal(err)
			}

			// 流水线并发读写以测持续吞吐（单帧串行主要测 RTT）。
			const window = 16
			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()

			errCh := make(chan error, 1)
			go func() {
				for i := 0; i < b.N; i++ {
					if err := c.WriteMessage(websocket.BinaryMessage, payload); err != nil {
						errCh <- err
						return
					}
				}
				errCh <- nil
			}()
			gotBytes := 0
			wantBytes := b.N * size
			for gotBytes < wantBytes {
				_, msg, err := c.ReadMessage()
				if err != nil {
					b.Fatal(err)
				}
				gotBytes += len(msg)
			}
			if err := <-errCh; err != nil {
				b.Fatal(err)
			}
			_ = window
			b.StopTimer()
		})
	}
}
