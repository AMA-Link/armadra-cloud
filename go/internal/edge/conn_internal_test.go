package edge

import (
	"bytes"
	"encoding/binary"
	"sync"
	"testing"
	"time"

	"github.com/AMA-Link/armadra-cloud/go/internal/netpoll"
	"github.com/AMA-Link/armadra-cloud/go/internal/obs"
	"github.com/AMA-Link/armadra-cloud/go/internal/protocol"
	"github.com/AMA-Link/armadra-cloud/go/internal/protocol/gen"
	"github.com/AMA-Link/armadra-cloud/go/internal/testutil/relayenv"
	"github.com/AMA-Link/armadra-cloud/go/internal/tunnel"
)

// 端到端通道管道的单元测试：假 netpoll.Conn 加真隧道（假传输），对应 e2e-pipe.ts 的行为。

type fakeConn struct {
	mu         sync.Mutex
	writes     [][]byte
	acks       []int
	paused     bool
	pauses     int
	resumes    int
	closed     bool
	afterFlush bool
	autoSent   bool
	h          netpoll.Handler
}

func (f *fakeConn) Write(b []byte, ack int) bool {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return false
	}
	f.writes = append(f.writes, bytes.Clone(b))
	f.acks = append(f.acks, ack)
	auto := f.autoSent
	f.mu.Unlock()
	if auto && ack > 0 {
		f.h.OnSent(f, ack)
	}
	return true
}

func (f *fakeConn) WriteParts(hdr, payload []byte, ack int) bool {
	joined := make([]byte, len(hdr)+len(payload))
	copy(joined, hdr)
	copy(joined[len(hdr):], payload)
	return f.Write(joined, ack)
}

func (f *fakeConn) Pause()  { f.mu.Lock(); f.paused = true; f.pauses++; f.mu.Unlock() }
func (f *fakeConn) Resume() { f.mu.Lock(); f.paused = false; f.resumes++; f.mu.Unlock() }
func (f *fakeConn) Close() {
	f.mu.Lock()
	was := f.closed
	f.closed = true
	f.mu.Unlock()
	if !was {
		f.h.OnClose(f, nil)
	}
}
func (f *fakeConn) CloseAfterFlush(time.Duration) {
	f.mu.Lock()
	f.afterFlush = true
	f.mu.Unlock()
}
func (f *fakeConn) RemoteAddr() string { return "127.0.0.1:1" }

func (f *fakeConn) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func (f *fakeConn) sent() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]byte(nil), f.writes...)
}

// closeFrames 取已写出的关闭帧（码、原因）。
func (f *fakeConn) closeFrames() []closeRec {
	var out []closeRec
	for _, w := range f.sent() {
		if len(w) >= 2 && w[0] == 0x80|opClose {
			p := w[2:]
			rec := closeRec{code: 1005}
			if len(p) >= 2 {
				rec = closeRec{code: int(binary.BigEndian.Uint16(p)), reason: string(p[2:])}
			}
			out = append(out, rec)
		}
	}
	return out
}

type closeRec struct {
	code   int
	reason string
}

// capture 记录隧道写出的帧。
type capture struct {
	mu     sync.Mutex
	frames []protocol.Frame
}

func (c *capture) Send(b []byte) error {
	f, err := protocol.Decode(b)
	if err != nil {
		panic(err)
	}
	c.mu.Lock()
	c.frames = append(c.frames, f)
	c.mu.Unlock()
	return nil
}
func (c *capture) Close(protocol.CloseCode, string) {}
func (c *capture) Terminate()                       {}

func (c *capture) wait(t testing.TB, pred func([]protocol.Frame) bool) []protocol.Frame {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		frames := append([]protocol.Frame(nil), c.frames...)
		c.mu.Unlock()
		if pred(frames) {
			return frames
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("等帧超时：%+v", c.frames)
	return nil
}

func (c *capture) snapshot() []protocol.Frame {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]protocol.Frame(nil), c.frames...)
}

func (c *capture) has(typ protocol.FrameType, code protocol.RstCode) func([]protocol.Frame) bool {
	return func(fs []protocol.Frame) bool {
		for _, f := range fs {
			if f.Type == typ && (typ != protocol.FrameRst || f.Code == code) {
				return true
			}
		}
		return false
	}
}

