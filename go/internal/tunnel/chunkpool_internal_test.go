package tunnel

import (
	"bytes"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AMA-Link/armadra-cloud/go/internal/protocol"
	"github.com/AMA-Link/armadra-cloud/go/internal/protocol/gen"
)

func TestChunkBufPoolTiersAndRefcount(t *testing.T) {
	cases := []struct {
		name     string
		payload  int
		wantPool *sync.Pool
		wantCap  int
	}{
		{"1B-unpooled-tiny", 1, nil, 1 + headroom},
		{"64B-unpooled-tiny", 64, nil, 64 + headroom},
		{"65B-tiny-pool", 65, &tinyChunkPool, chunkPoolTiny},
		{"512B-tiny-exact", 512, &tinyChunkPool, chunkPoolTiny},
		{"513B-small-pool", 513, &smallChunkPool, chunkPoolSmall},
		{"4KiB-exact", 4 << 10, &smallChunkPool, chunkPoolSmall},
		{"4KiB+1", 4<<10 + 1, &mediumChunkPool, chunkPoolMedium},
		{"16KiB-exact", 16 << 10, &mediumChunkPool, chunkPoolMedium},
		{"16KiB+1", 16<<10 + 1, &largeChunkPool, chunkPoolLarge},
		{"32KiB", 32 << 10, &largeChunkPool, chunkPoolLarge},
		{"64KiB-exact", protocol.MaxDataChunk, &largeChunkPool, chunkPoolLarge},
		{"64KiB+1-unpooled", protocol.MaxDataChunk + 1, nil, protocol.MaxDataChunk + 1 + headroom},
		{"96KiB-unpooled", 96 << 10, nil, 96<<10 + headroom},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			need := headroom + tc.payload
			cb, buf := allocChunk(need)
			if len(buf) != need {
				t.Fatalf("len=%d want=%d", len(buf), need)
			}
			if tc.wantPool == nil {
				if cb != nil {
					t.Fatalf("oversized payload=%d should be unpooled, got %p", tc.payload, cb)
				}
				if cap(buf) < tc.wantCap {
					t.Fatalf("cap=%d want>=%d", cap(buf), tc.wantCap)
				}
				// nil chunkBuf retain/release must be safe no-ops.
				cb.retain()
				cb.release()
				cb.release()
				return
			}
			if cb == nil {
				t.Fatalf("payload=%d expected pooled chunkBuf", tc.payload)
			}
			if cb.pool != tc.wantPool {
				t.Fatalf("payload=%d pool=%p want=%p", tc.payload, cb.pool, tc.wantPool)
			}
			if cap(buf) != tc.wantCap {
				t.Fatalf("payload=%d cap=%d want=%d", tc.payload, cap(buf), tc.wantCap)
			}
			if got := cb.refs.Load(); got != 1 {
				t.Fatalf("initial refs=%d want=1", got)
			}
			cb.retain()
			cb.retain()
			if got := cb.refs.Load(); got != 3 {
				t.Fatalf("after 2 retains refs=%d want=3", got)
			}
			cb.release()
			if got := cb.refs.Load(); got != 2 {
				t.Fatalf("after 1 release refs=%d want=2", got)
			}
			cb.release()
			if got := cb.refs.Load(); got != 1 {
				t.Fatalf("after 2 releases refs=%d want=1", got)
			}
			cb.release() // drops to 0 and returns to pool
		})
	}
}

func TestChunkBufPoolConcurrentStress(t *testing.T) {
	payloads := []int{
		128, 4 << 10,
		8 << 10, 16 << 10,
		32 << 10, 64 << 10,
		64<<10 + 1, 80 << 10,
	}
	const goroutines = 16
	const iters = 200

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		gid := g
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				sz := payloads[(gid+i)%len(payloads)]
				cb, buf := allocChunk(headroom + sz)
				seed := byte(gid*37 + i + 1)
				for j := headroom; j < len(buf); j++ {
					buf[j] = seed ^ byte(j)
				}
				// Simulate shared ownership across pending + out + writer.
				cb.retain()
				cb.retain()
				if i%13 == 0 {
					runtime.Gosched()
				}
				for j := headroom; j < len(buf); j++ {
					if buf[j] != seed^byte(j) {
						t.Errorf("gid=%d iter=%d corrupted at %d", gid, i, j)
						cb.release()
						cb.release()
						cb.release()
						return
					}
				}
				cb.release()
				cb.release()
				cb.release()
			}
		}()
	}
	wg.Wait()
}

