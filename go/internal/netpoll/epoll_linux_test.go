//go:build linux

package netpoll

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestDrainWritevBatchingAndPartialAdvance(t *testing.T) {
	t.Run("多帧合并为单次 writev 并按部分写入精确推进切片与 ack", func(t *testing.T) {
		c := &econn{
			out: []outItem{
				{buf: []byte("hello")},  // 5 字节, ack=10
				{buf: []byte("-world")}, // 6 字节, ack=20
				{buf: []byte("!")},      // 1 字节, ack=0 (控制帧)
				{buf: []byte("12345")},  // 5 字节, ack=30
			},
			ack:    []int{10, 20, 0, 30},
			outOff: 2, // "llo" 剩余 3 字节
			ctlQ:   1, // "!" 是 1 字节控制帧
		}
		var written bytes.Buffer
		calls := 0
		step := 0
		writevMock := func(_ int, iovs [][]byte) (int, error) {
			calls++
			var flat []byte
			for _, v := range iovs {
				flat = append(flat, v...)
			}
			step++
			switch step {
			case 1:
				// 写入 5 字节：跨过第 0 片剩余 3 字节("llo") + 第 1 片前 2 字节("-w")。
				written.Write(flat[:5])
				return 5, nil
			case 2:
				// 再写 5 字节：完成第 1 片剩余 4 字节("orld") + 第 2 片 1 字节("!")，停在第 3 片开头。
				written.Write(flat[:5])
				return 5, nil
			default:
				t.Fatalf("意外的第 %d 次 writev 调用", step)
				return 0, nil
			}
		}
		write1Mock := func(_ int, b []byte) (int, error) {
			written.Write(b)
			return len(b), nil
		}

		// 第一轮 drain：短写 5 字节后停止，只应 ack 第 0 片(10)。
		acked, broken := c.drainLocked(write1Mock, writevMock)
		if broken || acked != 10 {
			t.Fatalf("第 1 轮：acked=%d broken=%v", acked, broken)
		}
		if len(c.out) != 3 || c.outOff != 2 || c.ctlQ != 1 {
			t.Fatalf("第 1 轮队列状态不对：len=%d off=%d ctlQ=%d", len(c.out), c.outOff, c.ctlQ)
		}

		// 第二轮 drain：短写 5 字节，完成第 1 片(ack=20) 与第 2 片控制帧(ack=0, ctlQ 归零)，剩第 3 片。
		acked, broken = c.drainLocked(write1Mock, writevMock)
		if broken || acked != 20 {
			t.Fatalf("第 2 轮：acked=%d broken=%v", acked, broken)
		}
		if len(c.out) != 1 || c.outOff != 0 || c.ctlQ != 0 {
			t.Fatalf("第 2 轮队列状态不对：len=%d off=%d ctlQ=%d", len(c.out), c.outOff, c.ctlQ)
		}

		// 第三轮 drain：只剩 1 片，走 write1 直接写完。
		acked, broken = c.drainLocked(write1Mock, writevMock)
		if broken || acked != 30 {
			t.Fatalf("第 3 轮：acked=%d broken=%v", acked, broken)
		}
		if len(c.out) != 0 || c.out != nil || c.ack != nil {
			t.Fatalf("队列应清空：len=%d", len(c.out))
		}
		if calls != 2 {
			t.Fatalf("writev 调用次数应为 2，实际 %d", calls)
		}
		if got := written.String(); got != "llo-world!12345" {
			t.Fatalf("写出内容不对：%q", got)
		}
	})

	t.Run("超过 maxWritev 时自动分批连续排空且系统调用远少于帧数", func(t *testing.T) {
		const totalFrames = maxWritev*2 + 10
		c := &econn{}
		var want bytes.Buffer
		for i := 0; i < totalFrames; i++ {
			b := []byte{byte(i), byte(i >> 8), 'x', 'y'}
			c.out = append(c.out, outItem{buf: b})
			c.ack = append(c.ack, 1)
			want.Write(b)
		}
		var got bytes.Buffer
		writevCalls := 0
		writevMock := func(_ int, iovs [][]byte) (int, error) {
			writevCalls++
			if len(iovs) > maxWritev {
				t.Fatalf("单次 writev 切片数 %d 超过上限 %d", len(iovs), maxWritev)
			}
			n := 0
			for _, v := range iovs {
				got.Write(v)
				n += len(v)
			}
			return n, nil
		}
		acked, broken := c.drainLocked(func(_ int, _ []byte) (int, error) {
			t.Fatal("不应走单帧 write1")
			return 0, nil
		}, writevMock)
		if broken || acked != totalFrames || len(c.out) != 0 {
			t.Fatalf("acked=%d broken=%v rem=%d", acked, broken, len(c.out))
		}
		if writevCalls != 3 {
			t.Fatalf("应恰好 3 次 writev（64+64+10），实际 %d", writevCalls)
		}
		if !bytes.Equal(got.Bytes(), want.Bytes()) {
			t.Fatal("批量写出字节不一致")
		}
	})

	t.Run("EAGAIN 停止排空不报错；EINTR 自动重试；EPIPE 标坏", func(t *testing.T) {
		c := &econn{
			out: []outItem{{buf: []byte("aa")}, {buf: []byte("bb")}},
			ack: []int{2, 2},
		}
		eintrSeen := false
		acked, broken := c.drainLocked(nil, func(_ int, _ [][]byte) (int, error) {
			if !eintrSeen {
				eintrSeen = true
				return -1, syscall.EINTR
			}
			return -1, syscall.EAGAIN
		})
		if broken || acked != 0 || len(c.out) != 2 || !eintrSeen {
			t.Fatalf("EINTR+EAGAIN 结果不对：acked=%d broken=%v rem=%d eintr=%v", acked, broken, len(c.out), eintrSeen)
		}

		// EPIPE 应标 broken。
		acked, broken = c.drainLocked(nil, func(_ int, _ [][]byte) (int, error) {
			return -1, syscall.EPIPE
		})
		if !broken || acked != 0 {
			t.Fatalf("EPIPE 应标 broken：acked=%d broken=%v", acked, broken)
		}
	})
}