type pipeRig struct {
	t    testing.TB
	e    *Edge
	ec   *edgeConn
	conn *fakeConn
	tun  *tunnel.Tunnel
	cap  *capture
	s    *tunnel.Stream
}

func newPipe(t testing.TB, cfg func(*tunnel.Config)) *pipeRig {
	t.Helper()
	env := relayenv.New(t, relayenv.Options{})
	c := tunnel.DefaultConfig()
	c.Heartbeat = time.Hour
	if cfg != nil {
		cfg(&c)
	}
	cp := &capture{}
	tun := tunnel.New("t1", env.SourceID, "0.2.0", cp, c, tunnel.Hooks{})
	tun.Start()
	t.Cleanup(func() { tun.Close(protocol.CloseNormal, "done") })
	e := &Edge{
		o:      Options{Log: obs.Nop(), WSPing: time.Second, WSIdle: 3 * time.Second},
		policy: NewPolicy(PolicyOptions{Control: env.Control, Metrics: obs.NewMetrics(func() (int, int) { return 0, 0 })}),
		wheel:  newWheel(),
	}
	ec := &edgeConn{e: e, sourceID: env.SourceID, subject: "acct", started: time.Now()}
	ec.lastSeen.Store(time.Now().UnixMilli())
	fc := &fakeConn{h: ec, autoSent: true}
	ec.bind(fc)
	e.wheel.add(ec)
	s, err := tun.OpenStream(&gen.OpenPayload{Kind: "e2e", Method: "GET", Path: gen.E2EPath, Headers: [][2]string{}, RemoteIP: "1.1.1.1", RelayNode: "n"}, ec, nil)
	if err != nil {
		t.Fatal(err)
	}
	ec.attach(s)
	return &pipeRig{t: t, e: e, ec: ec, conn: fc, tun: tun, cap: cp, s: s}
}

// clientFrameBytes 编一个带掩码的客户端帧。
func clientFrameBytes(op byte, fin bool, payload []byte) []byte {
	b0 := op
	if fin {
		b0 |= 0x80
	}
	key := []byte{0x11, 0x22, 0x33, 0x44}
	var out []byte
	n := len(payload)
	switch {
	case n < 126:
		out = []byte{b0, 0x80 | byte(n)}
	case n <= 0xffff:
		out = []byte{b0, 0x80 | 126, byte(n >> 8), byte(n)}
	default:
		out = []byte{b0, 0x80 | 127, 0, 0, 0, 0, byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}
	}
	out = append(out, key...)
	for i, v := range payload {
		out = append(out, v^key[i&3])
	}
	return out
}

func (p *pipeRig) read(b []byte) { p.ec.OnRead(p.conn, b) }

func dataBytes(fs []protocol.Frame) []byte {
	var out []byte
	for _, f := range fs {
		if f.Type == protocol.FrameData {
			out = append(out, f.Data...)
		}
	}
	return out
}

