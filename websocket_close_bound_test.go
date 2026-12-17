package rweb

// R-08 items 2 and 3: an app's write deadline reaches the conn in the order
// it was set, and every close frame's write is bounded by
// closeHandshakeTimeout, as failConnection's already was.

import (
	"net"
	"runtime"
	"sync"
	"testing"
	"time"
)

// deadlineRecorder records the last write deadline put on the conn. It
// yields before recording, which widens the window in which a deadline
// decided under deadlineMu could be overtaken on its way to the conn.
type deadlineRecorder struct {
	net.Conn
	mu   sync.Mutex
	last time.Time
}

func (c *deadlineRecorder) SetWriteDeadline(t time.Time) error {
	runtime.Gosched()
	c.mu.Lock()
	c.last = t
	c.mu.Unlock()
	return c.Conn.SetWriteDeadline(t)
}

// Two goroutines setting write deadlines at once: whichever SetWriteDeadline
// is recorded last in the WSConn must also be the one on the conn. The
// deadline used to be stored under deadlineMu and put on the conn after
// unlocking, so the two could land in opposite orders, leaving the conn
// with a deadline the WSConn no longer had.
func TestSetWriteDeadlineKeepsOrder(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	rec := &deadlineRecorder{Conn: a}
	ws := NewWSConn(rec, true)
	base := time.Now().Add(time.Hour)
	for round := range 500 {
		var wg sync.WaitGroup
		for g := range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_ = ws.SetWriteDeadline(base.Add(time.Duration(2*round+g) * time.Millisecond))
			}()
		}
		wg.Wait()
		ws.deadlineMu.Lock()
		want := ws.writeDeadline
		ws.deadlineMu.Unlock()
		rec.mu.Lock()
		got := rec.last
		rec.mu.Unlock()
		if !got.Equal(want) {
			t.Fatalf("round %d: the conn's write deadline is %v, the WSConn's %v", round, got.Sub(base), want.Sub(base))
		}
	}
}

// A close frame to a peer that is not reading: Close, goingAway (Shutdown)
// and handleClose's echo each give up after closeHandshakeTimeout, whether
// the per-write timeout is off or longer. They used to write with the
// connection's own write settings, so with the timeout off (WSOptions
// WriteTimeout < 0, or a bare NewWSConn) they blocked until the peer read
// or the conn was closed.
func TestCloseFrameWriteIsBounded(t *testing.T) {
	for _, wt := range []struct {
		name string
		d    time.Duration
	}{{"no write timeout", 0}, {"a 1 min write timeout", time.Minute}} {
		for _, call := range []string{"Close", "goingAway", "handleClose"} {
			t.Run(wt.name+"/"+call, func(t *testing.T) {
				t.Parallel()
				a, b := net.Pipe() // b is never read
				t.Cleanup(func() { _ = a.Close(); _ = b.Close() })
				ws := NewWSConn(a, true)
				ws.writeTimeout = wt.d

				start := time.Now()
				done := make(chan struct{})
				go func() {
					defer close(done)
					switch call {
					case "Close":
						_ = ws.Close(wsCloseNormalClosure, "bye")
					case "goingAway":
						ws.goingAway()
					case "handleClose":
						ws.handleClose(wsCloseNormalClosure, "bye")
					}
				}()
				select {
				case <-done:
				case <-time.After(closeHandshakeTimeout + 3*time.Second):
					t.Fatalf("%s still writing its close frame after %v", call, time.Since(start))
				}
				if took := time.Since(start); took < closeHandshakeTimeout/2 {
					t.Errorf("%s returned after %v; the write had a peer that never reads", call, took)
				}
			})
		}
	}
}