func TestQueuePartsLockedSplitAndReuse(t *testing.T) {
	hdr := []byte{0x82, 0x06}
	payload := []byte("abcdef")

	t.Run("部分写入切在帧头内部：未写尾部拷入池化缓冲，外部修改不影响队列", func(t *testing.T) {
		l, err := newLoop()
		if err != nil {
			t.Fatal(err)
		}
		defer l.stop()
		c := &econn{fd: -1, l: l}
		hCopy := bytes.Clone(hdr)
		pCopy := bytes.Clone(payload)
		sent, broken, overflow := c.queuePartsLocked(hCopy, pCopy, len(pCopy),
			func(_ int, b []byte) (int, error) {
				if !bytes.Equal(b, append(bytes.Clone(hdr), payload...)) {
					t.Fatalf("合并内容不对：%x", b)
				}
				return 1, nil // 只写了 hdr[0]
			},
			func(_ int, _ [][]byte) (int, error) {
				t.Fatal("小帧应走栈合并 write1")
				return 0, nil
			},
		)
		if sent || broken || overflow {
			t.Fatalf("状态不对：sent=%v broken=%v overflow=%v", sent, broken, overflow)
		}
		// 立即破坏调用方切片，验证队列内容独立。
		clear(hCopy)
		clear(pCopy)
		wantTail := append([]byte{0x06}, payload...)
		if len(c.out) != 1 || !bytes.Equal(c.out[0].buf, wantTail) || c.out[0].pb == nil {
			t.Fatalf("队列尾部不对：got=%x want=%x pb=%v", c.out[0].buf, wantTail, c.out[0].pb)
		}
		c.out[0].pb.put()
	})

	t.Run("大帧走 writev 直写，部分写入切在载荷内部", func(t *testing.T) {
		l, err := newLoop()
		if err != nil {
			t.Fatal(err)
		}
		defer l.stop()
		c := &econn{fd: -1, l: l}
		big := bytes.Repeat([]byte{0x5a}, 2048)
		h := []byte{0x82, 126, 0x08, 0x00}
		writevUsed := false
		sent, broken, overflow := c.queuePartsLocked(h, big, len(big),
			func(_ int, _ []byte) (int, error) {
				t.Fatal("大帧应走 writev")
				return 0, nil
			},
			func(_ int, iovs [][]byte) (int, error) {
				writevUsed = true
				if len(iovs) != 2 || len(iovs[0]) != 4 || len(iovs[1]) != 2048 {
					t.Fatalf("iovs 不对：%d", len(iovs))
				}
				return 100, nil // 写了 4 字节头 + 96 字节载荷
			},
		)
		if !writevUsed || sent || broken || overflow {
			t.Fatalf("状态不对：writev=%v sent=%v broken=%v overflow=%v", writevUsed, sent, broken, overflow)
		}
		clear(big)
		if len(c.out) != 1 || len(c.out[0].buf) != 2048-96 || c.out[0].buf[0] != 0x5a {
			t.Fatalf("队列尾部不对：len=%d", len(c.out[0].buf))
		}
		c.out[0].pb.put()
	})
}

