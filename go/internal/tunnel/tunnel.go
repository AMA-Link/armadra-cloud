// Package tunnel 是中继的隧道层：`/t/v1` 握手、隧道表、流与信用、心跳、GOAWAY。
//
// 与 已删除的 TypeScript 版 packages/relay-kernel 的 tunnel/ 逐项对应：
//
//   - Tunnel 是 ready 之后的一条隧道（tunnel.ts + stream.ts 的 StreamCore）；
//   - Handshake 是四步握手状态机（handshake.ts）；
//   - Hub 是隧道表与握手装配（hub.ts）。
//
// 并发模型：每条隧道一个读协程（Hub.Serve）、一个写协程（Tunnel.writer）。写端按流轮转
// 出队，每流每轮最多一个 DATA（#57 方案 A）。信用在字节入队时扣、WINDOW 补回；
// 对客户端的字节真正交给内核之后，边缘才调 Stream.Consumed 补信用。
//
// 锁序：Tunnel.mu → 流量计量的锁。Sink 与 Hooks 的回调一律在释放 Tunnel.mu 之后调用。
package tunnel

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AMA-Link/armadra-cloud/go/internal/obs"
	"github.com/AMA-Link/armadra-cloud/go/internal/protocol"
	"github.com/AMA-Link/armadra-cloud/go/internal/protocol/gen"
	"github.com/AMA-Link/armadra-cloud/go/internal/traffic"
)

// Config 是一条隧道的限制，缺省取协议值；测试用小窗口与短心跳覆盖。
type Config struct {
	MaxStreams      int
	StreamWindow    int
	TunnelWindow    int
	MaxDataChunk    int
	Heartbeat       time.Duration
	HeartbeatMisses int
	GoawayGrace     time.Duration
	// MaxCtlQueue 是写端控制帧队列的硬上限（OPEN / WINDOW / RST / PING / PONG / GOAWAY）。
	// 对端只要读得慢又不停发 PING，队列就能无限积压；超过上限整条队列丢掉、隧道以
	// CloseLimitReached 关闭。0 取 DefaultMaxCtlQueue。
	MaxCtlQueue int
}

// DefaultMaxCtlQueue 是控制帧队列的缺省上限：满流时 OPEN、两条 WINDOW、RST 各一，再留裕量。
const DefaultMaxCtlQueue = 4096

// ReasonCtlQueueOverflow 是控制帧队列超限关隧道时的关闭原因。
const ReasonCtlQueueOverflow = "ctl_queue_overflow"

// DefaultConfig 返回协议规定的限制。
func DefaultConfig() Config {
	return Config{
		MaxStreams:      protocol.MaxStreams,
		StreamWindow:    protocol.StreamWindow,
		TunnelWindow:    protocol.TunnelWindow,
		MaxDataChunk:    protocol.MaxDataChunk,
		Heartbeat:       time.Duration(protocol.HeartbeatMs) * time.Millisecond,
		HeartbeatMisses: protocol.HeartbeatMisses,
		GoawayGrace:     time.Duration(protocol.GoawayGraceMs) * time.Millisecond,
		MaxCtlQueue:     DefaultMaxCtlQueue,
	}
}

// State 是隧道状态：open → draining → closed。
type State int

// 隧道状态。
const (
	StateOpen State = iota
	StateDraining
	StateClosed
)

func (s State) String() string {
	switch s {
	case StateOpen:
		return "open"
	case StateDraining:
		return "draining"
	}
	return "closed"
}

// Transport 是隧道的传输层（一条 WebSocket）。Send 只会被写协程串行调用。
type Transport interface {
	// Send 发一条二进制消息。返回后不得再引用 frame（隧道会复用块里的帧头位置）。
	Send(frame []byte) error
	// Close 正常关闭（发关闭帧）。
	Close(code protocol.CloseCode, reason string)
	// Terminate 立即断开（心跳超时）。
	Terminate()
}

// CloseInfo 描述隧道为什么关闭。
type CloseInfo struct {
	Code   protocol.CloseCode
	Reason string
	// Replaced 为真表示被同源的新隧道替换（不该再删路由、发下线事件）。
	Replaced bool
}

