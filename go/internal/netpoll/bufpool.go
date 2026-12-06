package netpoll

import "sync"

// 写队列分级缓冲池：用于 WriteParts 需要拷贝排队（拥塞或每连接协程）时的帧缓冲，
// 写出或连接关闭后立即归还，避免下行热路径每帧堆分配。
const (
	writeBufTiny   = 512
	writeBufSmall  = 4<<10 + 16
	writeBufMedium = 16<<10 + 16
	writeBufLarge  = 64<<10 + 16
)

var (
	tinyWritePool   = sync.Pool{New: func() any { return &writeBuf{buf: make([]byte, writeBufTiny)} }}
	smallWritePool  = sync.Pool{New: func() any { return &writeBuf{buf: make([]byte, writeBufSmall)} }}
	mediumWritePool = sync.Pool{New: func() any { return &writeBuf{buf: make([]byte, writeBufMedium)} }}
	largeWritePool  = sync.Pool{New: func() any { return &writeBuf{buf: make([]byte, writeBufLarge)} }}
)

type writeBuf struct {
	buf  []byte
	pool *sync.Pool
}

func getWriteBuf(need int) (*writeBuf, []byte) {
	var pool *sync.Pool
	switch {
	case need <= writeBufTiny:
		pool = &tinyWritePool
	case need <= writeBufSmall:
		pool = &smallWritePool
	case need <= writeBufMedium:
		pool = &mediumWritePool
	case need <= writeBufLarge:
		pool = &largeWritePool
	default:
		return nil, make([]byte, need)
	}
	wb := pool.Get().(*writeBuf)
	wb.pool = pool
	return wb, wb.buf[:need]
}

func (wb *writeBuf) put() {
	if wb != nil {
		wb.pool.Put(wb)
	}
}

// outItem 是写队列里的一项：pb 非空表示 buf 来自缓冲池，写完或丢弃时必须归还。
type outItem struct {
	buf []byte
	pb  *writeBuf
}