// TestWritePartsCongestionTCP 端到端验证拥塞下 WriteParts 复用调用方切片不会串数据。
func TestWritePartsCongestionTCP(t *testing.T) {
	p, err := New(1)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	// 必须在 TCP 握手前配置收发缓冲（>= 64 KiB，避免握手后缩窗到 4 KiB 在 loopback MTU=64 KiB 下触发丢包停滞）。
	setBufs := func(_, _ string, rc syscall.RawConn) error {
		var setErr error
		_ = rc.Control(func(fd uintptr) {
			if err := unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF, 64<<10); err != nil {
				setErr = err
				return
			}
			setErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, 64<<10)
		})
		return setErr
	}
	lc := net.ListenConfig{Control: setBufs}
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accCh := make(chan net.Conn, 1)
	go func() { c, _ := ln.Accept(); accCh <- c }()
	d := net.Dialer{Control: setBufs}
	client, err := d.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	srv := <-accCh

	const rounds = 512
	const payloadSize = 4096
	const wantAck = int64(rounds * payloadSize)

	done := make(chan int64, 1)
	var acked atomic.Int64
	h := &funcHandler{
		onSent: func(_ Conn, a int) {
			if total := acked.Add(int64(a)); total == wantAck {
				done <- total
			}
		},
	}
	c, err := p.Adopt(srv, h)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// 反复复用同一个 hdr 与 payload 切片，立即覆盖内容。
	hdr := make([]byte, 4)
	payload := make([]byte, payloadSize)
	var want bytes.Buffer
	for i := 0; i < rounds; i++ {
		hdr[0], hdr[1], hdr[2], hdr[3] = 0x82, 126, 0x10, byte(i)
		for j := range payload {
			payload[j] = byte(i + j)
		}
		want.Write(hdr)
		want.Write(payload)
		if !c.WriteParts(hdr, payload, len(payload)) {
			t.Fatal("WriteParts 被拒")
		}
		// 立即破坏借用缓冲，验证不会污染排队中的数据。
		clear(hdr)
		clear(payload)
	}
	if acked.Load() >= wantAck {
		t.Fatalf("对端未读时应触发内核写缓冲拥塞排队，实际已全部 ack：%d", acked.Load())
	}

	got := make([]byte, want.Len())
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(client, got); err != nil {
		t.Fatalf("读回失败：%v", err)
	}
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatal("拥塞 WriteParts 写出的数据与预期不一致")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("未收齐 ack：%d", acked.Load())
	}
}

type funcHandler struct {
	onSent  func(Conn, int)
	onClose func(Conn, error)
}

func (f *funcHandler) OnRead(Conn, []byte) {}
func (f *funcHandler) OnSent(c Conn, a int) {
	if f.onSent != nil {
		f.onSent(c, a)
	}
}
func (f *funcHandler) OnClose(c Conn, err error) {
	if f.onClose != nil {
		f.onClose(c, err)
	}
}