// Hooks 是隧道对宿主的通知；全部可选，在释放隧道锁之后调用。
type Hooks struct {
	// OnPong 收到 PONG（路由续期）。
	OnPong func()
	// OnPeerGoaway 对端发来 GOAWAY：不再给它开新流。
	OnPeerGoaway func(reason string)
	OnClose      func(CloseInfo)
	// OnHeartbeatMiss 心跳超时断开前调用。
	OnHeartbeatMiss func()
	// OnBytes 载荷字节计数：ToSource 是中继到源，ToClient 是源到中继。
	OnBytes func(d obs.Direction, n int)
}

// Sink 接住一条流的下行事件，由边缘实现。三个方法都在隧道的读协程里串行调用
// （隧道关闭时的 Reset 例外，可能来自别的协程），所以实现必须自己加锁，且不能阻塞。
type Sink interface {
	// Data 是源发来的一块载荷；p 只在调用期间有效，要留就拷贝。
	// 字节真正交给客户端之后，调用方要调 Stream.Consumed 补信用。
	Data(s *Stream, p []byte)
	// End 是源发了 END。
	End(s *Stream)
	// Reset 是源发了 RST，或隧道关闭了（RstSourceGone）。流已从流表摘掉。
	Reset(s *Stream, code protocol.RstCode)
	// Resume 表示之前 Send 返回 false 挂起的上行字节已全部发出，可以继续读客户端。
	Resume(s *Stream)
}

// UnavailableError 表示隧道不能再开流。
type UnavailableError struct {
	// Reason 取 "draining"、"closed"、"max_streams"。
	Reason string
}

func (e *UnavailableError) Error() string { return "隧道不可用：" + e.Reason }

// Reason 取值。
const (
	ReasonDraining   = "draining"
	ReasonClosed     = "closed"
	ReasonMaxStreams = "max_streams"
)

// Tunnel 是 ready 之后的一条隧道。只有中继发 OPEN；对端发来的 OPEN 答 RST protocol。
//
// 节点间转发（SaaS）的出向连接也是一条 Tunnel：本节点是开流方，对端是持有隧道的节点；
// 它没有 sourceID，Link 答对端节点名。
type Tunnel struct {
	id          string
	sourceID    string
	link        string
	coreVersion string
	capsMu      sync.RWMutex
	caps        map[string]struct{}

	cfg   Config
	tr    Transport
	hooks Hooks

	missed atomic.Int32
	wake   chan struct{}
	// done 在进入 closed 状态时关闭（写协程据此收尾）；finished 在关闭帧发出之后关闭。
	done     chan struct{}
	finished chan struct{}

	mu            sync.Mutex
	state         State
	replaced      bool
	started       bool
	writing       bool
	closeReq      bool
	closeCode     protocol.CloseCode
	closeReason   string
	goawayCode    protocol.CloseCode
	graceTimer    *time.Timer
	streams       map[uint32]*Stream
	nextID        uint32
	sendCredit    int
	recvRemaining int
	recvUnacked   int
	ctl           [][]byte
	// pongAt 是 ctl 里待发 PONG 的下标（-1 没有）：再来 PING 只替换它，不再追加（RFC 6455 §5.5.3）。
	pongAt int
	// ctlOverflow 为真表示控制帧队列超过上限、已整条丢掉，等着关隧道。
	ctlOverflow bool
	sched       Sched[*Stream] // 写端的公平调度（sched.go）
	parked      []*Stream
	// tails 是已摘出流表、出队列还没写空的流数（两端都已 END，尾巴 DATA 与 END 待写）。
	// 排空要等它归零才发关闭帧，否则尾巴被丢掉（#138）。
	tails int
}

// New 建一条隧道。写协程与心跳到 Start 才开始。
func New(id, sourceID, coreVersion string, tr Transport, cfg Config, hooks Hooks) *Tunnel {
	if cfg.MaxCtlQueue <= 0 {
		cfg.MaxCtlQueue = DefaultMaxCtlQueue
	}
	return &Tunnel{
		pongAt:        -1,
		id:            id,
		sourceID:      sourceID,
		coreVersion:   coreVersion,
		caps:          map[string]struct{}{},
		cfg:           cfg,
		tr:            tr,
		hooks:         hooks,
		wake:          make(chan struct{}, 1),
		done:          make(chan struct{}),
		finished:      make(chan struct{}),
		goawayCode:    protocol.CloseTunnelGoaway,
		streams:       map[uint32]*Stream{},
		nextID:        1,
		sendCredit:    cfg.TunnelWindow,
		recvRemaining: cfg.TunnelWindow,
	}
}

