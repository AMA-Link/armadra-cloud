//go:build linux

package netpoll

import (
	"io"
	"net"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	evIn   = uint32(syscall.EPOLLIN | syscall.EPOLLRDHUP)
	evOut  = uint32(syscall.EPOLLOUT)
	evDead = uint32(syscall.EPOLLHUP | syscall.EPOLLERR)

	// batch 是一批最多处理的事件数，处理完让出 P：循环唤醒的隧道写协程才能及时跑（单核时尤其要紧）。
	batch = 64
	// scratchSize 是循环共用的读暂存区。
	scratchSize = 128 << 10
	// maxWritev 是单次 writev 最多合并的队列切片数（远低于 Linux IOV_MAX=1024）。
	maxWritev = 64
	// smallStackWrite 是 WriteParts 队列为空时用栈缓冲合并成单次 syscall.Write 的上限：
	// 小帧直接栈拼一次 write 比组装 iovec 调 writev 更省开销。
	smallStackWrite = 512
)

// loop 是一个 epoll 循环。
type loop struct {
	epfd    int
	file    *os.File // 持有 epoll fd；关闭只经它，免得 finalizer 重复关一个已被复用的 fd 号
	mu      sync.RWMutex
	conns   map[int32]*econn
	scratch []byte
	iovs    [maxWritev][]byte // 单循环复用的 writev 切片表，避免 flush 堆分配
	stopped atomic.Bool
}

func newLoop() (*loop, error) {
	epfd, err := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
	if err != nil {
		return nil, err
	}
	// epoll fd 设成非阻塞，交给 Go 的 netpoller 等「可读」（嵌套 epoll）：等待时不占线程与 P。
	// 直接阻塞在 epoll_wait 上，单核时调度器要等 sysmon 才能把 P 让出去。
	if err := syscall.SetNonblock(epfd, true); err != nil {
		_ = syscall.Close(epfd)
		return nil, err
	}
	return &loop{epfd: epfd, file: os.NewFile(uintptr(epfd), "epoll"), conns: map[int32]*econn{}, scratch: make([]byte, scratchSize)}, nil
}

func (l *loop) stop() {
	// 先在锁里置位（等在途的 epoll_ctl 结束），再在锁外关文件：
	// 关文件要等循环里的 epoll_wait 回调退出，回调又要读锁，不能握着写锁等。
	l.mu.Lock()
	already := l.stopped.Swap(true)
	l.mu.Unlock()
	if already {
		return
	}
	_ = l.file.Close()
}

// ctl 是带停止保护的 epoll_ctl：stop 之后 epfd 号可能被别的文件复用，不能再对它下手。
func (l *loop) ctl(op int, fd int, ev *syscall.EpollEvent) error {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if l.stopped.Load() {
		return syscall.EBADF
	}
	return syscall.EpollCtl(l.epfd, op, fd, ev)
}

func (l *loop) add(c *econn) error {
	l.mu.Lock()
	l.conns[int32(c.fd)] = c
	l.mu.Unlock()
	c.mu.Lock()
	c.armed = evIn
	err := l.ctl(syscall.EPOLL_CTL_ADD, c.fd, &syscall.EpollEvent{Events: evIn, Fd: int32(c.fd)})
	c.mu.Unlock()
	if err != nil {
		l.mu.Lock()
		delete(l.conns, int32(c.fd))
		l.mu.Unlock()
	}
	return err
}

func (l *loop) remove(c *econn) {
	_ = l.ctl(syscall.EPOLL_CTL_DEL, c.fd, nil)
	l.mu.Lock()
	if l.conns[int32(c.fd)] == c {
		delete(l.conns, int32(c.fd))
	}
	l.mu.Unlock()
}

func (l *loop) run() {
	rc, err := l.file.SyscallConn()
	if err != nil {
		return
	}
	events := make([]syscall.EpollEvent, batch)
	for !l.stopped.Load() {
		err := rc.Read(func(uintptr) bool {
			n, err := syscall.EpollWait(l.epfd, events, 0)
			if err != nil || n <= 0 {
				return err == syscall.EINTR // 没有事件：交给 netpoller 等
			}
			l.dispatch(events[:n])
			return true
		})
		if err != nil {
			return
		}
		runtime.Gosched()
	}
}