func TestDrainLockedMultiBatchMixedCtlDataAndEAGAIN(t *testing.T) {
	const totalFrames = maxWritev*2 + 22 // 150 frames (> 2 writev batches)
	c := &econn{l: &loop{}}

	var want bytes.Buffer
	wantAckTotal := 0
	wantCtlTotal := 0
	frameSizes := make([]int, 0, totalFrames)
	frameAcks := make([]int, 0, totalFrames)

	poolTiers := []int{64, writeBufTiny, 1024, writeBufSmall, 8192, writeBufMedium, 20 << 10}
	for i := 0; i < totalFrames; i++ {
		var sz int
		var ack int
		switch {
		case i == 40:
			// Zero-length frame edge case in the middle of the queue.
			sz = 0
			ack = 0
		case i%5 == 0:
			// Control frame (ack == 0, accounted in ctlQ). Keep total ctl bytes < MaxCtlBytes.
			sz = 19 + (i % 41)
			ack = 0
		case i == totalFrames-1:
			// Oversized unpooled frame at the tail.
			sz = writeBufLarge + 37
			ack = sz
		default:
			// Pooled data frame across tiers.
			sz = poolTiers[i%len(poolTiers)]
			if i%3 == 0 {
				sz = 17 + (i % 113)
			}
			ack = sz
		}
		pb, buf := getWriteBuf(sz)
		for j := range buf {
			buf[j] = byte(i*13 + j + 1)
		}
		c.out = append(c.out, outItem{buf: buf, pb: pb})
		c.ack = append(c.ack, ack)
		if c.ctlQ.add(len(buf), ack) {
			t.Fatalf("unexpected ctlQ overflow at frame %d (ctlQ=%d)", i, c.ctlQ)
		}
		want.Write(buf)
		wantAckTotal += ack
		if ack == 0 {
			wantCtlTotal += len(buf)
		}
		frameSizes = append(frameSizes, len(buf))
		frameAcks = append(frameAcks, ack)
	}

	if int(c.ctlQ) != wantCtlTotal {
		t.Fatalf("initial ctlQ=%d want=%d", c.ctlQ, wantCtlTotal)
	}

	var got bytes.Buffer
	gotAckTotal := 0
	writevCalls := 0
	write1Calls := 0

	// Phase 1: writev splits strictly mid-frame inside frame 35 (first batch has 64 slices).
	partialTarget := 0
	for i := 0; i < 35; i++ {
		partialTarget += frameSizes[i]
	}
	partialTarget += frameSizes[35] / 2
	if frameSizes[35] < 2 {
		t.Fatalf("expected frame 35 to be splittable, len=%d", frameSizes[35])
	}

	acked, broken := c.drainLocked(
		func(_ int, _ []byte) (int, error) {
			t.Fatal("phase 1 should use writev, not write1")
			return 0, nil
		},
		func(_ int, iovs [][]byte) (int, error) {
			writevCalls++
			if len(iovs) != maxWritev {
				t.Fatalf("phase 1 iovs=%d want=%d", len(iovs), maxWritev)
			}
			var flat []byte
			for _, v := range iovs {
				flat = append(flat, v...)
			}
			got.Write(flat[:partialTarget])
			return partialTarget, nil
		},
	)
	if broken {
		t.Fatal("phase 1 unexpectedly broken")
	}
	gotAckTotal += acked
	wantPhase1Ack := 0
	wantPhase1CtlConsumed := 0
	for i := 0; i < 35; i++ {
		wantPhase1Ack += frameAcks[i]
		if frameAcks[i] == 0 {
			wantPhase1CtlConsumed += frameSizes[i]
		}
	}
	if acked != wantPhase1Ack {
		t.Fatalf("phase 1 acked=%d want=%d", acked, wantPhase1Ack)
	}
	if len(c.out) != totalFrames-35 || c.outOff != frameSizes[35]/2 {
		t.Fatalf("phase 1 queue state: len=%d want=%d outOff=%d want=%d", len(c.out), totalFrames-35, c.outOff, frameSizes[35]/2)
	}
	if int(c.ctlQ) != wantCtlTotal-wantPhase1CtlConsumed {
		t.Fatalf("phase 1 ctlQ=%d want=%d", c.ctlQ, wantCtlTotal-wantPhase1CtlConsumed)
	}

	// Phase 2 & 3: EAGAIN and EWOULDBLOCK suspend drain without mutating queue or flagging broken.
	for _, suspendErr := range []error{syscall.EAGAIN, syscall.EWOULDBLOCK} {
		savedLen, savedOff, savedCtl := len(c.out), c.outOff, c.ctlQ
		acked, broken = c.drainLocked(nil, func(_ int, _ [][]byte) (int, error) {
			return -1, suspendErr
		})
		if broken || acked != 0 || len(c.out) != savedLen || c.outOff != savedOff || c.ctlQ != savedCtl {
			t.Fatalf("suspend (%v) mutated state: acked=%d broken=%v len=%d off=%d ctlQ=%d",
				suspendErr, acked, broken, len(c.out), c.outOff, c.ctlQ)
		}
	}

	// Phase 4: partial write finishes frame 35..44 (including zero-len frame 40) and splits mid-way through control frame 45!
	splitCtl := (frameSizes[35] - c.outOff)
	for i := 36; i < 45; i++ {
		splitCtl += frameSizes[i]
	}
	splitCtl += frameSizes[45] / 2 // frame 45 has i%5==0 (control frame)
	if frameAcks[45] != 0 || frameSizes[45] < 2 {
		t.Fatalf("expected frame 45 to be splittable control frame: ack=%d len=%d", frameAcks[45], frameSizes[45])
	}
	acked, broken = c.drainLocked(nil, func(_ int, iovs [][]byte) (int, error) {
		writevCalls++
		if len(iovs) != maxWritev {
			t.Fatalf("phase 4 iovs=%d want=%d", len(iovs), maxWritev)
		}
		var flat []byte
		for _, v := range iovs {
			flat = append(flat, v...)
		}
		got.Write(flat[:splitCtl])
		return splitCtl, nil
	})
	if broken {
		t.Fatal("phase 4 unexpectedly broken")
	}
	gotAckTotal += acked
	// Control frame 45 is only halfway written, so its bytes must STILL be counted in ctlQ!
	wantCtlAfterPhase4 := wantCtlTotal
	for i := 0; i < 45; i++ {
		if frameAcks[i] == 0 {
			wantCtlAfterPhase4 -= frameSizes[i]
		}
	}
	if int(c.ctlQ) != wantCtlAfterPhase4 || c.outOff != frameSizes[45]/2 {
		t.Fatalf("phase 4 ctlQ=%d want=%d outOff=%d want=%d", c.ctlQ, wantCtlAfterPhase4, c.outOff, frameSizes[45]/2)
	}

	// Phase 5: EINTR once, then full batches via writev leaving the final oversized frame for write1.
	eintrInjected := false
	acked, broken = c.drainLocked(
		func(_ int, b []byte) (int, error) {
			write1Calls++
			got.Write(b)
			return len(b), nil
		},
		func(_ int, iovs [][]byte) (int, error) {
			if !eintrInjected {
				eintrInjected = true
				return -1, syscall.EINTR
			}
			writevCalls++
			if len(iovs) > maxWritev {
				t.Fatalf("writev batch %d exceeds maxWritev %d", len(iovs), maxWritev)
			}
			// If this batch would finish the queue, leave the last slice unwritten so write1 gets exercised too.
			limit := len(iovs)
			if len(c.out) == len(iovs) && limit > 1 {
				limit--
			}
			n := 0
			for i := 0; i < limit; i++ {
				got.Write(iovs[i])
				n += len(iovs[i])
			}
			return n, nil
		},
	)
	if broken {
		t.Fatal("phase 5 unexpectedly broken")
	}
	gotAckTotal += acked

	// Drain the final single frame via write1.
	if len(c.out) != 1 {
		t.Fatalf("expected 1 remaining frame for write1, got %d", len(c.out))
	}
	acked, broken = c.drainLocked(
		func(_ int, b []byte) (int, error) {
			write1Calls++
			got.Write(b)
			return len(b), nil
		},
		func(_ int, _ [][]byte) (int, error) {
			t.Fatal("final single frame should use write1")
			return 0, nil
		},
	)
	if broken {
		t.Fatal("final write1 unexpectedly broken")
	}
	gotAckTotal += acked

	if !eintrInjected || write1Calls != 1 || writevCalls < 4 {
		t.Fatalf("unexpected call counts: eintr=%v write1=%d writev=%d", eintrInjected, write1Calls, writevCalls)
	}
	if len(c.out) != 0 || c.out != nil || c.ack != nil || c.outOff != 0 || c.ctlQ != 0 {
		t.Fatalf("queue not cleanly drained: len=%d outNil=%v ackNil=%v off=%d ctlQ=%d",
			len(c.out), c.out == nil, c.ack == nil, c.outOff, c.ctlQ)
	}
	if gotAckTotal != wantAckTotal {
		t.Fatalf("total acked=%d want=%d", gotAckTotal, wantAckTotal)
	}
	if !bytes.Equal(got.Bytes(), want.Bytes()) {
		t.Fatalf("reassembled stream mismatch: got %d bytes, want %d bytes", got.Len(), want.Len())
	}
}