// ID 是隧道 ID。
func (t *Tunnel) ID() string { return t.id }

// SourceID 是隧道属于的源（节点间连接为空串）。
func (t *Tunnel) SourceID() string { return t.sourceID }

// SetLink 标明这是到节点 peer 的节点间连接（Start 之前调）。
func (t *Tunnel) SetLink(peer string) { t.link = peer }

// Link 是节点间连接的对端节点名；源的隧道答空串。
func (t *Tunnel) Link() string { return t.link }

// CoreVersion 是源在 hello 里报的版本。
func (t *Tunnel) CoreVersion() string { return t.coreVersion }

// SetCapabilities 记下源在 hello.capabilities 里报的项（握手就绪时由 Hub 填）。
func (t *Tunnel) SetCapabilities(list []string) {
	t.capsMu.Lock()
	defer t.capsMu.Unlock()
	t.caps = make(map[string]struct{}, len(list))
	for _, c := range list {
		t.caps[c] = struct{}{}
	}
}

// HasCapability 源是否报过这一项。
func (t *Tunnel) HasCapability(name string) bool {
	t.capsMu.RLock()
	defer t.capsMu.RUnlock()
	_, ok := t.caps[name]
	return ok
}

// State 是当前状态。
func (t *Tunnel) State() State {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state
}

// Replaced 是否被同源的新隧道替换。
func (t *Tunnel) Replaced() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.replaced
}

// StreamCount 是流表里的流数。
func (t *Tunnel) StreamCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.streams)
}

// PendingBytes 是还没写进传输层的上行载荷字节：挂着等信用的，加已扣信用、排在出队列里的。
func (t *Tunnel) PendingBytes() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	n := 0
	for _, s := range t.streams {
		n += s.pendingBytes + s.outN
	}
	return n
}

// Accepting 能否再开流（open 状态）。
func (t *Tunnel) Accepting() bool { return t.State() == StateOpen }

// Closed 在隧道关闭、关闭帧已交给传输层之后关闭。
func (t *Tunnel) Closed() <-chan struct{} { return t.finished }

// Start 开始写协程与心跳。
func (t *Tunnel) Start() {
	t.mu.Lock()
	if t.started || t.state == StateClosed {
		t.mu.Unlock()
		return
	}
	t.started = true
	t.mu.Unlock()
	go t.writer()
}

// ------------------------------------------------------------ 开流与收帧

// OpenStream 为一条边缘连接开流：发 OPEN。不在 open 状态、满流时返回 *UnavailableError。
// counter 非 nil 时，这条流两个方向的 DATA 载荷记到它上面（流量统计）。
func (t *Tunnel) OpenStream(open *gen.OpenPayload, sink Sink, counter *traffic.Counter) (*Stream, error) {
	t.mu.Lock()
	if t.state != StateOpen {
		reason := ReasonClosed
		if t.state == StateDraining {
			reason = ReasonDraining
		}
		t.mu.Unlock()
		return nil, &UnavailableError{Reason: reason}
	}
	if len(t.streams) >= t.cfg.MaxStreams {
		t.mu.Unlock()
		return nil, &UnavailableError{Reason: ReasonMaxStreams}
	}
	id := t.nextID
	frame, err := protocol.Encode(protocol.Frame{Type: protocol.FrameOpen, StreamID: id, Open: open})
	if err != nil {
		t.mu.Unlock()
		return nil, err
	}
	t.nextID++
	s := &Stream{
		t:             t,
		id:            id,
		sink:          sink,
		counter:       counter,
		sendCredit:    t.cfg.StreamWindow,
		recvRemaining: t.cfg.StreamWindow,
	}
	t.streams[id] = s
	t.queueCtlLocked(frame)
	t.mu.Unlock()
	t.closeIfOverflow()
	return s, nil
}