func (l *loop) dispatch(events []syscall.EpollEvent) {
	for _, ev := range events {
		l.mu.RLock()
		c := l.conns[ev.Fd]
		l.mu.RUnlock()
		if c == nil {
			continue
		}
		if ev.Events&evOut != 0 {
			c.flush()
		}
		if ev.Events&(evIn|evDead) != 0 {
			c.onReadable(l.scratch, ev.Events)
		}
	}
}

// econn 是 epoll 上的一条连接。
type econn struct {
	fd    int
	nc    net.Conn // 持有它，fd 才不会被回收
	l     *loop
	h     Handler
	count *atomic.Int64

	mu      sync.Mutex
	closed  bool
	closing bool
	paused  bool
	armed   uint32
	out     []outItem
	ack     []int
	outOff  int
	ctlQ    ctlBytes
	timer   *time.Timer
}

func (c *econn) RemoteAddr() string { return c.nc.RemoteAddr().String() }

func (c *econn) rearmLocked() {
	if c.closed {
		return
	}
	var want uint32
	if c.paused {
		// 停读时仍关注对端关闭，免得死连接一直占着名额。
		want |= uint32(syscall.EPOLLRDHUP)
	} else {
		want |= evIn
	}
	if len(c.out) > 0 {
		want |= evOut
	}
	if want == c.armed {
		return
	}
	c.armed = want
	_ = c.l.ctl(syscall.EPOLL_CTL_MOD, c.fd, &syscall.EpollEvent{Events: want, Fd: int32(c.fd)})
}

// Write 实现 Conn：队列空时先直接写，写不完的排队并关注 EPOLLOUT。
func (c *econn) Write(b []byte, ack int) bool {
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return false
	}
	sent, broken, overflow := c.queueLocked(b, ack)
	c.mu.Unlock()
	return c.finishWrite(sent, broken, overflow, ack)
}

// WriteParts 实现 Conn：队列空时尝试直接写出（小帧栈拼 write，大帧 writev 零拷贝），
// 仅把未写完的尾部拷贝进分级缓冲池排队，返回后 hdr 与 payload 即可复用。
func (c *econn) WriteParts(hdr, payload []byte, ack int) bool {
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return false
	}
	sent, broken, overflow := c.queuePartsDirectLocked(hdr, payload, ack)
	c.mu.Unlock()
	return c.finishWrite(sent, broken, overflow, ack)
}

func (c *econn) finishWrite(sent, broken, overflow bool, ack int) bool {
	if overflow {
		// 对端读得太慢：整条队列（含这一帧，ack 经 OnSent 报告）作废，断开。
		c.closeNow(ErrQueueOverflow)
		return true
	}
	if broken {
		// 写坏了：帧已被接受，经 OnSent 报告 ack 再关连接。
		if ack > 0 {
			c.h.OnSent(c, ack)
		}
		c.closeNow(io.ErrClosedPipe)
		return true
	}
	if sent && ack > 0 {
		c.h.OnSent(c, ack)
	}
	return true
}

// queueLocked 答是否已经全部写进内核、写是否坏了、排队后是否超限。
func (c *econn) queueLocked(b []byte, ack int) (sent, broken, overflow bool) {
	if len(c.out) == 0 {
		n, err := syscall.Write(c.fd, b)
		if n == len(b) {
			return true, false, false
		}
		if err != nil && err != syscall.EAGAIN && err != syscall.EINTR {
			return false, true, false
		}
		c.outOff = max(n, 0)
	}
	c.out = append(c.out, outItem{buf: b})
	c.ack = append(c.ack, ack)
	if c.ctlQ.add(len(b), ack) {
		return false, false, true
	}
	c.rearmLocked()
	return false, false, false
}