func dialLoopbackPair(t *testing.T, bufBytes int) (server, client net.Conn) {
	t.Helper()
	setBufs := func(_, _ string, rc syscall.RawConn) error {
		var setErr error
		_ = rc.Control(func(fd uintptr) {
			if err := unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF, bufBytes); err != nil {
				setErr = err
				return
			}
			setErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, bufBytes)
		})
		return setErr
	}
	lc := net.ListenConfig{Control: setBufs}
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accCh := make(chan net.Conn, 1)
	go func() { c, _ := ln.Accept(); accCh <- c }()
	d := net.Dialer{Control: setBufs}
	client, err = d.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	server = <-accCh
	if server == nil {
		_ = client.Close()
		t.Fatal("accept failed")
	}
	return server, client
}

func TestEpollEAGAINSuspensionAndEPOLLOUTResumeMixedFrames(t *testing.T) {
	p, err := New(1)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	srv, client := dialLoopbackPair(t, 64<<10)
	defer client.Close()

	var acked atomic.Int64
	done := make(chan struct{})
	var doneOnce sync.Once
	var wantAck atomic.Int64

	h := &funcHandler{
		onSent: func(_ Conn, a int) {
			w := wantAck.Load()
			if w > 0 && acked.Add(int64(a)) == w {
				doneOnce.Do(func() { close(done) })
			} else if w == 0 {
				acked.Add(int64(a))
			}
		},
	}
	c, err := p.Adopt(srv, h)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ec := c.(*econn)

	// Queue mixed control (ack=0) and pooled data frames (ack>0) while peer does not read,
	// forcing EAGAIN suspension with > maxWritev frames queued and EPOLLOUT armed.
	var want bytes.Buffer
	var expectedAck int64
	hdr := make([]byte, 4)
	const rounds = 600
	for i := 0; i < rounds; i++ {
		if i%12 == 0 {
			// Control frame (ack=0): 600/12 * 32 = 1600 bytes (well under MaxCtlBytes).
			ctl := bytes.Repeat([]byte{0x9a, byte(i)}, 16)
			want.Write(ctl)
			if !c.Write(ctl, 0) {
				t.Fatalf("control Write rejected at %d", i)
			}
			continue
		}
		sz := 4096
		if i%7 == 0 {
			sz = 200
		}
		payload := make([]byte, sz)
		hdr[0], hdr[1], hdr[2], hdr[3] = 0x82, 0x7e, byte(sz>>8), byte(sz)
		for j := range payload {
			payload[j] = byte(i + j)
		}
		want.Write(hdr)
		want.Write(payload)
		expectedAck += int64(len(payload))
		if !c.WriteParts(hdr, payload, len(payload)) {
			t.Fatalf("data WriteParts rejected at %d", i)
		}
		clear(hdr)
		clear(payload)
	}
	wantAck.Store(expectedAck)

	ec.mu.Lock()
	queued := len(ec.out)
	armedOut := ec.armed&evOut != 0
	ctlQ := ec.ctlQ
	ec.mu.Unlock()
	if queued <= maxWritev {
		t.Fatalf("expected >%d queued frames under EAGAIN congestion, got %d", maxWritev, queued)
	}
	if !armedOut {
		t.Fatal("expected EPOLLOUT to be armed while queue is non-empty")
	}
	if ctlQ == 0 {
		t.Fatal("expected queued control frames in ctlQ under congestion")
	}
	if acked.Load() >= expectedAck {
		t.Fatalf("expected partial ack before peer reads, got %d/%d", acked.Load(), expectedAck)
	}

	// Start reading on client: EPOLLOUT must resume multi-batch writev draining.
	got := make([]byte, want.Len())
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(client, got); err != nil {
		t.Fatalf("ReadFull failed: %v", err)
	}
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatal("EPOLLOUT resumed bytes differ from expected mixed ctl+data stream")
	}

	deadline := time.Now().Add(5 * time.Second)
	for acked.Load() != expectedAck {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for full ack: got %d want %d", acked.Load(), expectedAck)
		}
		time.Sleep(2 * time.Millisecond)
	}
	ec.mu.Lock()
	remOut, remCtl, stillArmed := len(ec.out), ec.ctlQ, ec.armed&evOut != 0
	ec.mu.Unlock()
	if remOut != 0 || remCtl != 0 || stillArmed {
		t.Fatalf("after full drain expected clean state: out=%d ctlQ=%d armedOut=%v", remOut, remCtl, stillArmed)
	}
}