// Receive 处理收到的一条二进制消息。msg 只在调用期间有效。
func (t *Tunnel) Receive(msg []byte) {
	f, err := protocol.DecodeView(msg)
	if err != nil {
		code := protocol.CloseBadFrame
		if protocol.CodeOf(err) == protocol.ErrFrameTooLarge {
			code = protocol.CloseFrameTooLarge
		}
		t.Close(code, "bad_frame")
		return
	}
	switch f.Type {
	case protocol.FrameOpen:
		t.queueCtl(rstFrame(f.StreamID, protocol.RstProtocol))
	case protocol.FrameData:
		t.receiveData(f.StreamID, f.Data)
	case protocol.FrameEnd:
		t.receiveEnd(f.StreamID)
	case protocol.FrameRst:
		t.receiveRst(f.StreamID, f.Code)
	case protocol.FrameWindow:
		t.receiveWindow(f.StreamID, int(f.Credit))
	case protocol.FramePing:
		t.queuePong(mustEncode(protocol.Frame{Type: protocol.FramePong, Ts: f.Ts}))
	case protocol.FramePong:
		t.missed.Store(0)
		if t.hooks.OnPong != nil {
			t.hooks.OnPong()
		}
	case protocol.FrameGoaway:
		t.receiveGoaway(f.Goaway)
	}
}

func (t *Tunnel) receiveData(id uint32, p []byte) {
	n := len(p)
	t.mu.Lock()
	if t.state == StateClosed {
		t.mu.Unlock()
		return
	}
	if n > t.recvRemaining {
		t.flowViolationLocked(id)
		return
	}
	t.recvRemaining -= n
	s := t.streams[id]
	if s == nil {
		t.consumedLocked(n)
		t.mu.Unlock()
		t.countBytes(nil, obs.ToClient, n)
		return
	}
	if n > s.recvRemaining {
		t.flowViolationLocked(id)
		t.countBytes(s, obs.ToClient, n)
		return
	}
	s.recvRemaining -= n
	s.bytesIn += int64(n)
	if s.remoteEnded || s.destroyed {
		// 已经结束或本地已销毁：丢弃，但隧道级信用照样还回去。
		t.consumedLocked(n)
		t.mu.Unlock()
		t.countBytes(s, obs.ToClient, n)
		return
	}
	sink := s.sink
	t.mu.Unlock()
	t.countBytes(s, obs.ToClient, n)
	if n > 0 {
		sink.Data(s, p)
	}
}

func (t *Tunnel) countBytes(s *Stream, d obs.Direction, n int) {
	if t.hooks.OnBytes != nil {
		t.hooks.OnBytes(d, n)
	}
	if s != nil && s.counter != nil {
		s.counter.Bytes(trafficDirection(d), n)
	}
}

func trafficDirection(d obs.Direction) traffic.Direction {
	if d == obs.ToSource {
		return traffic.ToSource
	}
	return traffic.ToClient
}

func (t *Tunnel) receiveEnd(id uint32) {
	t.mu.Lock()
	s := t.streams[id]
	if s == nil || s.remoteEnded {
		t.mu.Unlock()
		return
	}
	s.remoteEnded = true
	sink := s.sink
	closeNow := t.maybeReleaseLocked(s)
	t.mu.Unlock()
	sink.End(s)
	if closeNow {
		t.closeDrained()
	}
}

func (t *Tunnel) receiveRst(id uint32, code protocol.RstCode) {
	t.mu.Lock()
	s := t.streams[id]
	if s == nil {
		t.mu.Unlock()
		return
	}
	s.peerReset = true
	resume, refunded := t.destroyStreamLocked(s)
	sink := s.sink
	closeNow := t.releaseLocked(s)
	t.mu.Unlock()
	if refunded {
		t.signal()
	}
	sink.Reset(s, code)
	if closeNow || refunded {
		t.closeDrained()
	}
	for _, p := range resume {
		p.sink.Resume(p)
	}
}

func (t *Tunnel) receiveWindow(id uint32, credit int) {
	var resume []*Stream
	t.mu.Lock()
	if t.state == StateClosed {
		t.mu.Unlock()
		return
	}
	if id == 0 {
		t.sendCredit += credit
		resume = t.flushParkedLocked()
	} else if s := t.streams[id]; s != nil {
		s.sendCredit += credit
		if len(s.pending) > 0 && t.flushPendingLocked(s) {
			resume = append(resume, s)
		}
	}
	t.mu.Unlock()
	t.signal()
	t.closeDrained()
	for _, s := range resume {
		s.sink.Resume(s)
	}
}

