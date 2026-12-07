package edge

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AMA-Link/armadra-cloud/go/internal/netpoll"
	"github.com/AMA-Link/armadra-cloud/go/internal/obs"
	"github.com/AMA-Link/armadra-cloud/go/internal/protocol"
	"github.com/AMA-Link/armadra-cloud/go/internal/tunnel"
)

// 收尾的宽限（变量只为测试能缩短）。
var (
	// closeGrace 是发出关闭帧之后等对端回关闭帧的时长，超时强断。
	closeGrace = 5 * time.Second
	// endGrace 是客户端关闭后等源回 END 的时长；源迟迟不回就重置，别让流一直占着名额。
	endGrace = 5 * time.Second
)

// dropWriteQueueOverflow 是客户端因写队列超限被断开的原因（日志 reason 与指标 reason）。
const dropWriteQueueOverflow = "write_queue_overflow"

// pingFrame 是 ping 帧（空载荷），所有连接共用，只读。
var pingFrame = serverFrame(opPing, nil)

// maxPingsPerRound 是一个 ping 轮（WSPing，缺省 30 秒）内接受的客户端 PING 数上限：正常客户端
// 一秒最多一条，超过就是刷帧。
const maxPingsPerRound = 128

// edgeConn 是一条已升级的客户端连接，同时是 netpoll 的 Handler 与隧道流的 Sink。
// 端到端通道的管道语义（cloud-api §20）：
//
//   - 上行：二进制消息写进流；没信用就停读客户端，Resume 后恢复。文本消息以 4400 关闭并重置流。
//     客户端正常关闭 → END；掉线 → RST clientGone。
//   - 下行：流的每块作为一条二进制消息发出，字节写进内核后才补信用（背压一路传回源）。
//     源 END → 1000；源 RST 或隧道没了 → 4404。
//   - 活性：每 pingMs 发一次 ping，idleMs 内客户端没有任何消息就断开。
type edgeConn struct {
	e        *Edge
	c        netpoll.Conn
	sourceID string
	subject  string
	// release 是 Gate 占的名额（SaaS）；连接结束时连同账号并发一起还。
	release  func()
	started  time.Time
	lastSeen atomic.Int64
	// pings 是本 ping 轮内客户端发来的 PING 数：每条都直接答 PONG、不等写出，超过 maxPingsPerRound
	// 就按 1008 关闭，免得慢读的客户端用 PING 把写队列顶爆（#172）。tick 清零。
	pings  atomic.Int32
	bucket int

	// 只在所属循环的 OnRead 里读写。
	partial []byte
	upHdr   [10]byte
	inFrag  bool
	broken  bool

	// 只在隧道读协程的 Sink.Data 里串行读写（WriteParts 返回前借用完毕）。
	downHdr [10]byte

	mu        sync.Mutex
	s         *tunnel.Stream
	early     []byte // 流还没接上时客户端抢先发来的字节（升级后马上发数据的客户端）
	attaching bool   // 正在补发 early
	closeSent bool
	// pendingDisconnect：登记之后、绑定连接之前被要求断开（Take / TakeAll 摘掉了登记，c 还空着）；
	// bind 时立刻关。
	pendingDisconnect bool
	closeRecv         bool
	srcDone           bool
	finished          bool
	closeCode         int
	closeTimer        *time.Timer
	endTimer          *time.Timer

	bytesUp   atomic.Int64
	bytesDown atomic.Int64
}

func (ec *edgeConn) stream() *tunnel.Stream {
	ec.mu.Lock()
	defer ec.mu.Unlock()
	return ec.s
}

func (ec *edgeConn) isFinished() bool {
	ec.mu.Lock()
	defer ec.mu.Unlock()
	return ec.finished
}

// conn 取连接（Adopt 返回之前为空）。
func (ec *edgeConn) conn() netpoll.Conn {
	ec.mu.Lock()
	defer ec.mu.Unlock()
	return ec.c
}

// bind 记下连接：netpoll 的回调可能抢在 Adopt 返回之前到达。
func (ec *edgeConn) bind(c netpoll.Conn) {
	ec.mu.Lock()
	closeNow := false
	if ec.c == nil {
		ec.c = c
		closeNow = ec.pendingDisconnect
	}
	ec.mu.Unlock()
	if closeNow {
		c.Close()
	}
}

// maxEarly 是流接上之前最多暂存的上行字节。
const maxEarly = 4 << 20