func TestEpollMidQueueCloseFreesPooledBuffersNoRace(t *testing.T) {
	p, err := New(2)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	// Concurrent pool churners across all 4 tiers + oversized to catch any race/double-put.
	tiers := []int{64, writeBufTiny, writeBufSmall, writeBufMedium, writeBufLarge, writeBufLarge + 2048}
	stopChurn := make(chan struct{})
	var churnWG sync.WaitGroup
	for g := 0; g < 4; g++ {
		churnWG.Add(1)
		go func(id int) {
			defer churnWG.Done()
			sz := tiers[id%len(tiers)]
			poison := bytes.Repeat([]byte{byte(id*7 + 0x33)}, sz)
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

	const conns = 6
	for round := 0; round < conns; round++ {
		srv, client := dialLoopbackPair(t, 64<<10)
		var acked atomic.Int64
		var closes atomic.Int32
		closedCh := make(chan struct{}, 2)

		h := &funcHandler{
			onSent: func(_ Conn, a int) { acked.Add(int64(a)) },
			onClose: func(_ Conn, _ error) {
				closes.Add(1)
				closedCh <- struct{}{}
			},
		}
		c, err := p.Adopt(srv, h)
		if err != nil {
			_ = client.Close()
			t.Fatal(err)
		}
		ec := c.(*econn)

		var acceptedAck atomic.Int64
		hdr := []byte{0x82, 0x7e, 0x10, 0x00}
		// Fill kernel buffer and queue many pooled frames across all tiers.
		for i := 0; i < 160; i++ {
			sz := tiers[i%len(tiers)]
			payload := bytes.Repeat([]byte{byte(i + 1)}, sz-len(hdr))
			if c.WriteParts(hdr, payload, len(payload)) {
				acceptedAck.Add(int64(len(payload)))
			}
			clear(payload)
		}

		// Race concurrent writers, Close, CloseAfterFlush, and peer read/close.
		var wg sync.WaitGroup
		for w := 0; w < 3; w++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				p := bytes.Repeat([]byte{byte(id + 3)}, 1024)
				for j := 0; j < 40; j++ {
					if c.WriteParts(hdr, p, len(p)) {
						acceptedAck.Add(int64(len(p)))
					}
				}
			}(w)
		}
		if round%2 == 0 {
			go func() {
				_, _ = io.CopyN(io.Discard, client, 4096)
				_ = client.Close()
			}()
		} else {
			go func() {
				c.CloseAfterFlush(5 * time.Millisecond)
			}()
		}
		time.Sleep(time.Millisecond)
		c.Close()
		c.Close() // idempotent
		wg.Wait()
		_ = client.Close()

		select {
		case <-closedCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("conn %d: timed out waiting for OnClose", round)
		}
		if got := closes.Load(); got != 1 {
			t.Fatalf("conn %d: OnClose called %d times, want 1", round, got)
		}
		if got, want := acked.Load(), acceptedAck.Load(); got != want {
			t.Fatalf("conn %d: OnSent total=%d want=%d", round, got, want)
		}
		ec.mu.Lock()
		remOut, remAck, remCtl := len(ec.out), len(ec.ack), ec.ctlQ
		ec.mu.Unlock()
		if remOut != 0 || remAck != 0 || remCtl != 0 {
			t.Fatalf("conn %d: queue not cleared on close: out=%d ack=%d ctlQ=%d", round, remOut, remAck, remCtl)
		}
	}

	if sz := p.Size(); sz != 0 {
		t.Fatalf("poller Size() = %d, want 0", sz)
	}
}