type nopSink struct{}

func (nopSink) Data(*Stream, []byte)            {}
func (nopSink) End(*Stream)                     {}
func (nopSink) Reset(*Stream, protocol.RstCode) {}
func (nopSink) Resume(*Stream)                  {}

type verifyingTransport struct {
	mu         sync.Mutex
	gate       chan struct{}
	gateOnData bool
	gated      atomic.Int32
	failAt     int32 // >0 means fail on N-th Send call
	calls      atomic.Int32
	corrupt    atomic.Int32
	onData     func(streamID uint32, data []byte)
}

func (vt *verifyingTransport) Send(frame []byte) error {
	n := vt.calls.Add(1)
	vt.mu.Lock()
	gate := vt.gate
	gateOnData := vt.gateOnData
	vt.mu.Unlock()
	if gate != nil && (!gateOnData || (len(frame) > 0 && frame[0] == byte(protocol.FrameData))) {
		before := bytes.Clone(frame)
		vt.gated.Add(1)
		<-gate
		vt.gated.Add(-1)
		if !bytes.Equal(frame, before) {
			vt.corrupt.Add(1)
		}
	}
	if vt.failAt > 0 && n == vt.failAt {
		return errors.New("injected send error")
	}
	// Take a snapshot, yield, and verify bytes were not mutated in-flight (catches premature pool reuse!).
	snap := bytes.Clone(frame)
	runtime.Gosched()
	if !bytes.Equal(frame, snap) {
		vt.corrupt.Add(1)
	}
	f, err := protocol.DecodeView(frame)
	if err != nil {
		vt.corrupt.Add(1)
		return nil
	}
	if f.Type == protocol.FrameData && vt.onData != nil {
		vt.onData(f.StreamID, f.Data)
	}
	return nil
}

func (vt *verifyingTransport) Close(protocol.CloseCode, string) {}
func (vt *verifyingTransport) Terminate()                       {}

func testOpenPayload() *gen.OpenPayload {
	return &gen.OpenPayload{
		Kind: "e2e", Method: "GET", Path: gen.E2EPath, Headers: [][2]string{},
		RemoteIP: "127.0.0.1", RelayNode: "n1",
	}
}