func (t *Tunnel) receiveGoaway(g *gen.GoawayPayload) {
	t.mu.Lock()
	if t.state != StateOpen {
		t.mu.Unlock()
		return
	}
	t.state = StateDraining
	t.armGraceLocked(time.Duration(g.GraceMs) * time.Millisecond)
	drained := t.drainedLocked()
	t.mu.Unlock()
	if t.hooks.OnPeerGoaway != nil {
		t.hooks.OnPeerGoaway(g.Reason)
	}
	if drained {
		t.closeDrained()
	}
}

// ------------------------------------------------------------ GOAWAY 与关闭

// DefaultGrace 让 Goaway 取配置的宽限期。
const DefaultGrace time.Duration = -1

// Goaway 发 GOAWAY，不再开新流；旧流自然结束后（或 grace 到了）关闭：
// replaced 用 4491，其余 4492。grace 为 DefaultGrace 时取配置的宽限期，为 0 立即强关。
func (t *Tunnel) Goaway(reason string, grace time.Duration) {
	if grace < 0 {
		grace = t.cfg.GoawayGrace
	}
	t.mu.Lock()
	if t.state == StateClosed {
		t.mu.Unlock()
		return
	}
	if reason == "replaced" {
		t.replaced = true
		t.goawayCode = protocol.CloseTunnelReplaced
	}
	if t.state == StateOpen {
		frame := mustEncode(protocol.Frame{Type: protocol.FrameGoaway, Goaway: &gen.GoawayPayload{Reason: reason, GraceMs: grace.Milliseconds()}})
		t.ctl = append(t.ctl, frame)
		t.state = StateDraining
	}
	t.armGraceLocked(grace)
	drained := t.drainedLocked()
	t.mu.Unlock()
	t.signal()
	if drained {
		t.closeDrained()
	}
}

func (t *Tunnel) armGraceLocked(grace time.Duration) {
	if t.graceTimer != nil {
		return
	}
	t.graceTimer = time.AfterFunc(grace, func() {
		t.mu.Lock()
		code := t.goawayCode
		t.mu.Unlock()
		t.Close(code, "goaway_grace")
	})
}

// drainedLocked 答排空是否已完成：流表空了，已摘表的流的尾巴也都写出去了。
// 尾巴的写出有上界：宽限到期强关，写不动时写超时按 write_failed 断开。
func (t *Tunnel) drainedLocked() bool {
	return t.state == StateDraining && len(t.streams) == 0 && t.tails == 0
}

func (t *Tunnel) closeDrained() {
	t.mu.Lock()
	ok := t.drainedLocked()
	code := t.goawayCode
	t.mu.Unlock()
	if ok {
		t.Close(code, "goaway")
	}
}

// Close 关隧道：所有流以 RstSourceGone 结束，传输层发关闭码。
func (t *Tunnel) Close(code protocol.CloseCode, reason string) {
	if !t.finish(code, reason, true) {
		return
	}
}

// TransportClosed 通知传输层已经断了（对端关闭或网络错误）。
func (t *Tunnel) TransportClosed(code protocol.CloseCode, reason string) {
	if reason == "" {
		reason = "transport_closed"
	}
	t.finish(code, reason, false)
}

// finish 把隧道置为 closed，答是否是这一次调用关的。wantClose 为真时写协程发完队列里的控制帧后再发关闭帧。
func (t *Tunnel) finish(code protocol.CloseCode, reason string, wantClose bool) bool {
	t.mu.Lock()
	if t.state == StateClosed {
		t.mu.Unlock()
		return false
	}
	t.state = StateClosed
	if t.graceTimer != nil {
		t.graceTimer.Stop()
	}
	streams := make([]*Stream, 0, len(t.streams))
	for _, s := range t.streams {
		s.peerReset = true
		s.destroyLocked() // 隧道已关，出队列里的字节不再还信用
		streams = append(streams, s)
	}
	t.streams = map[uint32]*Stream{}
	t.sched.Reset()
	t.parked = nil
	t.tails = 0 // 已摘表流的尾巴不再写出（写协程关闭时只交控制帧）
	replaced := t.replaced
	started := t.started
	// 写协程还没起来就被关（握手刚完成、Start 之前来了 kick / GOAWAY）：排队的控制帧要自己发出去，
	// 否则对端只看到关闭码，收不到 GOAWAY。
	var pending [][]byte
	if !started && wantClose {
		pending = append(pending, t.ctl...)
	}
	if wantClose {
		t.closeReq, t.closeCode, t.closeReason = true, code, reason
	}
	t.mu.Unlock()
	close(t.done)
	for _, s := range streams {
		s.sink.Reset(s, protocol.RstSourceGone)
	}
	if t.hooks.OnClose != nil {
		t.hooks.OnClose(CloseInfo{Code: code, Reason: reason, Replaced: replaced})
	}
	if !started {
		if wantClose {
			for _, frame := range pending {
				_ = t.tr.Send(frame)
			}
			t.tr.Close(code, reason)
		}
		close(t.finished)
	}
	t.signal()
	return true
}