func TestPipeUpstream(t *testing.T) {
	t.Run("二进制消息写进流；半帧跨读也能拼起来", func(t *testing.T) {
		p := newPipe(t, nil)
		frame := clientFrameBytes(opBinary, true, []byte("hello world"))
		p.read(frame[:5])
		p.read(frame[5:])
		fs := p.cap.wait(t, func(fs []protocol.Frame) bool { return string(dataBytes(fs)) == "hello world" })
		if len(fs) == 0 {
			t.Fatal("没有帧")
		}
		// 一次读里有多个帧。
		two := append(clientFrameBytes(opBinary, true, []byte("ab")), clientFrameBytes(opBinary, true, []byte("cd"))...)
		p.read(two)
		p.cap.wait(t, func(fs []protocol.Frame) bool { return string(dataBytes(fs)) == "hello worldabcd" })
	})

	t.Run("流还没接上时抢先发来的字节暂存，接上后按序补发", func(t *testing.T) {
		p := newPipe(t, nil)
		// 把连接退回「流还没接上」的状态。
		p.ec.mu.Lock()
		p.ec.s = nil
		p.ec.mu.Unlock()
		p.read(clientFrameBytes(opBinary, true, []byte("early-")))
		p.read(clientFrameBytes(opBinary, true, []byte("bird")))
		if got := dataBytes(p.cap.snapshot()); len(got) != 0 {
			t.Fatalf("流没接上不该发：%q", got)
		}
		p.ec.attach(p.s)
		p.read(clientFrameBytes(opBinary, true, []byte("!")))
		p.cap.wait(t, func(fs []protocol.Frame) bool { return string(dataBytes(fs)) == "early-bird!" })
	})

	t.Run("流没接上就抢发超过上限：以 1009 关闭", func(t *testing.T) {
		p := newPipe(t, nil)
		p.ec.mu.Lock()
		p.ec.s = nil
		p.ec.mu.Unlock()
		big := make([]byte, protocol.MaxFrameBytes-100)
		for i := 0; i < 5; i++ {
			p.read(clientFrameBytes(opBinary, true, big))
		}
		if cf := p.conn.closeFrames(); len(cf) != 1 || cf[0].code != closeTooBig {
			t.Fatalf("%+v", cf)
		}
	})

	t.Run("分片消息按字节透传，空消息忽略", func(t *testing.T) {
		p := newPipe(t, nil)
		p.read(clientFrameBytes(opBinary, false, []byte("12")))
		p.read(clientFrameBytes(opContinuation, false, []byte("34")))
		p.read(clientFrameBytes(opContinuation, true, []byte("56")))
		p.read(clientFrameBytes(opBinary, true, nil))
		p.cap.wait(t, func(fs []protocol.Frame) bool { return string(dataBytes(fs)) == "123456" })
	})

	t.Run("文本消息以 4400 关闭并重置流", func(t *testing.T) {
		p := newPipe(t, nil)
		p.read(clientFrameBytes(opText, true, []byte("plain")))
		if cf := p.conn.closeFrames(); len(cf) != 1 || cf[0].code != 4400 || cf[0].reason != "binary_only" {
			t.Fatalf("%+v", cf)
		}
		p.cap.wait(t, p.cap.has(protocol.FrameRst, protocol.RstClientGone))
	})

	t.Run("客户端正常关闭：回关闭帧、发 END；源回 END 后流摘掉", func(t *testing.T) {
		p := newPipe(t, nil)
		p.read(clientFrameBytes(opClose, true, closePayload(1000, "")))
		if cf := p.conn.closeFrames(); len(cf) != 1 || cf[0].code != 1000 {
			t.Fatalf("%+v", cf)
		}
		if !p.conn.afterFlush {
			t.Fatal("回完关闭帧应等对端断开")
		}
		p.cap.wait(t, p.cap.has(protocol.FrameEnd, 0))
		p.tun.Receive(mustEnc(protocol.Frame{Type: protocol.FrameEnd, StreamID: p.s.ID()}))
		if p.tun.StreamCount() != 0 {
			t.Fatal("两端都结束，流应摘掉")
		}
	})

	t.Run("客户端关闭后源迟迟不回 END：END 宽限到了重置流", func(t *testing.T) {
		old := endGrace
		endGrace = 50 * time.Millisecond
		defer func() { endGrace = old }()
		p := newPipe(t, nil)
		p.read(clientFrameBytes(opClose, true, closePayload(1000, "")))
		p.cap.wait(t, p.cap.has(protocol.FrameRst, protocol.RstClientGone))
	})

	t.Run("掉线（没有关闭帧）：重置流 RST clientGone", func(t *testing.T) {
		p := newPipe(t, nil)
		p.conn.Close()
		p.cap.wait(t, p.cap.has(protocol.FrameRst, protocol.RstClientGone))
		if p.tun.StreamCount() != 0 {
			t.Fatal("流应摘掉")
		}
	})

	t.Run("ping 回 pong，pong 只刷新活性", func(t *testing.T) {
		p := newPipe(t, nil)
		p.read(clientFrameBytes(opPing, true, []byte("x")))
		w := p.conn.sent()
		if len(w) != 1 || w[0][0] != 0x80|opPong || string(w[0][2:]) != "x" {
			t.Fatalf("%x", w)
		}
		before := p.ec.lastSeen.Load()
		time.Sleep(3 * time.Millisecond)
		p.read(clientFrameBytes(opPong, true, nil))
		if p.ec.lastSeen.Load() <= before {
			t.Fatal("pong 应刷新活性")
		}
	})

	t.Run("多段大图帧复用半帧缓冲并在收齐后释放", func(t *testing.T) {
		p := newPipe(t, nil)
		payload := bytes.Repeat([]byte("A"), 200<<10)
		frame := clientFrameBytes(opBinary, true, payload)
		for off := 0; off < len(frame); off += 4096 {
			p.read(frame[off:min(off+4096, len(frame))])
		}
		p.cap.wait(t, func(fs []protocol.Frame) bool { return bytes.Equal(dataBytes(fs), payload) })
		if p.ec.partial != nil {
			t.Fatalf("整帧收齐后 partial 应释放：cap=%d", cap(p.ec.partial))
		}
	})

	t.Run("超大帧与多片分片按 1-137 字节微小 TCP 块到达：零损坏且收齐释放 partial", func(t *testing.T) {
		steps := []int{1, 2, 3, 5, 11, 29, 53, 89, 137}
		makePattern := func(n int, salt byte) []byte {
			out := make([]byte, n)
			for i := range out {
				out[i] = byte((i*37 + i>>8) ^ int(salt))
			}
			return out
		}
		feedTiny := func(p *pipeRig, raw []byte) {
			var scratch [137]byte
			idx := 0
			for off := 0; off < len(raw); {
				step := steps[idx%len(steps)]
				idx++
				end := min(off+step, len(raw))
				chunk := scratch[:end-off]
				copy(chunk, raw[off:end])
				p.read(chunk)
				// 立即破坏输入切片，模拟 netpoll 共用读暂存区被下一次读覆盖。
				clear(chunk)
				off = end
			}
		}

		// 1) 单帧 >128 KiB 按 1-137B 微小块到达。
		p1 := newPipe(t, nil)
		big := makePattern(140<<10+19, 0xa5)
		feedTiny(p1, clientFrameBytes(opBinary, true, big))
		p1.cap.wait(t, func(fs []protocol.Frame) bool { return len(dataBytes(fs)) == len(big) })
		if got := dataBytes(p1.cap.snapshot()); !bytes.Equal(got, big) {
			t.Fatal("单帧 >128 KiB 微小分块重组数据损坏")
		}
		if p1.ec.partial != nil {
			t.Fatalf("单帧收齐后 partial 应为 nil：len=%d cap=%d", len(p1.ec.partial), cap(p1.ec.partial))
		}

		// 2) RFC 6455 多片分片消息（总长 >128 KiB，中间穿插控制帧 PING）按 1-137B 微小块到达。
		p2 := newPipe(t, nil)
		seg1 := makePattern(48<<10+7, 0x11)
		seg2 := makePattern(48<<10+13, 0x22)
		seg3 := makePattern(40<<10+23, 0x33)
		var wire []byte
		wire = append(wire, clientFrameBytes(opBinary, false, seg1)...)
		wire = append(wire, clientFrameBytes(opPing, true, []byte("hb"))...)
		wire = append(wire, clientFrameBytes(opContinuation, false, seg2)...)
		wire = append(wire, clientFrameBytes(opContinuation, true, seg3)...)
		want := append(append(bytes.Clone(seg1), seg2...), seg3...)
		feedTiny(p2, wire)
		p2.cap.wait(t, func(fs []protocol.Frame) bool { return len(dataBytes(fs)) == len(want) })
		if got := dataBytes(p2.cap.snapshot()); !bytes.Equal(got, want) {
			t.Fatal("多片分片 >128 KiB 微小分块重组数据损坏")
		}
		if p2.ec.partial != nil {
			t.Fatalf("多片分片收齐后 partial 应为 nil：len=%d cap=%d", len(p2.ec.partial), cap(p2.ec.partial))
		}
		if w := p2.conn.sent(); len(w) != 1 || w[0][0] != 0x80|opPong || string(w[0][2:]) != "hb" {
			t.Fatalf("穿插 PING 应正常答 PONG：%x", w)
		}
	})

	t.Run("partial 偏移压缩：cap > 64 KiB 且余量远小于容量时缩容；余量较大时原地压缩", func(t *testing.T) {
		p := newPipe(t, func(c *tunnel.Config) { c.StreamWindow = 1 << 20; c.TunnelWindow = 1 << 21 })
		payload1 := make([]byte, 160<<10)
		for i := range payload1 {
			payload1[i] = byte(i*17 + 3)
		}
		payload2 := make([]byte, 2048)
		for i := range payload2 {
			payload2[i] = byte(i*29 + 7)
		}
		frame1 := clientFrameBytes(opBinary, true, payload1)
		frame2 := clientFrameBytes(opBinary, true, payload2)

		// 先把 frame1 拆成多段喂入，让 ec.partial 扩容超过 maxPartialRetain (64 KiB)。
		cut := len(frame1) - 100
		for off := 0; off < cut; off += 137 {
			end := min(off+137, cut)
			chunk := bytes.Clone(frame1[off:end])
			p.read(chunk)
			clear(chunk)
		}
		if cap(p.ec.partial) <= maxPartialRetain {
			t.Fatalf("预期 partial 容量超过 64 KiB，实际 %d", cap(p.ec.partial))
		}

		// 最后一段带 frame1 尾巴 + frame2 前 7 字节：触发 off > 0 且 len(rest) <= cap/4 的缩容分支。
		tailPlusNext := append(bytes.Clone(frame1[cut:]), frame2[:7]...)
		p.read(tailPlusNext)
		clear(tailPlusNext)
		if len(p.ec.partial) != 7 {
			t.Fatalf("压缩后应剩 7 字节半帧，实际 %d", len(p.ec.partial))
		}
		if cap(p.ec.partial) > maxPartialRetain {
			t.Fatalf("cap > 64 KiB 且余量小时应缩容，实际 cap=%d", cap(p.ec.partial))
		}

		// 补齐 frame2 后 partial 彻底归 nil，两帧数据完整无损。
		rest2 := bytes.Clone(frame2[7:])
		p.read(rest2)
		clear(rest2)
		want := append(bytes.Clone(payload1), payload2...)
		p.cap.wait(t, func(fs []protocol.Frame) bool { return len(dataBytes(fs)) == len(want) })
		if got := dataBytes(p.cap.snapshot()); !bytes.Equal(got, want) {
			t.Fatal("缩容压缩后重组数据损坏")
		}
		if p.ec.partial != nil {
			t.Fatalf("frame2 收齐后 partial 应为 nil：cap=%d", cap(p.ec.partial))
		}

		// 再测原地压缩分支：cap > maxPartialRetain 且 len(rest) > cap/4 时不缩容、原地搬移且数据无损。
		payload3 := make([]byte, 80<<10)
		payload4 := make([]byte, 80<<10)
		for i := range payload3 {
			payload3[i] = byte(i*13 + 5)
			payload4[i] = byte(i*19 + 11)
		}
		frame3 := clientFrameBytes(opBinary, true, payload3)
		frame4 := clientFrameBytes(opBinary, true, payload4)
		p.read(frame3[:len(frame3)-10])
		combined := append(bytes.Clone(frame3[len(frame3)-10:]), frame4[:len(frame4)-10]...)
		p.read(combined)
		clear(combined)
		if len(p.ec.partial) != len(frame4)-10 {
			t.Fatalf("原地压缩后余量不对：got=%d want=%d", len(p.ec.partial), len(frame4)-10)
		}
		p.read(frame4[len(frame4)-10:])
		wantAll := append(append(want, payload3...), payload4...)
		p.cap.wait(t, func(fs []protocol.Frame) bool { return len(dataBytes(fs)) == len(wantAll) })
		if got := dataBytes(p.cap.snapshot()); !bytes.Equal(got, wantAll) {
			t.Fatal("原地压缩后重组数据损坏")
		}
		if p.ec.partial != nil {
			t.Fatalf("frame4 收齐后 partial 应为 nil：cap=%d", cap(p.ec.partial))
		}
	})

	t.Run("endTimer 在 End / Reset / OnClose 三条路径都会停止并清空", func(t *testing.T) {
		old := endGrace
		endGrace = 40 * time.Millisecond
		defer func() { endGrace = old }()

		assertArmed := func(t *testing.T, p *pipeRig) {
			t.Helper()
			p.ec.mu.Lock()
			armed := p.ec.endTimer != nil
			p.ec.mu.Unlock()
			if !armed {
				t.Fatal("客户端关闭后应挂上 endTimer")
			}
		}
		assertCleared := func(t *testing.T, p *pipeRig, what string) {
			t.Helper()
			p.ec.mu.Lock()
			cleared := p.ec.endTimer == nil
			p.ec.mu.Unlock()
			if !cleared {
				t.Fatalf("%s 后应停掉并清掉 endTimer", what)
			}
		}

		// 1) End() 停掉 endTimer 且宽限过后不发 RST。
		pEnd := newPipe(t, nil)
		pEnd.read(clientFrameBytes(opClose, true, closePayload(1000, "")))
		assertArmed(t, pEnd)
		pEnd.tun.Receive(mustEnc(protocol.Frame{Type: protocol.FrameEnd, StreamID: pEnd.s.ID()}))
		assertCleared(t, pEnd, "End()")
		time.Sleep(80 * time.Millisecond)
		if pEnd.cap.has(protocol.FrameRst, protocol.RstClientGone)(pEnd.cap.snapshot()) {
			t.Fatal("End() 停掉 endTimer 后不应再触发 RST")
		}

		// 2) Reset() 停掉 endTimer 且宽限过后不发 RST。
		pRst := newPipe(t, nil)
		pRst.read(clientFrameBytes(opClose, true, closePayload(1000, "")))
		assertArmed(t, pRst)
		pRst.tun.Receive(mustEnc(protocol.Frame{Type: protocol.FrameRst, StreamID: pRst.s.ID(), Code: protocol.RstRefused}))
		assertCleared(t, pRst, "Reset()")
		time.Sleep(80 * time.Millisecond)
		if pRst.cap.has(protocol.FrameRst, protocol.RstClientGone)(pRst.cap.snapshot()) {
			t.Fatal("Reset() 停掉 endTimer 后不应再触发本地 RST")
		}

		// 3) OnClose() 停掉 endTimer（与 closeTimer），宽限过后不发 RST，且已 finished 时不再挂起。
		pClose := newPipe(t, nil)
		pClose.read(clientFrameBytes(opClose, true, closePayload(1000, "")))
		assertArmed(t, pClose)
		pClose.conn.Close()
		assertCleared(t, pClose, "OnClose()")
		pClose.ec.armEndGrace(pClose.s)
		assertCleared(t, pClose, "finished 后 armEndGrace")
		time.Sleep(80 * time.Millisecond)
		if pClose.cap.has(protocol.FrameRst, protocol.RstClientGone)(pClose.cap.snapshot()) {
			t.Fatal("OnClose() 停掉 endTimer 后不应再触发 RST")
		}
	})
}

