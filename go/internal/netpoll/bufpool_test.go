package netpoll

import (
	"bytes"
	"io"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestWriteBufPoolTiers(t *testing.T) {
	cases := []struct {
		name     string
		need     int
		wantPool *sync.Pool
		wantCap  int
	}{
		{"zero", 0, &tinyWritePool, writeBufTiny},
		{"tiny-1", 1, &tinyWritePool, writeBufTiny},
		{"tiny-exact", writeBufTiny, &tinyWritePool, writeBufTiny},
		{"small-min", writeBufTiny + 1, &smallWritePool, writeBufSmall},
		{"small-exact", writeBufSmall, &smallWritePool, writeBufSmall},
		{"medium-min", writeBufSmall + 1, &mediumWritePool, writeBufMedium},
		{"medium-exact", writeBufMedium, &mediumWritePool, writeBufMedium},
		{"large-min", writeBufMedium + 1, &largeWritePool, writeBufLarge},
		{"large-exact", writeBufLarge, &largeWritePool, writeBufLarge},
		{"oversized-min", writeBufLarge + 1, nil, writeBufLarge + 1},
		{"oversized-128k", 128 << 10, nil, 128 << 10},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wb, buf := getWriteBuf(tc.need)
			if len(buf) != tc.need {
				t.Fatalf("len(buf) = %d, want %d", len(buf), tc.need)
			}
			if tc.wantPool == nil {
				if wb != nil {
					t.Fatalf("oversized need=%d should not be pooled, got %p", tc.need, wb)
				}
				if cap(buf) < tc.wantCap {
					t.Fatalf("cap(buf) = %d, want >= %d", cap(buf), tc.wantCap)
				}
				// Oversized unpooled fallback has wb == nil; repeated put() must be safe no-op.
				wb.put()
				wb.put()
				return
			}
			if wb == nil {
				t.Fatalf("need=%d expected pooled writeBuf, got nil", tc.need)
			}
			if wb.pool != tc.wantPool {
				t.Fatalf("need=%d got wrong pool %p, want %p", tc.need, wb.pool, tc.wantPool)
			}
			if cap(buf) != tc.wantCap {
				t.Fatalf("need=%d cap(buf) = %d, want %d", tc.need, cap(buf), tc.wantCap)
			}
			for i := range buf {
				buf[i] = byte(i ^ tc.need)
			}
			wb.put()
		})
	}
}

func TestWriteBufPoolConcurrentStress(t *testing.T) {
	sizes := []int{
		0, 1, 127, writeBufTiny,
		writeBufTiny + 1, 2048, writeBufSmall,
		writeBufSmall + 1, 8192, writeBufMedium,
		writeBufMedium + 1, 32 << 10, writeBufLarge,
		writeBufLarge + 1, 80 << 10,
	}

	const goroutines = 16
	const iters = 300

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		gid := g
		go func() {
			defer wg.Done()
			for i := 0; i < iters; i++ {
				need := sizes[(gid+i)%len(sizes)]
				wb, buf := getWriteBuf(need)
				if len(buf) != need {
					t.Errorf("gid=%d iter=%d len=%d want=%d", gid, i, len(buf), need)
					wb.put()
					return
				}
				seed := byte(gid*31 + i + 1)
				for j := range buf {
					buf[j] = seed ^ byte(j)
				}
				if i%17 == 0 {
					runtime.Gosched()
				}
				for j := range buf {
					if buf[j] != seed^byte(j) {
						t.Errorf("gid=%d iter=%d byte[%d] corrupted: got=%x want=%x", gid, i, j, buf[j], seed^byte(j))
						wb.put()
						return
					}
				}
				wb.put()
			}
		}()
	}
	wg.Wait()
}

type poolTestHandler struct {
	sent   atomic.Int64
	closes atomic.Int32
	closed chan error
}

func newPoolTestHandler() *poolTestHandler {
	return &poolTestHandler{closed: make(chan error, 2)}
}