// BenchmarkDrainWritevVsSingle 在真实 Linux Unix/TCP socketpair 上对照批量 writev 与逐帧 write
// 排空 64 个排队切片的耗时、吞吐与系统调用次数。
func BenchmarkDrainWritevVsSingle(b *testing.B) {
	const batchFrames = 64
	for _, size := range []int{128, 1024, 4096} {
		payload := make([]byte, size)
		for i := range payload {
			payload[i] = byte(i)
		}
		totalBytes := batchFrames * size

		b.Run(fmt.Sprintf("writev/frames=%d/size=%d", batchFrames, size), func(b *testing.B) {
			fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_NONBLOCK, 0)
			if err != nil {
				b.Fatal(err)
			}
			defer syscall.Close(fds[0])
			defer syscall.Close(fds[1])
			_ = syscall.SetsockoptInt(fds[0], syscall.SOL_SOCKET, syscall.SO_SNDBUF, 4<<20)
			_ = syscall.SetsockoptInt(fds[1], syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4<<20)

			// 后台清空接收端。
			stop := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				rbuf := make([]byte, 256<<10)
				for {
					n, err := syscall.Read(fds[1], rbuf)
					if n > 0 {
						continue
					}
					select {
					case <-stop:
						return
					default:
					}
					if err == syscall.EAGAIN {
						time.Sleep(50 * time.Microsecond)
						continue
					}
					return
				}
			}()
			defer func() {
				close(stop)
				_ = syscall.Shutdown(fds[0], syscall.SHUT_RDWR)
				<-done
			}()

			l := &loop{}
			c := &econn{fd: fds[0], l: l}
			items := make([]outItem, batchFrames)
			acks := make([]int, batchFrames)
			for i := range items {
				items[i] = outItem{buf: payload}
				acks[i] = size
			}
			var syscalls int64
			write1Count := func(fd int, p []byte) (int, error) {
				syscalls++
				return syscall.Write(fd, p)
			}
			writevCount := func(fd int, iovs [][]byte) (int, error) {
				syscalls++
				return unix.Writev(fd, iovs)
			}

			b.SetBytes(int64(totalBytes))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				c.out = append(c.out[:0], items...)
				c.ack = append(c.ack[:0], acks...)
				c.outOff = 0
				for len(c.out) > 0 {
					_, broken := c.drainLocked(write1Count, writevCount)
					if broken {
						b.Fatal("writev broken")
					}
					if len(c.out) > 0 {
						time.Sleep(50 * time.Microsecond)
					}
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(syscalls)/float64(b.N), "syscalls/op")
		})

		b.Run(fmt.Sprintf("single_write/frames=%d/size=%d", batchFrames, size), func(b *testing.B) {
			fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_NONBLOCK, 0)
			if err != nil {
				b.Fatal(err)
			}
			defer syscall.Close(fds[0])
			defer syscall.Close(fds[1])
			_ = syscall.SetsockoptInt(fds[0], syscall.SOL_SOCKET, syscall.SO_SNDBUF, 4<<20)
			_ = syscall.SetsockoptInt(fds[1], syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4<<20)

			stop := make(chan struct{})
			done := make(chan struct{})
			go func() {
				defer close(done)
				rbuf := make([]byte, 256<<10)
				for {
					n, err := syscall.Read(fds[1], rbuf)
					if n > 0 {
						continue
					}
					select {
					case <-stop:
						return
					default:
					}
					if err == syscall.EAGAIN {
						time.Sleep(50 * time.Microsecond)
						continue
					}
					return
				}
			}()
			defer func() {
				close(stop)
				_ = syscall.Shutdown(fds[0], syscall.SHUT_RDWR)
				<-done
			}()

			items := make([]outItem, batchFrames)
			acks := make([]int, batchFrames)
			for i := range items {
				items[i] = outItem{buf: payload}
				acks[i] = size
			}
			c := &econn{fd: fds[0]}
			var syscalls int64

			b.SetBytes(int64(totalBytes))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				c.out = append(c.out[:0], items...)
				c.ack = append(c.ack[:0], acks...)
				c.outOff = 0
				for len(c.out) > 0 {
					f := c.out[0].buf
					syscalls++
					n, err := syscall.Write(c.fd, f[c.outOff:])
					if n > 0 {
						c.outOff += n
					}
					if c.outOff == len(f) {
						c.out, c.ack, c.outOff = c.out[1:], c.ack[1:], 0
						continue
					}
					if err == syscall.EAGAIN || err == syscall.EINTR {
						time.Sleep(50 * time.Microsecond)
						continue
					}
					if err != nil {
						b.Fatalf("write err: %v", err)
					}
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(syscalls)/float64(b.N), "syscalls/op")
		})
	}
}