func (t *Tunnel) flowViolationLocked(id uint32) {
	t.ctl = append(t.ctl, rstFrame(id, protocol.RstFlowControl))
	t.mu.Unlock()
	t.Close(protocol.CloseBadFrame, "flow_control")
}

// ------------------------------------------------------------ 信用

// consumedLocked 把交给消费者（或丢弃）的字节记到隧道级，累计到窗口一半时补 WINDOW(0)。
func (t *Tunnel) consumedLocked(n int) {
	if n <= 0 {
		return
	}
	t.recvUnacked += n
	if t.recvUnacked >= t.cfg.TunnelWindow/2 {
		credit := t.recvUnacked
		t.recvUnacked = 0
		t.recvRemaining += credit
		t.queueCtlLocked(windowFrame(0, credit))
	}
}

func (t *Tunnel) queueCtl(frame []byte) {
	t.mu.Lock()
	t.queueCtlLocked(frame)
	t.mu.Unlock()
	t.closeIfOverflow()
}

// queueCtlLocked 排一条控制帧。队列已到上限就整条丢掉并标记溢出：持锁的调用方释放锁后调
// closeIfOverflow 关隧道，写协程每批也兜底查一次。
func (t *Tunnel) queueCtlLocked(frame []byte) {
	if t.state == StateClosed || t.ctlOverflow {
		return
	}
	if len(t.ctl) >= t.cfg.MaxCtlQueue {
		clear(t.ctl)
		t.ctl = t.ctl[:0]
		t.pongAt = -1
		t.ctlOverflow = true
		t.signal()
		return
	}
	t.ctl = append(t.ctl, frame)
	t.signal()
}

// queuePong 排一条 PONG：队列里已有待发的 PONG 就只换成最新的（RFC 6455 §5.5.3），
// 所以对端再怎么刷 PING，队列里至多一条 PONG。
func (t *Tunnel) queuePong(frame []byte) {
	t.mu.Lock()
	if t.pongAt >= 0 && t.pongAt < len(t.ctl) {
		t.ctl[t.pongAt] = frame
		t.mu.Unlock()
		t.signal()
		return
	}
	t.queueCtlLocked(frame)
	if !t.ctlOverflow {
		t.pongAt = len(t.ctl) - 1
	}
	t.mu.Unlock()
	t.closeIfOverflow()
}

// closeIfOverflow 控制帧队列溢出过就关隧道（对端慢读还不停发控制帧，#172）。
func (t *Tunnel) closeIfOverflow() {
	t.mu.Lock()
	overflow := t.ctlOverflow && t.state != StateClosed
	t.mu.Unlock()
	if overflow {
		t.Close(protocol.CloseLimitReached, ReasonCtlQueueOverflow)
	}
}

func (t *Tunnel) signal() {
	select {
	case t.wake <- struct{}{}:
	default:
	}
}

// flushPendingLocked 按信用把挂着的上行字节切成 DATA 排进流的出队列，答是否全部排完。
func (t *Tunnel) flushPendingLocked(s *Stream) bool {
	for len(s.pending) > 0 && s.sendCredit > 0 && t.sendCredit > 0 {
		p := &s.pending[0]
		n := min(len(p.buf)-p.off, t.cfg.MaxDataChunk, s.sendCredit, t.sendCredit)
		s.sendCredit -= n
		t.sendCredit -= n
		s.bytesOut += int64(n)
		p.cb.retain()
		s.out = append(s.out, segment{cb: p.cb, buf: p.buf, off: p.off, n: n})
		s.outN += n
		s.pendingBytes -= n
		p.off += n
		if p.off == len(p.buf) {
			p.cb.release()
			s.pending[0] = pendingChunk{}
			s.pending = s.pending[1:]
		}
		t.noteSent(s, n)
	}
	t.markReadyLocked(s)
	if len(s.pending) > 0 {
		t.parkLocked(s)
		return false
	}
	s.pending = nil
	s.unparkLocked()
	if s.endAfterPending && !s.localEnded {
		s.queueEndLocked()
		t.maybeReleaseLocked(s)
	}
	return true
}