func (h *poolTestHandler) OnRead(Conn, []byte) {}
func (h *poolTestHandler) OnSent(_ Conn, ack int) {
	h.sent.Add(int64(ack))
}
func (h *poolTestHandler) OnClose(_ Conn, err error) {
	h.closes.Add(1)
	h.closed <- err
}

// TestGConnSingleOwnershipReleaseOnConcurrentClose verifies the single-ownership
// put() contract of writeBuf across gconn's writeLoop and shutdown() when Close()
// races with queued pooled buffers spanning all 4 size tiers + oversized.
func TestGConnSingleOwnershipReleaseOnConcurrentClose(t *testing.T) {
	tiers := []int{64, writeBufTiny, writeBufSmall, writeBufMedium, writeBufLarge, writeBufLarge + 4096}

	// Background pool churn ensures any double-put/use-after-free triggers -race.
	stopChurn := make(chan struct{})
	var churnWG sync.WaitGroup
	for g := 0; g < 4; g++ {
		churnWG.Add(1)
		go func(id int) {
			defer churnWG.Done()
			sz := tiers[id%len(tiers)]
			poison := bytes.Repeat([]byte{byte(id + 0x55)}, sz)
			for {
				select {
				case <-stopChurn:
					return
				default:
				}
				wb, buf := getWriteBuf(sz)
				copy(buf, poison)
				wb.put()
				runtime.Gosched()
			}
		}(g)
	}
	defer func() {
		close(stopChurn)
		churnWG.Wait()
	}()

	for round := 0; round < 12; round++ {
		server, client := net.Pipe()
		var count atomic.Int64
		h := newPoolTestHandler()
		gc := newGConn(server, h, &count)

		var acceptedAck atomic.Int64
		hdr := []byte{0x82, 0x7e, 0x00, 0x00}
		// Queue frames across all tiers while client does not read (pipe blocks on frame 0).
		for i, sz := range tiers {
			payload := bytes.Repeat([]byte{byte(round + i + 1)}, sz-len(hdr))
			if gc.WriteParts(hdr, payload, len(payload)) {
				acceptedAck.Add(int64(len(payload)))
			}
			clear(payload)
		}

		// Concurrently close while more writers race to enqueue and client drains/closes.
		var wg sync.WaitGroup
		for w := 0; w < 3; w++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				p := bytes.Repeat([]byte{byte(id + 7)}, 500)
				for j := 0; j < 20; j++ {
					if gc.WriteParts(hdr, p, len(p)) {
						acceptedAck.Add(int64(len(p)))
					}
				}
			}(w)
		}
		if round%2 == 0 {
			go func() {
				_, _ = io.CopyN(io.Discard, client, 1024)
				_ = client.Close()
			}()
		} else {
			defer client.Close()
		}
		time.Sleep(time.Millisecond)
		gc.Close()
		gc.Close() // idempotent double close
		wg.Wait()
		_ = client.Close()

		select {
		case <-h.closed:
		case <-time.After(3 * time.Second):
			t.Fatalf("round %d: timed out waiting for OnClose", round)
		}

		if got := h.closes.Load(); got != 1 {
			t.Fatalf("round %d: OnClose called %d times, want 1", round, got)
		}
		if got, want := h.sent.Load(), acceptedAck.Load(); got != want {
			t.Fatalf("round %d: OnSent total = %d, want %d", round, got, want)
		}
		if got := count.Load(); got != 0 {
			t.Fatalf("round %d: active conn count = %d, want 0", round, got)
		}
		gc.mu.Lock()
		remOut, remAck, remCtl := len(gc.out), len(gc.acks), gc.ctlQ
		gc.mu.Unlock()
		if remOut != 0 || remAck != 0 || remCtl != 0 {
			t.Fatalf("round %d: queue not cleared on close: out=%d ack=%d ctlQ=%d", round, remOut, remAck, remCtl)
		}
	}
}
