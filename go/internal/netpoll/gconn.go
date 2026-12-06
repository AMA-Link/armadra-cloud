package netpoll

import (
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const gReadBuf = 32 << 10

// gconn 是每连接两个协程的实现：非 Linux 平台与非 TCP 连接用。
type gconn struct {
	nc net.Conn
	h  Handler

	mu      sync.Mutex
	wake    *sync.Cond // 写协程等队列
	rwake   *sync.Cond // 读协程等恢复
	out     []outItem
	acks    []int
	ctlQ    ctlBytes
	paused  bool
	closing bool
	closed  bool
	timer   *time.Timer
	once    sync.Once
	err     error
	count   *atomic.Int64
}

func newGConn(nc net.Conn, h Handler, count *atomic.Int64) *gconn {
	c := &gconn{nc: nc, h: h, count: count}
	c.wake = sync.NewCond(&c.mu)
	c.rwake = sync.NewCond(&c.mu)
	count.Add(1)
	go c.readLoop()
	go c.writeLoop()
	return c
}

func (c *gconn) RemoteAddr() string { return c.nc.RemoteAddr().String() }

func (c *gconn) readLoop() {
	buf := make([]byte, gReadBuf)
	for {
		c.mu.Lock()
		for c.paused && !c.closed {
			c.rwake.Wait()
		}
		closed := c.closed
		c.mu.Unlock()
		if closed {
			return
		}
		n, err := c.nc.Read(buf)
		if n > 0 {
			c.h.OnRead(c, buf[:n])
		}
		if err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			c.shutdown(err)
			return
		}
	}
}

func (c *gconn) writeLoop() {
	for {
		c.mu.Lock()
		for len(c.out) == 0 && !c.closed {
			if c.closing {
				c.mu.Unlock()
				c.shutdown(nil)
				return
			}
			c.wake.Wait()
		}
		if c.closed {
			c.mu.Unlock()
			return
		}
		item := c.out[0]
		// 在释放锁前摘走池化缓冲所有权：即便写期间 shutdown 清空队列，也不会与本次 Write 竞争归还。
		c.out[0].pb = nil
		ack := c.acks[0]
		c.mu.Unlock()
		_, err := c.nc.Write(item.buf)
		item.pb.put()
		if err != nil {
			c.shutdown(err)
			return
		}
		c.mu.Lock()
		// 只有这个协程亲手出队的帧才由它报 ack；连接已关时 shutdown 已把它记成丢弃并报过了。
		report := false
		if !c.closed && len(c.out) > 0 {
			c.ctlQ.sub(len(c.out[0].buf), c.acks[0])
			c.out[0] = outItem{}
			c.out, c.acks = c.out[1:], c.acks[1:]
			if len(c.out) == 0 {
				c.out, c.acks = nil, nil
			}
			report = true
		}
		c.mu.Unlock()
		if report && ack > 0 {
			c.h.OnSent(c, ack)
		}
	}
}

func (c *gconn) Write(b []byte, ack int) bool {
	return c.enqueue(outItem{buf: b}, ack)
}

func (c *gconn) WriteParts(hdr, payload []byte, ack int) bool {
	total := len(hdr) + len(payload)
	pb, buf := getWriteBuf(total)
	copy(buf, hdr)
	copy(buf[len(hdr):], payload)
	return c.enqueue(outItem{buf: buf, pb: pb}, ack)
}

func (c *gconn) enqueue(item outItem, ack int) bool {
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		item.pb.put()
		return false
	}
	c.out = append(c.out, item)
	c.acks = append(c.acks, ack)
	if c.ctlQ.add(len(item.buf), ack) {
		c.mu.Unlock()
		// 对端读得太慢：整条队列（含这一帧，ack 经 OnSent 报告）作废，断开。
		c.shutdown(ErrQueueOverflow)
		return true
	}
	c.wake.Signal()
	c.mu.Unlock()
	return true
}

func (c *gconn) Pause() {
	c.mu.Lock()
	c.paused = true
	c.mu.Unlock()
}

func (c *gconn) Resume() {
	c.mu.Lock()
	c.paused = false
	c.rwake.Signal()
	c.mu.Unlock()
}

func (c *gconn) Close() { c.shutdown(nil) }

func (c *gconn) CloseAfterFlush(timeout time.Duration) {
	c.mu.Lock()
	if c.closed || c.closing {
		c.mu.Unlock()
		return
	}
	c.closing = true
	empty := len(c.out) == 0
	if !empty {
		c.timer = time.AfterFunc(timeout, func() { c.shutdown(nil) })
	}
	c.wake.Signal()
	c.mu.Unlock()
	if empty {
		c.shutdown(nil)
	}
}

// shutdown 关连接：丢掉没写出的帧并经 OnSent 报告，再通知 OnClose（恰好一次）。
func (c *gconn) shutdown(err error) {
	c.once.Do(func() {
		c.mu.Lock()
		c.closed = true
		dropped := 0
		for _, a := range c.acks {
			dropped += a
		}
		for i := range c.out {
			c.out[i].pb.put()
			c.out[i] = outItem{}
		}
		c.out, c.acks, c.ctlQ = nil, nil, 0
		if c.timer != nil {
			c.timer.Stop()
		}
		c.err = err
		c.wake.Broadcast()
		c.rwake.Broadcast()
		c.mu.Unlock()
		_ = c.nc.Close()
		c.count.Add(-1)
		if dropped > 0 {
			c.h.OnSent(c, dropped)
		}
		c.h.OnClose(c, err)
	})
}