// queuePartsDirectLocked 是 WriteParts 的生产热路径：直接调 syscall.Write / unix.Writev，
// 让栈缓冲与 2 元素 iov 数组留在栈上，避免通过函数值传参触发逃逸分析堆分配。
func (c *econn) queuePartsDirectLocked(hdr, payload []byte, ack int) (sent, broken, overflow bool) {
	total := len(hdr) + len(payload)
	if len(c.out) == 0 {
		if total == 0 {
			return true, false, false
		}
		var n int
		var err error
		switch {
		case len(hdr) == 0:
			n, err = syscall.Write(c.fd, payload)
		case len(payload) == 0:
			n, err = syscall.Write(c.fd, hdr)
		case total <= smallStackWrite:
			var stack [smallStackWrite]byte
			copy(stack[:], hdr)
			copy(stack[len(hdr):], payload)
			n, err = syscall.Write(c.fd, stack[:total])
		default:
			var vecs [2][]byte
			vecs[0] = hdr
			vecs[1] = payload
			n, err = unix.Writev(c.fd, vecs[:])
		}
		return c.enqueuePartsRemainderLocked(hdr, payload, total, n, err, ack)
	}
	return c.enqueuePartsFullLocked(hdr, payload, total, ack)
}

// queuePartsLocked 是带可注入写函数的版本，供单元测试精确验证部分写入切分。
func (c *econn) queuePartsLocked(
	hdr, payload []byte, ack int,
	write1 func(int, []byte) (int, error),
	writev func(int, [][]byte) (int, error),
) (sent, broken, overflow bool) {
	total := len(hdr) + len(payload)
	if len(c.out) == 0 {
		if total == 0 {
			return true, false, false
		}
		var n int
		var err error
		switch {
		case len(hdr) == 0:
			n, err = write1(c.fd, payload)
		case len(payload) == 0:
			n, err = write1(c.fd, hdr)
		case total <= smallStackWrite:
			var stack [smallStackWrite]byte
			copy(stack[:], hdr)
			copy(stack[len(hdr):], payload)
			n, err = write1(c.fd, stack[:total])
		default:
			var vecs [2][]byte
			vecs[0] = hdr
			vecs[1] = payload
			n, err = writev(c.fd, vecs[:])
		}
		return c.enqueuePartsRemainderLocked(hdr, payload, total, n, err, ack)
	}
	return c.enqueuePartsFullLocked(hdr, payload, total, ack)
}

func (c *econn) enqueuePartsRemainderLocked(hdr, payload []byte, total, n int, err error, ack int) (sent, broken, overflow bool) {
	if n == total {
		return true, false, false
	}
	if err != nil && err != syscall.EAGAIN && err != syscall.EINTR {
		return false, true, false
	}
	written := max(n, 0)
	rem := total - written
	pb, buf := getWriteBuf(rem)
	if written < len(hdr) {
		k := copy(buf, hdr[written:])
		copy(buf[k:], payload)
	} else {
		copy(buf, payload[written-len(hdr):])
	}
	c.out = append(c.out, outItem{buf: buf, pb: pb})
	c.ack = append(c.ack, ack)
	c.outOff = 0
	if c.ctlQ.add(len(buf), ack) {
		return false, false, true
	}
	c.rearmLocked()
	return false, false, false
}

func (c *econn) enqueuePartsFullLocked(hdr, payload []byte, total, ack int) (sent, broken, overflow bool) {
	pb, buf := getWriteBuf(total)
	copy(buf, hdr)
	copy(buf[len(hdr):], payload)
	c.out = append(c.out, outItem{buf: buf, pb: pb})
	c.ack = append(c.ack, ack)
	if c.ctlQ.add(len(buf), ack) {
		return false, false, true
	}
	c.rearmLocked()
	return false, false, false
}

// advanceLocked 按已写出的 n 字节推进写队列，归还写完的池化缓冲并汇总 ack。
func (c *econn) advanceLocked(n int) int {
	acked := 0
	for len(c.out) > 0 {
		item := c.out[0]
		rem := len(item.buf) - c.outOff
		if n < rem {
			c.outOff += n
			break
		}
		n -= rem
		acked += c.ack[0]
		c.ctlQ.sub(len(item.buf), c.ack[0])
		item.pb.put()
		c.out[0] = outItem{}
		c.out, c.ack, c.outOff = c.out[1:], c.ack[1:], 0
	}
	return acked
}