func TestPipeAttachAfterClose(t *testing.T) {
	t.Run("连接在流接上之前就没了：接上时重置这条流，不留在流表里", func(t *testing.T) {
		p := newPipe(t, nil)
		// 退回「101 之后、流还没接上」的状态，然后连接关闭（OnClose 看不到流，没东西可重置）。
		p.ec.mu.Lock()
		p.ec.s = nil
		p.ec.mu.Unlock()
		p.ec.OnClose(p.conn, nil)
		if p.tun.StreamCount() != 1 {
			t.Fatalf("OnClose 不该动流：%d", p.tun.StreamCount())
		}
		p.ec.attach(p.s)
		p.cap.wait(t, p.cap.has(protocol.FrameRst, protocol.RstClientGone))
		if p.tun.StreamCount() != 0 {
			t.Fatal("流应已摘掉")
		}
	})
}

func TestPipeDownstream(t *testing.T) {
	t.Run("源的 DATA 作为二进制消息发出，写进内核后才补信用", func(t *testing.T) {
		p := newPipe(t, func(c *tunnel.Config) { c.StreamWindow = 1000; c.TunnelWindow = 4000 })
		p.conn.autoSent = false
		p.tun.Receive(mustEnc(protocol.Frame{Type: protocol.FrameData, StreamID: p.s.ID(), Data: make([]byte, 600)}))
		w := p.conn.sent()
		if len(w) != 1 || w[0][0] != 0x80|opBinary || len(w[0]) != 4+600 || p.conn.acks[0] != 600 {
			t.Fatalf("%d %v", len(w), p.conn.acks)
		}
		time.Sleep(50 * time.Millisecond)
		p.cap.mu.Lock()
		for _, f := range p.cap.frames {
			if f.Type == protocol.FrameWindow {
				t.Fatal("还没写进内核，不该补信用")
			}
		}
		p.cap.mu.Unlock()
		p.ec.OnSent(p.conn, 600)
		fs := p.cap.wait(t, func(fs []protocol.Frame) bool {
			for _, f := range fs {
				if f.Type == protocol.FrameWindow && f.StreamID == p.s.ID() {
					return true
				}
			}
			return false
		})
		var credit uint32
		for _, f := range fs {
			if f.Type == protocol.FrameWindow && f.StreamID == p.s.ID() {
				credit = f.Credit
			}
		}
		if credit != 600 {
			t.Fatalf("应补 600，实际 %d", credit)
		}
	})

	t.Run("源 END → 1000 关闭；源 RST → 4404", func(t *testing.T) {
		a := newPipe(t, nil)
		a.tun.Receive(mustEnc(protocol.Frame{Type: protocol.FrameEnd, StreamID: a.s.ID()}))
		if cf := a.conn.closeFrames(); len(cf) != 1 || cf[0].code != 1000 {
			t.Fatalf("%+v", cf)
		}
		b := newPipe(t, nil)
		b.tun.Receive(mustEnc(protocol.Frame{Type: protocol.FrameRst, StreamID: b.s.ID(), Code: protocol.RstRefused}))
		if cf := b.conn.closeFrames(); len(cf) != 1 || cf[0].code != 4404 || cf[0].reason != "source_offline" {
			t.Fatalf("%+v", cf)
		}
	})

	t.Run("隧道关闭 → 4404", func(t *testing.T) {
		p := newPipe(t, nil)
		p.tun.Close(protocol.CloseNormal, "gone")
		if cf := p.conn.closeFrames(); len(cf) != 1 || cf[0].code != 4404 {
			t.Fatalf("%+v", cf)
		}
	})

	t.Run("关闭中收到的下行字节丢弃，但信用照还", func(t *testing.T) {
		p := newPipe(t, func(c *tunnel.Config) { c.StreamWindow = 1000 })
		p.ec.closeGracefully(1000, "")
		before := len(p.conn.sent())
		p.tun.Receive(mustEnc(protocol.Frame{Type: protocol.FrameData, StreamID: p.s.ID(), Data: make([]byte, 600)}))
		if len(p.conn.sent()) != before {
			t.Fatal("关闭中不该再写数据")
		}
		p.cap.wait(t, p.cap.has(protocol.FrameWindow, 0))
	})
}