// TestChunkBufMidQueueResetAndDestroyNoRace verifies zero use-after-free and zero
// data corruption across 4 KiB, 16 KiB, 32 KiB, 64 KiB, and >64 KiB (unpooled)
// chunks when streams are aborted, peer-reset, or tunnel-closed mid-queue under -race.
func TestChunkBufMidQueueResetAndDestroyNoRace(t *testing.T) {
	chunkSizes := []int{
		4 << 10,
		16 << 10,
		32 << 10,
		64 << 10,
		64<<10 + 4096, // unpooled (> MaxDataChunk)
	}

	// Background churners aggressively allocate/overwrite/release all 3 chunk pools.
	// Use copy(buf, poison) + Gosched so race detector tracks full-slice writes cleanly
	// without starving GOMAXPROCS=2 test goroutines under -race.
	stopChurn := make(chan struct{})
	var churnWG sync.WaitGroup
	for g := 0; g < 4; g++ {
		churnWG.Add(1)
		go func(id int) {
			defer churnWG.Done()
			sz := chunkSizes[id%4] // hit small, medium, large pools
			poison := bytes.Repeat([]byte{0xfe ^ byte(id)}, headroom+sz)
			for {
				select {
				case <-stopChurn:
					return
				default:
				}
				cb, buf := allocChunk(headroom + sz)
				copy(buf, poison)
				cb.release()
				runtime.Gosched()
			}
		}(g)
	}
	defer func() {
		close(stopChurn)
		churnWG.Wait()
	}()

	t.Run("abort, peer RST, and tunnel Close while chunk spans writer + out + pending", func(t *testing.T) {
		for _, mode := range []string{"abort", "peer_rst", "tunnel_close"} {
			t.Run(mode, func(t *testing.T) {
				var tagsMu sync.Mutex
				tags := make(map[uint32]byte, len(chunkSizes))
				gate := make(chan struct{})
				var vt *verifyingTransport
				vt = &verifyingTransport{
					gate:       gate,
					gateOnData: true,
					onData: func(id uint32, data []byte) {
						tagsMu.Lock()
						tag, ok := tags[id]
						tagsMu.Unlock()
						if !ok {
							vt.corrupt.Add(1)
							return
						}
						for _, b := range data {
							if b != tag {
								vt.corrupt.Add(1)
								return
							}
						}
					},
				}
				cfg := DefaultConfig()
				cfg.Heartbeat = time.Hour
				cfg.MaxDataChunk = 1024
				cfg.StreamWindow = 2048 // holds 2 segments in out, rest in pending!
				cfg.TunnelWindow = 1 << 20

				tun := New("t1", "src", "0.2.0", vt, cfg, Hooks{})
				tun.Start()
				defer tun.Close(protocol.CloseNormal, "done")

				// Open streams across all chunk sizes, each with a unique constant byte tag.
				streams := make([]*Stream, len(chunkSizes))
				for i, sz := range chunkSizes {
					s, err := tun.OpenStream(testOpenPayload(), nopSink{}, nil)
					if err != nil {
						t.Fatal(err)
					}
					streams[i] = s
					tag := byte(0x10 + i)
					tagsMu.Lock()
					tags[s.ID()] = tag
					tagsMu.Unlock()
					s.Send(bytes.Repeat([]byte{tag}, sz))
				}

				// Wait until writer is blocked inside Send (holding an in-flight batch item).
				deadline := time.Now().Add(3 * time.Second)
				for vt.gated.Load() == 0 {
					if time.Now().After(deadline) {
						close(gate)
						t.Fatal("writer never reached Send gate")
					}
					time.Sleep(time.Millisecond)
				}

				// Destroy streams mid-queue while writer holds ref to in-flight frame!
				switch mode {
				case "abort":
					for _, s := range streams {
						s.Abort()
					}
				case "peer_rst":
					for _, s := range streams {
						tun.Receive(mustEncode(protocol.Frame{
							Type:     protocol.FrameRst,
							StreamID: s.ID(),
							Code:     protocol.RstRefused,
						}))
					}
				case "tunnel_close":
					tun.Close(protocol.CloseGoingAway, "mid-queue")
				}

				// Let background pool churn run while Send is still paused on the in-flight frame.
				time.Sleep(15 * time.Millisecond)
				close(gate)

				tun.Close(protocol.CloseNormal, "finish")
				select {
				case <-tun.Closed():
				case <-time.After(3 * time.Second):
					t.Fatal("timed out waiting for tunnel writer to exit")
				}
				if got := vt.corrupt.Load(); got != 0 {
					t.Fatalf("mode=%s detected %d data corruptions / UAF writes", mode, got)
				}
			})
		}
	})

	t.Run("write error mid-batch releases remaining pooled chunkBufs cleanly", func(t *testing.T) {
		gate := make(chan struct{})
		// Fail on the 2nd DATA frame (after 5 OPEN frames + 1st DATA frame = call 7).
		vt := &verifyingTransport{gate: gate, failAt: 7}
		cfg := DefaultConfig()
		cfg.Heartbeat = time.Hour
		cfg.StreamWindow = 1 << 20
		cfg.TunnelWindow = 1 << 22

		tun := New("t-err", "src", "0.2.0", vt, cfg, Hooks{})
		tun.Start()
		defer tun.Close(protocol.CloseNormal, "done")

		for i, sz := range chunkSizes {
			s, err := tun.OpenStream(testOpenPayload(), nopSink{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			s.Send(bytes.Repeat([]byte{byte(i + 1)}, sz))
		}
		close(gate)

		select {
		case <-tun.Closed():
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for tunnel to close on write error")
		}
		if tun.State() != StateClosed {
			t.Fatalf("state=%v want=closed", tun.State())
		}
		if got := vt.corrupt.Load(); got != 0 {
			t.Fatalf("detected %d corruptions during write error cleanup", got)
		}
	})

	t.Run("small-window multi-segment splitting preserves exact payload across all chunk tiers", func(t *testing.T) {
		var mu sync.Mutex
		gotByStream := map[uint32][]byte{}
		vt := &verifyingTransport{
			onData: func(id uint32, data []byte) {
				mu.Lock()
				gotByStream[id] = append(gotByStream[id], data...)
				mu.Unlock()
			},
		}
		cfg := DefaultConfig()
		cfg.Heartbeat = time.Hour
		cfg.MaxDataChunk = 1024
		cfg.StreamWindow = 1500
		cfg.TunnelWindow = 1 << 22

		tun := New("t-split", "src", "0.2.0", vt, cfg, Hooks{})
		tun.Start()
		defer tun.Close(protocol.CloseNormal, "done")

		wantByStream := map[uint32][]byte{}
		streams := make([]*Stream, len(chunkSizes))
		for i, sz := range chunkSizes {
			s, err := tun.OpenStream(testOpenPayload(), nopSink{}, nil)
			if err != nil {
				t.Fatal(err)
			}
			streams[i] = s
			payload := make([]byte, sz)
			for j := range payload {
				payload[j] = byte((j*29 + i*7 + j>>8) ^ 0x5c)
			}
			wantByStream[s.ID()] = payload
			s.Send(payload)
		}

		// Refill credits incrementally in odd-sized increments (< headroom*10) to exercise
		// headroom overwrite of already-sent bytes across segment boundaries.
		for _, s := range streams {
			rem := len(wantByStream[s.ID()])
			for sent := cfg.StreamWindow; sent < rem; sent += 1111 {
				tun.Receive(mustEncode(protocol.Frame{
					Type:     protocol.FrameWindow,
					StreamID: s.ID(),
					Credit:   1111,
				}))
			}
		}

		deadline := time.Now().Add(5 * time.Second)
		for {
			allDone := true
			mu.Lock()
			for id, want := range wantByStream {
				if len(gotByStream[id]) < len(want) {
					allDone = false
					break
				}
			}
			mu.Unlock()
			if allDone {
				break
			}
			if time.Now().After(deadline) {
				mu.Lock()
				for id, want := range wantByStream {
					t.Logf("stream %d: got %d / want %d bytes", id, len(gotByStream[id]), len(want))
				}
				mu.Unlock()
				t.Fatal("timed out waiting for split chunks")
			}
			time.Sleep(2 * time.Millisecond)
		}

		if got := vt.corrupt.Load(); got != 0 {
			t.Fatalf("detected %d corruptions", got)
		}
		mu.Lock()
		defer mu.Unlock()
		for id, want := range wantByStream {
			if !bytes.Equal(gotByStream[id], want) {
				t.Fatalf("stream %d payload mismatch: got %d bytes, want %d bytes", id, len(gotByStream[id]), len(want))
			}
		}
	})

	t.Run("concurrent multi-stream Send + random Abort/RST churn under -race", func(t *testing.T) {
		vt := &verifyingTransport{}
		cfg := DefaultConfig()
		cfg.Heartbeat = time.Hour
		cfg.MaxStreams = 128
		cfg.StreamWindow = 32 << 10
		cfg.TunnelWindow = 256 << 10

		tun := New("t-stress", "src", "0.2.0", vt, cfg, Hooks{})
		tun.Start()
		defer tun.Close(protocol.CloseNormal, "done")

		var wg sync.WaitGroup
		for w := 0; w < 8; w++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for iter := 0; iter < 15; iter++ {
					s, err := tun.OpenStream(testOpenPayload(), nopSink{}, nil)
					if err != nil {
						return
					}
					sz := chunkSizes[(id+iter)%len(chunkSizes)]
					s.Send(bytes.Repeat([]byte{byte(id + iter + 1)}, sz))
					if iter%3 == 0 {
						tun.Receive(mustEncode(protocol.Frame{
							Type:     protocol.FrameWindow,
							StreamID: s.ID(),
							Credit:   uint32(sz),
						}))
					}
					if (id+iter)%2 == 0 {
						s.Abort()
					} else {
						tun.Receive(mustEncode(protocol.Frame{
							Type:     protocol.FrameRst,
							StreamID: s.ID(),
							Code:     protocol.RstClientGone,
						}))
					}
				}
			}(w)
		}
		wg.Wait()
		if got := vt.corrupt.Load(); got != 0 {
			t.Fatalf("concurrent churn detected %d corruptions", got)
		}
	})
}
