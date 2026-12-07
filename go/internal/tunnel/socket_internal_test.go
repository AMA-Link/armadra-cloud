package tunnel

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/AMA-Link/armadra-cloud/go/internal/protocol"
)

func newWSSocketPair(t *testing.T) (srvSock *wsSocket, client *websocket.Conn) {
	t.Helper()
	gotSrv := make(chan *wsSocket, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		gotSrv <- NewSocket(c).(*wsSocket)
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	cli, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cli.Close() })

	select {
	case ws := <-gotSrv:
		t.Cleanup(ws.Terminate)
		return ws, cli
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for server WebSocket upgrade")
		return nil, nil
	}
}

func TestWSSocketReadBufferRetainAndOversizedShrink(t *testing.T) {
	ws, cli := newWSSocketPair(t)

	sendAndRead := func(t *testing.T, mt int, payload []byte) []byte {
		t.Helper()
		if err := cli.WriteMessage(mt, payload); err != nil {
			t.Fatalf("client WriteMessage(%d): %v", len(payload), err)
		}
		bin, got, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("server ReadMessage(%d): %v", len(payload), err)
		}
		wantBin := mt == websocket.BinaryMessage
		if bin != wantBin {
			t.Fatalf("binary=%v want=%v", bin, wantBin)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("payload mismatch for len=%d", len(payload))
		}
		return got
	}

	makePayload := func(n int, salt byte) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte((i*31 + i>>7) ^ int(salt))
		}
		return b
	}

	// 1) Small frame: retains 512B initial read buffer.
	sendAndRead(t, websocket.BinaryMessage, makePayload(200, 0x11))
	if ws.buf == nil || cap(ws.buf) != 512 {
		t.Fatalf("small frame: buf nil=%v cap=%d want=512", ws.buf == nil, cap(ws.buf))
	}

	// 2) Max DATA frame (64 KiB + 5B header = 65,541 B) and maxRetainReadBuf-1 (65,604 B):
	// aligned to maxRetainReadBuf (65,605 B) and retained without doubling.
	if maxRetainReadBuf != 65605 {
		t.Fatalf("unexpected maxRetainReadBuf=%d want=65605", maxRetainReadBuf)
	}
	sendAndRead(t, websocket.BinaryMessage, makePayload(protocol.MaxDataChunk+protocol.FrameHeaderBytes, 0x22))
	if ws.buf == nil || cap(ws.buf) != maxRetainReadBuf {
		t.Fatalf("max DATA frame: buf nil=%v cap=%d want=%d", ws.buf == nil, cap(ws.buf), maxRetainReadBuf)
	}
	sendAndRead(t, websocket.BinaryMessage, makePayload(maxRetainReadBuf-1, 0x23))
	if ws.buf == nil || cap(ws.buf) != maxRetainReadBuf {
		t.Fatalf("maxRetainReadBuf-1 frame: buf nil=%v cap=%d want=%d", ws.buf == nil, cap(ws.buf), maxRetainReadBuf)
	}

	// 3) Oversized burst (65,606 B = maxRetainReadBuf + 1): delivered intact, s.buf shrunk back to nil.
	sendAndRead(t, websocket.BinaryMessage, makePayload(maxRetainReadBuf+1, 0x33))
	if ws.buf != nil {
		t.Fatalf("oversized (+1) frame should release ws.buf to nil, got cap=%d", cap(ws.buf))
	}

	// 4) Large burst (256 KiB): delivered intact, s.buf shrunk back to nil.
	sendAndRead(t, websocket.BinaryMessage, makePayload(256<<10, 0x44))
	if ws.buf != nil {
		t.Fatalf("oversized (256 KiB) frame should release ws.buf to nil, got cap=%d", cap(ws.buf))
	}

	// 5) Subsequent small frame allocates fresh 512B buffer (does not retain 256 KiB).
	sendAndRead(t, websocket.TextMessage, []byte(`{"type":"hello"}`))
	if ws.buf == nil || cap(ws.buf) != 512 {
		t.Fatalf("post-burst small frame: buf nil=%v cap=%d want=512", ws.buf == nil, cap(ws.buf))
	}

	// 6) Peer closes -> ReadMessage stops timer and clears ws.buf to nil.
	_ = cli.Close()
	if _, _, err := ws.ReadMessage(); err == nil {
		t.Fatal("expected ReadMessage error after peer close")
	}
	if ws.buf != nil {
		t.Fatalf("ws.buf should be nil after read error, got cap=%d", cap(ws.buf))
	}
	ws.closeMu.Lock()
	closed, timer := ws.closed, ws.closeTimer
	ws.closeMu.Unlock()
	if !closed || timer != nil {
		t.Fatalf("expected closed=true timer=nil after read error, got closed=%v timer=%v", closed, timer)
	}
}

func TestWSSocketCloseTimerStopsOnEarlyTerminate(t *testing.T) {
	t.Run("Close arms closeTimer and early Terminate stops & clears it immediately", func(t *testing.T) {
		ws, _ := newWSSocketPair(t)

		ws.Close(protocol.CloseNormal, "graceful")
		ws.closeMu.Lock()
		armed := ws.closeTimer != nil
		closedBefore := ws.closed
		ws.closeMu.Unlock()
		if !armed || closedBefore {
			t.Fatalf("after Close: armed=%v closed=%v want armed=true closed=false", armed, closedBefore)
		}

		// Calling Terminate promptly stops & clears closeTimer.
		ws.Terminate()
		ws.closeMu.Lock()
		timerAfter := ws.closeTimer
		closedAfter := ws.closed
		ws.closeMu.Unlock()
		if timerAfter != nil || !closedAfter {
			t.Fatalf("after Terminate: timer=%v closed=%v want timer=nil closed=true", timerAfter, closedAfter)
		}

		// Subsequent Close after Terminate must not re-arm closeTimer.
		ws.Close(protocol.CloseNormal, "again")
		ws.closeMu.Lock()
		timerAgain := ws.closeTimer
		ws.closeMu.Unlock()
		if timerAgain != nil {
			t.Fatal("Close after Terminate must not re-arm closeTimer")
		}
	})

	t.Run("concurrent Close, Terminate, and ReadMessage under -race", func(t *testing.T) {
		for round := 0; round < 5; round++ {
			ws, cli := newWSSocketPair(t)
			readDone := make(chan struct{})
			go func() {
				defer close(readDone)
				_, _, _ = ws.ReadMessage()
			}()

			var wg sync.WaitGroup
			wg.Add(3)
			go func() {
				defer wg.Done()
				ws.Close(protocol.CloseGoingAway, "shutdown")
			}()
			go func() {
				defer wg.Done()
				ws.Terminate()
			}()
			go func() {
				defer wg.Done()
				_ = cli.WriteMessage(websocket.BinaryMessage, []byte("ping"))
			}()
			wg.Wait()

			select {
			case <-readDone:
			case <-time.After(3 * time.Second):
				t.Fatalf("round %d: ReadMessage did not exit after Terminate", round)
			}

			ws.closeMu.Lock()
			timer, closed := ws.closeTimer, ws.closed
			ws.closeMu.Unlock()
			if timer != nil || !closed {
				t.Fatalf("round %d: expected timer=nil closed=true, got timer=%v closed=%v", round, timer, closed)
			}
		}
	})
}