// attach 把连接接上隧道流，并按序补发流接上之前客户端抢先发来的字节。
// 补发期间后到的读也进 early，由这里一并发完，所以顺序不会乱；Send 不在锁里调。
func (ec *edgeConn) attach(s *tunnel.Stream) {
	ec.mu.Lock()
	if ec.s != nil {
		ec.mu.Unlock()
		return
	}
	if ec.finished {
		// 连接在流接上之前就没了（OnClose 已跑过、没有流可重置）：这条流不能留在流表里。
		ec.mu.Unlock()
		s.Abort()
		return
	}
	ec.s = s
	ec.attaching = true
	for {
		early := ec.early
		ec.early = nil
		if len(early) == 0 {
			ec.attaching = false
			ec.mu.Unlock()
			return
		}
		c := ec.c
		ec.mu.Unlock()
		if !s.Send(early) && c != nil {
			c.Pause()
			if !s.Parked() {
				c.Resume()
			}
		}
		ec.mu.Lock()
	}
}

// Disconnect 实现 Handle：立即断开（撤销源或访客、关闭服务时）。
// 连接还没绑定时（登记到绑定之间的窗口）只记一笔，bind 时立即关掉。
func (ec *edgeConn) Disconnect() {
	ec.mu.Lock()
	c := ec.c
	if c == nil {
		ec.pendingDisconnect = true
	}
	ec.mu.Unlock()
	if c != nil {
		c.Close()
	}
}

// ------------------------------------------------------------ netpoll.Handler

// maxPartialRetain 是半帧缓冲原地压缩后最多保留的容量；超过且剩余字节远小于容量时缩回，
// 避免一次大帧把超大底层数组长期挂在连接上。
const maxPartialRetain = 64 << 10

// OnRead 解析客户端帧。p 在返回后会被复用，所以跨读的半帧要拷贝。
func (ec *edgeConn) OnRead(c netpoll.Conn, p []byte) {
	ec.bind(c)
	if ec.broken {
		return
	}
	fromPartial := len(ec.partial) > 0
	data := p
	if fromPartial {
		ec.partial = append(ec.partial, p...)
		data = ec.partial
	}
	off := 0
	for off < len(data) {
		f, used, ferr := parseClientFrame(data[off:], protocol.MaxFrameBytes)
		if ferr != nil {
			ec.partial, ec.broken = nil, true
			ec.protocolError(ferr.code, ferr.reason)
			return
		}
		if used == 0 {
			break
		}
		off += used
		ec.frame(c, f)
		if ec.broken {
			ec.partial = nil
			return
		}
	}
	if rest := data[off:]; len(rest) > 0 {
		// 还有没收齐的帧：字节在到就说明对端活着（弱网上传一个近 1 MiB 的帧可以超过 WSIdle）。
		// 但半个 PING 不算：与整帧的 PING 一样，光发 PING 不能一直赖着。
		if rest[0]&0x0f != opPing {
			ec.lastSeen.Store(time.Now().UnixMilli())
		}
		if fromPartial {
			if off > 0 {
				if cap(ec.partial) > maxPartialRetain && len(rest) <= cap(ec.partial)/4 {
					ec.partial = append(make([]byte, 0, max(4096, len(rest)*2)), rest...)
				} else {
					copy(ec.partial, rest)
					ec.partial = ec.partial[:len(rest)]
				}
			}
			// off == 0 时 rest 即 ec.partial 本身，直接复用底层切片，下次 append 几何扩容，避免 O(N²) 拷贝。
		} else {
			ec.partial = append(make([]byte, 0, max(4096, len(rest)*2)), rest...)
		}
	} else {
		ec.partial = nil
	}
}