// flushParkedLocked 隧道信用补回来之后，按挂起的先后把等信用的流排进出队列，答已全部排完、该 Resume 的流。
func (t *Tunnel) flushParkedLocked() []*Stream {
	var resume []*Stream
	for _, s := range append([]*Stream(nil), t.parked...) {
		if t.sendCredit <= 0 {
			break
		}
		if t.flushPendingLocked(s) {
			resume = append(resume, s)
		}
	}
	return resume
}

// destroyStreamLocked 销毁流（隧道未关时），把它出队列里没写出的字节的隧道信用还回去（#134），
// 再叫醒因隧道信用挂起的流：答该 Resume 的流（调用方在锁外调 Sink.Resume）与是否还了信用
// （还了就要叫醒写协程、检查排空）。
func (t *Tunnel) destroyStreamLocked(s *Stream) (resume []*Stream, refunded bool) {
	dropped := s.destroyLocked()
	if dropped == 0 || t.state == StateClosed {
		return nil, false
	}
	t.sendCredit += dropped
	return t.flushParkedLocked(), true
}

func (t *Tunnel) noteSent(s *Stream, n int) {
	// 计数的锁序是 Tunnel.mu → 计量锁；OnBytes 只做原子加。
	if t.hooks.OnBytes != nil {
		t.hooks.OnBytes(obs.ToSource, n)
	}
	if s.counter != nil {
		s.counter.Bytes(traffic.ToSource, n)
	}
}

// markReadyLocked 把有数据的流排进写端的调度器。
func (t *Tunnel) markReadyLocked(s *Stream) {
	if len(s.out) == 0 || s.destroyed {
		return
	}
	t.sched.Add(s, &s.flow, s.outN)
}

func (t *Tunnel) parkLocked(s *Stream) {
	if !s.inParked {
		s.inParked = true
		t.parked = append(t.parked, s)
	}
}

// maybeReleaseLocked 两端都结束就摘出流表；答是否该检查排空。
func (t *Tunnel) maybeReleaseLocked(s *Stream) bool {
	if s.localEnded && s.remoteEnded {
		return t.releaseLocked(s)
	}
	return false
}

func (t *Tunnel) releaseLocked(s *Stream) bool {
	if t.streams[s.id] == s {
		delete(t.streams, s.id)
		if !s.destroyed && len(s.out) > 0 && !s.tail {
			s.tail = true
			t.tails++
		}
	}
	s.unparkLocked()
	return t.drainedLocked()
}

// untailLocked 已摘表的流写空（或销毁）了：不再算待写的尾巴，答排空是否就此完成。
// 隧道已关时 finish 已把 tails 清零，只清流上的标记，计数不再减。
func (t *Tunnel) untailLocked(s *Stream) bool {
	if !s.tail {
		return false
	}
	if t.state == StateClosed {
		s.tail = false
		return false
	}
	s.tail = false
	t.tails--
	return t.drainedLocked()
}

// ------------------------------------------------------------ 写协程与心跳

type writeItem struct {
	frame []byte
	cb    *chunkBuf
}