// drainLocked 排空写队列：多帧时批量合并最多 maxWritev 切片做一次 writev，减少拥塞下的系统调用次数。
func (c *econn) drainLocked(
	write1 func(int, []byte) (int, error),
	writev func(int, [][]byte) (int, error),
) (acked int, broken bool) {
	var vecBuf *[maxWritev][]byte
	if c.l != nil {
		vecBuf = &c.l.iovs
	} else {
		vecBuf = new([maxWritev][]byte)
	}
	for len(c.out) > 0 {
		var n, batchBytes int
		var err error
		if len(c.out) == 1 {
			b := c.out[0].buf[c.outOff:]
			batchBytes = len(b)
			if batchBytes == 0 {
				acked += c.advanceLocked(0)
				continue
			}
			if write1 == nil {
				n, err = syscall.Write(c.fd, b)
			} else {
				n, err = write1(c.fd, b)
			}
		} else {
			k := min(len(c.out), maxWritev)
			vecs := vecBuf[:k]
			for i := 0; i < k; i++ {
				b := c.out[i].buf
				if i == 0 && c.outOff > 0 {
					b = b[c.outOff:]
				}
				vecs[i] = b
				batchBytes += len(b)
			}
			if batchBytes == 0 {
				clear(vecs)
				acked += c.advanceLocked(0)
				continue
			}
			if writev == nil {
				n, err = unix.Writev(c.fd, vecs)
			} else {
				n, err = writev(c.fd, vecs)
			}
			clear(vecs)
		}
		if n > 0 {
			acked += c.advanceLocked(n)
		}
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			if err != syscall.EAGAIN && err != syscall.EWOULDBLOCK {
				broken = true
			}
			break
		}
		if n < batchBytes {
			// 短写且未报错：内核发送缓冲已满，等下一次 EPOLLOUT。
			break
		}
	}
	if len(c.out) == 0 {
		c.out, c.ack = nil, nil
	}
	return acked, broken
}

func (c *econn) flush() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	acked, broken := c.drainLocked(nil, nil)
	done := c.closing && len(c.out) == 0
	c.rearmLocked()
	c.mu.Unlock()
	if acked > 0 {
		c.h.OnSent(c, acked)
	}
	if broken {
		c.closeNow(io.ErrClosedPipe)
	} else if done {
		c.closeNow(nil)
	}
}

func (c *econn) Pause() {
	c.mu.Lock()
	c.paused = true
	c.rearmLocked()
	c.mu.Unlock()
}

func (c *econn) Resume() {
	c.mu.Lock()
	c.paused = false
	c.rearmLocked()
	c.mu.Unlock()
}

func (c *econn) Close() { c.closeNow(nil) }

func (c *econn) CloseAfterFlush(timeout time.Duration) {
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return
	}
	c.closing = true
	empty := len(c.out) == 0
	if !empty {
		c.timer = time.AfterFunc(timeout, func() { c.closeNow(nil) })
	}
	c.mu.Unlock()
	if empty {
		c.closeNow(nil)
	}
}

func (c *econn) onReadable(buf []byte, evs uint32) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	if c.paused {
		c.mu.Unlock()
		if evs&(evDead|uint32(syscall.EPOLLRDHUP)) != 0 {
			c.closeNow(io.ErrUnexpectedEOF)
		}
		return
	}
	n, err := syscall.Read(c.fd, buf)
	c.mu.Unlock()
	if n > 0 {
		c.h.OnRead(c, buf[:n])
		return
	}
	if err == syscall.EAGAIN || err == syscall.EINTR {
		return
	}
	if err == nil {
		err = io.ErrUnexpectedEOF // 对端关闭
	}
	c.closeNow(err)
}

func (c *econn) closeNow(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	dropped := 0
	for _, a := range c.ack {
		dropped += a
	}
	for i := range c.out {
		c.out[i].pb.put()
		c.out[i] = outItem{}
	}
	c.out, c.ack, c.outOff, c.ctlQ = nil, nil, 0, 0
	if c.timer != nil {
		c.timer.Stop()
	}
	c.l.remove(c)
	_ = c.nc.Close()
	c.mu.Unlock()
	c.count.Add(-1)
	if dropped > 0 {
		c.h.OnSent(c, dropped)
	}
	c.h.OnClose(c, err)
}