func (ec *edgeConn) frame(c netpoll.Conn, f clientFrame) {
	// 活性只看数据、关闭帧与对我方 ping 的 PONG：客户端自己发的 PING 不算（否则光发 PING 就能一直赖着）。
	if f.Op != opPing {
		ec.lastSeen.Store(time.Now().UnixMilli())
	}
	switch f.Op {
	case opContinuation:
		if !ec.inFrag {
			ec.broken = true
			ec.protocolError(closeProtocolError, "没有可续的分片")
			return
		}
		ec.inFrag = !f.Fin
		ec.upstream(c, f.Payload)
	case opBinary:
		if ec.inFrag {
			ec.broken = true
			ec.protocolError(closeProtocolError, "分片没结束就开始新消息")
			return
		}
		ec.inFrag = !f.Fin
		ec.upstream(c, f.Payload)
	case opText:
		if ec.inFrag {
			ec.broken = true
			ec.protocolError(closeProtocolError, "分片没结束就开始新消息")
			return
		}
		ec.inFrag = !f.Fin
		// 只收二进制：文本消息以 4400 关闭并重置流。
		if s := ec.stream(); s != nil {
			s.Abort()
		}
		ec.closeGracefully(int(protocol.CloseBadFrame), "binary_only")
	case opClose:
		ec.onCloseFrame(c, f.Payload)
	case opPing:
		if ec.pings.Add(1) > maxPingsPerRound {
			ec.broken = true
			ec.protocolError(closePolicyViolation, "ping_flood")
			return
		}
		if len(f.Payload) == 0 {
			c.Write(pongEmptyFrame, 0)
		} else {
			h := writeServerHeader(&ec.upHdr, opPong, len(f.Payload))
			c.WriteParts(ec.upHdr[:h], f.Payload, 0)
		}
	case opPong:
	}
}

// upstream 把客户端的载荷发给源；没有信用就停读，等 Resume。
func (ec *edgeConn) upstream(c netpoll.Conn, payload []byte) {
	if len(payload) == 0 {
		return
	}
	ec.mu.Lock()
	s := ec.s
	if s == nil || ec.attaching {
		if len(ec.early)+len(payload) > maxEarly {
			ec.mu.Unlock()
			ec.broken = true
			ec.closeGracefully(closeTooBig, "early_data_too_large")
			return
		}
		ec.early = append(ec.early, payload...)
		ec.mu.Unlock()
		ec.bytesUp.Add(int64(len(payload)))
		return
	}
	ec.mu.Unlock()
	ec.bytesUp.Add(int64(len(payload)))
	if s.Send(payload) {
		return
	}
	c.Pause()
	// Resume 可能抢在 Pause 之前到达：停读之后再查一次。
	if !s.Parked() {
		c.Resume()
	}
}

// onCloseFrame：客户端正常关闭 → 挂着的上行发完后发 END；回关闭帧后等对端断开。
func (ec *edgeConn) onCloseFrame(c netpoll.Conn, payload []byte) {
	code, bad := parseClose(payload)
	if bad != nil {
		ec.broken = true
		ec.protocolError(bad.code, bad.reason)
		return
	}
	ec.mu.Lock()
	if ec.closeRecv {
		ec.mu.Unlock()
		return
	}
	ec.closeRecv = true
	if ec.closeCode == 0 {
		ec.closeCode = code
	}
	sent := ec.closeSent
	ec.closeSent = true
	srcDone := ec.srcDone
	s := ec.s
	ec.mu.Unlock()
	if s != nil {
		s.End()
		if !srcDone {
			ec.armEndGrace(s)
		}
	}
	if !sent {
		if code == 1005 {
			c.Write(closeEmptyFrame, 0)
		} else {
			c.Write(serverCloseFrame(code, ""), 0)
		}
	}
	c.CloseAfterFlush(closeGrace)
}

func (ec *edgeConn) stopEndTimerLocked() {
	if ec.endTimer != nil {
		ec.endTimer.Stop()
		ec.endTimer = nil
	}
}

// armEndGrace：客户端已关，源 5 秒不回 END 就重置。
func (ec *edgeConn) armEndGrace(s *tunnel.Stream) {
	ec.mu.Lock()
	defer ec.mu.Unlock()
	if ec.endTimer != nil || ec.finished {
		return
	}
	ec.endTimer = time.AfterFunc(endGrace, func() {
		ec.mu.Lock()
		done := ec.srcDone
		ec.mu.Unlock()
		if !done {
			s.Abort()
		}
	})
}

// protocolError：客户端帧不合法，重置流、发关闭帧。
func (ec *edgeConn) protocolError(code int, reason string) {
	if s := ec.stream(); s != nil {
		s.Abort()
	}
	ec.closeGracefully(code, reason)
}

// closeGracefully 发关闭帧，等对端回关闭帧；超时强断。
func (ec *edgeConn) closeGracefully(code int, reason string) {
	ec.mu.Lock()
	if ec.closeSent || ec.finished {
		ec.mu.Unlock()
		return
	}
	ec.closeSent = true
	if ec.closeCode == 0 {
		ec.closeCode = code
	}
	c := ec.c
	ec.closeTimer = time.AfterFunc(closeGrace, func() { c.Close() })
	ec.mu.Unlock()
	if !c.Write(serverCloseFrame(code, reason), 0) {
		c.Close()
	}
}