func TestPipeBackpressure(t *testing.T) {
	t.Run("上行没有信用：停读客户端；WINDOW 之后恢复", func(t *testing.T) {
		p := newPipe(t, func(c *tunnel.Config) { c.StreamWindow = 100; c.TunnelWindow = 10000 })
		p.read(clientFrameBytes(opBinary, true, make([]byte, 250)))
		if p.conn.pauses != 1 || !p.conn.paused {
			t.Fatalf("应停读：pauses=%d paused=%v", p.conn.pauses, p.conn.paused)
		}
		p.tun.Receive(mustEnc(protocol.Frame{Type: protocol.FrameWindow, StreamID: p.s.ID(), Credit: 400}))
		p.conn.mu.Lock()
		defer p.conn.mu.Unlock()
		if p.conn.resumes == 0 || p.conn.paused {
			t.Fatalf("WINDOW 后应恢复读：resumes=%d paused=%v", p.conn.resumes, p.conn.paused)
		}
	})
}

func TestPipeProtocolErrors(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want int
	}{
		{"客户端帧没有掩码", []byte{0x82, 0x01, 'x'}, 1002},
		{"RSV 位置位", []byte{0xC2, 0x80, 0, 0, 0, 0}, 1002},
		{"未知操作码", []byte{0x83, 0x80, 0, 0, 0, 0}, 1002},
		{"控制帧分片", clientFrameBytes(opPing, false, nil), 1002},
		{"控制帧载荷超过 125", clientFrameBytes(opPing, true, make([]byte, 126)), 1002},
		{"没有可续的分片", clientFrameBytes(opContinuation, true, []byte("x")), 1002},
		{"关闭帧载荷只有一个字节", clientFrameBytes(opClose, true, []byte{3}), 1002},
		{"关闭码不合法", clientFrameBytes(opClose, true, closePayload(1005, "")), 1002},
		{"关闭原因不是 UTF-8", clientFrameBytes(opClose, true, append(closePayload(1000, ""), 0xff, 0xfe)), 1007},
		{"载荷超过一帧上限", []byte{0x82, 0x80 | 127, 0, 0, 0, 0, 0, 0x20, 0, 0, 1, 2, 3, 4}, 1009},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := newPipe(t, nil)
			p.read(c.in)
			cf := p.conn.closeFrames()
			if len(cf) != 1 || cf[0].code != c.want {
				t.Fatalf("应以 %d 关闭：%+v", c.want, cf)
			}
			p.cap.wait(t, p.cap.has(protocol.FrameRst, protocol.RstClientGone))
		})
	}

	t.Run("分片没结束就开始新消息", func(t *testing.T) {
		p := newPipe(t, nil)
		p.read(clientFrameBytes(opBinary, false, []byte("a")))
		p.read(clientFrameBytes(opBinary, true, []byte("b")))
		if cf := p.conn.closeFrames(); len(cf) != 1 || cf[0].code != 1002 {
			t.Fatalf("%+v", cf)
		}
	})
}