// writer 把控制帧与各流的 DATA 按轮写给传输层：每轮先写全部控制帧，再让每个有数据的流各写一帧。
func (t *Tunnel) writer() {
	defer close(t.finished)
	ticker := time.NewTicker(t.cfg.Heartbeat)
	defer ticker.Stop()
	var batch []writeItem
	for {
		var closing, drained bool
		var base uint64
		var ctlN int
		batch, base, ctlN, closing, drained = t.collect(batch[:0])
		if !closing {
			t.closeIfOverflow() // 持锁的调用方（WINDOW、RST）把队列顶爆了：这里兜底关
		}
		wrote := len(batch) > 0
		for i, item := range batch {
			err := t.tr.Send(item.frame)
			item.cb.release()
			batch[i] = writeItem{}
			if err != nil {
				for j := i + 1; j < len(batch); j++ {
					batch[j].cb.release()
					batch[j] = writeItem{}
				}
				t.finish(protocol.CloseGoingAway, "write_failed", false)
				t.tr.Terminate()
				return
			}
			if i >= ctlN {
				t.sched.NoteSent(base + uint64(i-ctlN+1))
			}
		}
		// 写完即清空切片元素，避免空闲隧道一直钉住帧缓冲。
		clear(batch)
		batch = batch[:0]
		if !wrote && cap(batch) > 256 {
			batch = nil
		}
		if drained {
			// 排空中最后一条已摘表流的尾巴已经写出：现在才发关闭帧（#138）。
			t.closeDrained()
		}
		if closing {
			t.mu.Lock()
			req, code, reason := t.closeReq, t.closeCode, t.closeReason
			t.mu.Unlock()
			if req {
				t.tr.Close(code, reason)
			}
			return
		}
		// 一直有活干时也要到点心跳，否则 PING 发不出去、路由 TTL 过期。
		select {
		case <-ticker.C:
			if !t.tick() {
				return
			}
		default:
		}
		if wrote {
			continue
		}
		select {
		case <-t.wake:
		case <-t.done:
		case <-ticker.C:
			if !t.tick() {
				return
			}
		}
	}
}

// collect 取出这一批要写的帧：先写全部控制帧，再按调度器（sched.go）给各流出帧。
// 隧道已关闭时只交出剩下的控制帧。
// 返回帧序号的基数与批头控制帧的个数，写端据此逐帧报告写出进度（Sched.NoteSent）；
// drained 为真表示这一批写出了排空中最后一条已摘表流的尾巴，写完这批就该关隧道。
func (t *Tunnel) collect(batch []writeItem) (out []writeItem, base uint64, ctlN int, closing, drained bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, f := range t.ctl {
		batch = append(batch, writeItem{frame: f})
	}
	clear(t.ctl)
	t.ctl = t.ctl[:0]
	t.pongAt = -1
	ctlN = len(batch)
	if t.state == StateClosed {
		t.writing = len(batch) > 0
		return batch, 0, ctlN, true, false
	}
	base = t.sched.Drain(WriteBudget, func(s *Stream) (int, bool) {
		if s.destroyed || len(s.out) == 0 {
			drained = t.untailLocked(s) || drained
			return -1, false
		}
		f, cb := s.popLocked()
		batch = append(batch, writeItem{frame: f, cb: cb})
		more := len(s.out) > 0
		if !more {
			s.out = nil
			drained = t.untailLocked(s) || drained
		}
		return len(f) - headroom, more
	})
	t.writing = len(batch) > 0
	return batch, base, ctlN, false, drained
}

// tick 是一次心跳：连续 HeartbeatMisses 次没回应就断开，答是否该退出写协程。
func (t *Tunnel) tick() bool {
	if t.State() == StateClosed {
		return false
	}
	if int(t.missed.Load()) >= t.cfg.HeartbeatMisses {
		if t.hooks.OnHeartbeatMiss != nil {
			t.hooks.OnHeartbeatMiss()
		}
		t.finish(protocol.CloseGoingAway, "heartbeat_timeout", false)
		t.tr.Terminate()
		return false
	}
	t.missed.Add(1)
	t.queueCtl(mustEncode(protocol.Frame{Type: protocol.FramePing, Ts: float64(time.Now().UnixMilli())}))
	return true
}

// ------------------------------------------------------------ 帧的构造

func mustEncode(f protocol.Frame) []byte {
	b, err := protocol.Encode(f)
	if err != nil {
		// 只有内部构造的合法帧会走到这里。
		panic("隧道帧编码失败：" + err.Error())
	}
	return b
}

func rstFrame(id uint32, code protocol.RstCode) []byte {
	return mustEncode(protocol.Frame{Type: protocol.FrameRst, StreamID: id, Code: code})
}

func windowFrame(id uint32, credit int) []byte {
	return mustEncode(protocol.Frame{Type: protocol.FrameWindow, StreamID: id, Credit: uint32(credit)})
}

// ErrClosed 表示流所在的隧道已关闭。
var ErrClosed = errors.New("隧道已关闭")