// OnSent：字节真正交给内核之后才补信用。
func (ec *edgeConn) OnSent(c netpoll.Conn, ack int) {
	ec.bind(c)
	if s := ec.stream(); s != nil {
		s.Consumed(ack)
	}
}

// OnClose：连接已断。没收到关闭帧就断了 → 重置流；收尾记日志、还并发名额。
func (ec *edgeConn) OnClose(c netpoll.Conn, cerr error) {
	ec.bind(c)
	ec.mu.Lock()
	if ec.finished {
		ec.mu.Unlock()
		return
	}
	ec.finished = true
	recv := ec.closeRecv
	s := ec.s
	code := ec.closeCode
	if ec.closeTimer != nil {
		ec.closeTimer.Stop()
		ec.closeTimer = nil
	}
	ec.stopEndTimerLocked()
	ec.early = nil
	ec.mu.Unlock()
	if !recv && s != nil {
		s.Abort() // 掉线：RST clientGone
	}
	if code == 0 {
		code = 1006
	}
	e := ec.e
	if errors.Is(cerr, netpoll.ErrQueueOverflow) {
		// 客户端不读 socket，写队列超限被断开（#191）。
		e.o.Log.Warn("客户端读得太慢，写队列超限，断开",
			obs.SourceID(ec.sourceID), obs.Kind("e2e"), obs.Reason(dropWriteQueueOverflow))
		if e.o.Metrics != nil {
			e.o.Metrics.EdgeDropped(dropWriteQueueOverflow)
		}
	}
	e.wheel.remove(ec)
	e.policy.Untrack(ec)
	// 还名额可能做网络 I/O：投递给工作协程，不占住 epoll 循环。
	e.policy.ReleaseUpgradeAsync(ec.subject, ec.release)
	var id uint32
	if s != nil {
		id = s.ID()
	}
	e.o.Log.Info("端到端通道结束",
		obs.SourceID(ec.sourceID), obs.StreamID(id), obs.Kind("e2e"),
		obs.BytesIn(ec.bytesUp.Load()), obs.BytesOut(ec.bytesDown.Load()),
		obs.DurationMs(time.Since(ec.started).Milliseconds()), obs.Code(code))
}

// ------------------------------------------------------------ tunnel.Sink

// Data：源 → 客户端，每块一条二进制消息。
func (ec *edgeConn) Data(s *tunnel.Stream, p []byte) {
	ec.attach(s)
	ec.mu.Lock()
	skip := ec.closeSent || ec.finished
	c := ec.c
	ec.mu.Unlock()
	if skip {
		s.Consumed(len(p))
		return
	}
	ec.bytesDown.Add(int64(len(p)))
	h := writeServerHeader(&ec.downHdr, opBinary, len(p))
	if !c.WriteParts(ec.downHdr[:h], p, len(p)) {
		s.Consumed(len(p))
	}
}

// End：源 END → 1000。
func (ec *edgeConn) End(s *tunnel.Stream) {
	ec.attach(s)
	ec.mu.Lock()
	ec.srcDone = true
	ec.stopEndTimerLocked()
	ec.mu.Unlock()
	ec.closeGracefully(int(protocol.CloseNormal), "")
}

// Reset：源 RST 或隧道没了 → 4404。经节点间连接转发、持有节点答 refused（源没报 e2e）时，
// 原因与本地判定一致：e2e_unsupported。
func (ec *edgeConn) Reset(s *tunnel.Stream, code protocol.RstCode) {
	ec.attach(s)
	ec.mu.Lock()
	ec.srcDone = true
	ec.stopEndTimerLocked()
	ec.mu.Unlock()
	reason := "source_offline"
	if code == protocol.RstRefused && s.Link() != "" {
		reason = "e2e_unsupported"
	}
	ec.closeGracefully(int(protocol.CloseSourceOffline), reason)
}

// Resume：上行挂起的字节发完了，恢复读客户端。
func (ec *edgeConn) Resume(*tunnel.Stream) {
	if c := ec.conn(); c != nil {
		c.Resume()
	}
}

// tick 是 ping 轮的一次访问：空闲超时就断开，否则发 ping。
func (ec *edgeConn) tick(nowMs int64, idle time.Duration) {
	c := ec.conn()
	if c == nil {
		return
	}
	if nowMs-ec.lastSeen.Load() >= idle.Milliseconds() {
		c.Close()
		return
	}
	ec.pings.Store(0)
	c.Write(pingFrame, 0)
}