func TestPipeLiveness(t *testing.T) {
	t.Run("ping 轮：到点发 ping，空闲超过 idle 就断开", func(t *testing.T) {
		p := newPipe(t, nil)
		now := time.Now().UnixMilli()
		p.ec.tick(now, time.Minute)
		w := p.conn.sent()
		if len(w) != 1 || w[0][0] != 0x80|opPing {
			t.Fatalf("%x", w)
		}
		p.ec.lastSeen.Store(now - 61_000)
		p.ec.tick(now, time.Minute)
		p.conn.mu.Lock()
		closed := p.conn.closed
		p.conn.mu.Unlock()
		if !closed {
			t.Fatal("空闲超时应断开")
		}
		p.cap.wait(t, p.cap.has(protocol.FrameRst, protocol.RstClientGone))
	})
}

func mustEnc(f protocol.Frame) []byte {
	b, err := protocol.Encode(f)
	if err != nil {
		panic(err)
	}
	return b
}

// FuzzEdgeRead：任意字节、任意切分喂给连接的读路径，不得 panic，也不得死锁。
func FuzzEdgeRead(f *testing.F) {
	f.Add(clientFrameBytes(opBinary, true, []byte("hello")), uint8(3))
	f.Add(append(clientFrameBytes(opText, true, []byte("x")), clientFrameBytes(opClose, true, closePayload(1000, "bye"))...), uint8(1))
	f.Add([]byte{0x82, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 1, 2, 3, 4}, uint8(2))
	f.Add(clientFrameBytes(opPing, true, []byte("p")), uint8(7))
	f.Fuzz(func(t *testing.T, data []byte, cut uint8) {
		p := newPipe(t, nil)
		step := int(cut)%17 + 1
		for off := 0; off < len(data); off += step {
			p.read(data[off:min(off+step, len(data))])
		}
		// 不管喂了什么，连接状态都得自洽：关闭帧最多一个。
		if cf := p.conn.closeFrames(); len(cf) > 2 {
			t.Fatalf("关闭帧过多：%+v", cf)
		}
	})
}

// FuzzClientFrame：帧解析不得 panic，用掉的字节与载荷范围自洽。
func FuzzClientFrame(f *testing.F) {
	f.Add(clientFrameBytes(opBinary, true, []byte("hello")))
	f.Add(clientFrameBytes(opClose, true, closePayload(1000, "")))
	f.Add([]byte{0x82, 0xfe, 0x00})
	f.Add([]byte{0x82, 0xff, 0x80, 0, 0, 0, 0, 0, 0, 0})
	f.Fuzz(func(t *testing.T, data []byte) {
		buf := bytes.Clone(data)
		fr, used, err := parseClientFrame(buf, protocol.MaxFrameBytes)
		if err != nil {
			if err.code != closeProtocolError && err.code != closeTooBig {
				t.Fatalf("意外的关闭码 %d", err.code)
			}
			return
		}
		if used < 0 || used > len(buf) {
			t.Fatalf("used=%d len=%d", used, len(buf))
		}
		if used == 0 {
			return
		}
		if len(fr.Payload) > used {
			t.Fatalf("载荷 %d 超过帧 %d", len(fr.Payload), used)
		}
		if fr.Op == opClose {
			_, _ = parseClose(fr.Payload)
		}
	})
}
