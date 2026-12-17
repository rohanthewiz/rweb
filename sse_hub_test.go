package rweb

import (
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rohanthewiz/assert"
)

// TestSSEHubRegisterUnregister verifies basic client lifecycle and ClientCount accuracy.
func TestSSEHubRegisterUnregister(t *testing.T) {
	hub := NewSSEHub()
	defer hub.Close()
	assert.Equal(t, 0, hub.ClientCount())

	ch1 := make(chan any, 8)
	ch2 := make(chan any, 8)

	hub.Register(ch1)
	assert.Equal(t, 1, hub.ClientCount())

	hub.Register(ch2)
	assert.Equal(t, 2, hub.ClientCount())

	hub.Unregister(ch1)
	assert.Equal(t, 1, hub.ClientCount())

	hub.Unregister(ch2)
	assert.Equal(t, 0, hub.ClientCount())
}

// TestSSEHubUnregisterIdempotent ensures calling Unregister twice on the same channel
// does not panic from a double-close.
func TestSSEHubUnregisterIdempotent(t *testing.T) {
	hub := NewSSEHub()
	defer hub.Close()
	ch := make(chan any, 8)

	hub.Register(ch)
	hub.Unregister(ch)
	// Second call should be a no-op, not a panic
	hub.Unregister(ch)
	assert.Equal(t, 0, hub.ClientCount())
}

// TestSSEHubBroadcast verifies that Broadcast JSON-wraps the event and delivers
// it as a "message" SSEvent to all registered clients.
func TestSSEHubBroadcast(t *testing.T) {
	hub := NewSSEHub()
	defer hub.Close()
	ch1 := make(chan any, 8)
	ch2 := make(chan any, 8)

	hub.Register(ch1)
	hub.Register(ch2)

	hub.Broadcast(SSEvent{Type: "update", Data: "hello"})

	// Both clients should receive the wrapped event
	for _, ch := range []chan any{ch1, ch2} {
		select {
		case evt := <-ch:
			ssEvt, ok := evt.(SSEvent)
			assert.Equal(t, true, ok)
			assert.Equal(t, "message", ssEvt.Type)

			// Parse the JSON data to verify wrapping
			var payload map[string]any
			err := json.Unmarshal([]byte(ssEvt.Data.(string)), &payload)
			assert.Nil(t, err)
			assert.Equal(t, "update", payload["type"])
			assert.Equal(t, "hello", payload["data"])
		default:
			t.Fatal("expected event on client channel but got none")
		}
	}

	hub.Unregister(ch1)
	hub.Unregister(ch2)
}

// TestSSEHubBroadcastKeepsIDAndRetry: Broadcast puts Type and Data into the
// JSON payload of a "message" event, but ID and Retry are fields of the event
// itself (id: and retry: lines), so they stay on the wrapper (N-054).
func TestSSEHubBroadcastKeepsIDAndRetry(t *testing.T) {
	hub := NewSSEHub()
	defer hub.Close()
	ch := make(chan any, 8)
	hub.Register(ch)
	defer hub.Unregister(ch)

	hub.Broadcast(SSEvent{Type: "update", Data: "hello", ID: "17", Retry: 3 * time.Second})
	hub.BroadcastRaw(SSEvent{Type: "raw", Data: "x", ID: "18", Retry: time.Second})

	evt := (<-ch).(SSEvent)
	assert.Equal(t, "message", evt.Type)
	assert.Equal(t, "17", evt.ID)
	assert.Equal(t, 3*time.Second, evt.Retry)
	var payload map[string]any
	assert.Nil(t, json.Unmarshal([]byte(evt.Data.(string)), &payload))
	_, leaked := payload["id"]
	assert.Equal(t, false, leaked)

	evt = (<-ch).(SSEvent)
	assert.Equal(t, "18", evt.ID)
	assert.Equal(t, time.Second, evt.Retry)
}

// TestSSEHubBroadcastRaw verifies that BroadcastRaw sends the SSEvent as-is
// without JSON wrapping.
func TestSSEHubBroadcastRaw(t *testing.T) {
	hub := NewSSEHub()
	defer hub.Close()
	ch := make(chan any, 8)
	hub.Register(ch)

	hub.BroadcastRaw(SSEvent{Type: "custom-event", Data: "raw-data"})

	select {
	case evt := <-ch:
		ssEvt, ok := evt.(SSEvent)
		assert.Equal(t, true, ok)
		// Should preserve original type and data — no wrapping
		assert.Equal(t, "custom-event", ssEvt.Type)
		assert.Equal(t, "raw-data", ssEvt.Data)
	default:
		t.Fatal("expected event on client channel but got none")
	}

	hub.Unregister(ch)
}

// TestSSEHubBroadcastSkipsFullChannels ensures Broadcast does not block when a
// client's channel buffer is full.
func TestSSEHubBroadcastSkipsFullChannels(t *testing.T) {
	hub := NewSSEHub()
	defer hub.Close()

	// Create a channel with capacity 1 so it fills quickly
	ch := make(chan any, 1)
	hub.Register(ch)

	// Fill the channel
	hub.Broadcast(SSEvent{Type: "a", Data: "1"})

	// This should not block even though the channel is full
	hub.Broadcast(SSEvent{Type: "b", Data: "2"})

	// Only the first event should be in the channel
	assert.Equal(t, 1, len(ch))

	hub.Unregister(ch)
}

// TestSSEHubBroadcastAny verifies the convenience wrapper constructs an SSEvent
// and delegates to Broadcast.
func TestSSEHubBroadcastAny(t *testing.T) {
	hub := NewSSEHub()
	defer hub.Close()
	ch := make(chan any, 8)
	hub.Register(ch)

	hub.BroadcastAny("notification", "you have mail")

	select {
	case evt := <-ch:
		ssEvt, ok := evt.(SSEvent)
		assert.Equal(t, true, ok)
		assert.Equal(t, "message", ssEvt.Type)

		var payload map[string]any
		err := json.Unmarshal([]byte(ssEvt.Data.(string)), &payload)
		assert.Nil(t, err)
		assert.Equal(t, "notification", payload["type"])
		assert.Equal(t, "you have mail", payload["data"])
	default:
		t.Fatal("expected event on client channel but got none")
	}

	hub.Unregister(ch)
}

// TestSSEHubHandler verifies that the Handler method creates a proper rweb handler
// that registers a client, sets sseCleanup, and configures SSE on the context.
func TestSSEHubHandler(t *testing.T) {
	hub := NewSSEHub()
	defer hub.Close()
	s := NewServer()

	handler := hub.Handler(s)

	// Create a context via the server's internal constructor
	ctx := s.newContext()

	// Call the handler — it should register a client and set up SSE
	err := handler(ctx)
	assert.Nil(t, err)

	// Hub should have one registered client
	assert.Equal(t, 1, hub.ClientCount())

	// Context should have an SSE channel and cleanup set
	assert.Equal(t, true, ctx.sseEventsChan != nil)
	assert.Equal(t, true, ctx.sseCleanup != nil)
	assert.Equal(t, "message", ctx.sseEventName)

	// Simulate sendSSE exit by calling cleanup — should auto-unregister
	ctx.sseCleanup()
	assert.Equal(t, 0, hub.ClientCount())
}

// TestSSEHubStaleClientEviction verifies that clients whose channels stay full
// for MaxDropped consecutive broadcasts are automatically evicted from the hub.
func TestSSEHubStaleClientEviction(t *testing.T) {
	var disconnectCount atomic.Int32

	hub := NewSSEHub(SSEHubOptions{
		ChannelSize: 8,
		MaxDropped:  2,
		OnDisconnect: func() {
			disconnectCount.Add(1)
		},
	})
	defer hub.Close()

	// Healthy client that drains its channel
	healthy := make(chan any, 8)
	hub.Register(healthy)

	// Stale client with capacity 1 — will fill immediately
	stale := make(chan any, 1)
	hub.Register(stale)

	assert.Equal(t, 2, hub.ClientCount())

	// First broadcast: fills the stale client's channel (dropped=0 for this one since it fits)
	hub.BroadcastRaw(SSEvent{Type: "a", Data: "1"})

	// Drain healthy so it stays alive
	<-healthy

	// Second broadcast: stale channel is full, dropped increments to 1
	hub.BroadcastRaw(SSEvent{Type: "b", Data: "2"})
	<-healthy

	// Stale client still registered (dropped=1 < MaxDropped=2)
	assert.Equal(t, 2, hub.ClientCount())

	// Third broadcast: stale channel still full, dropped increments to 2 → eviction
	hub.BroadcastRaw(SSEvent{Type: "c", Data: "3"})
	<-healthy

	// Stale client should be evicted
	assert.Equal(t, 1, hub.ClientCount())
	assert.Equal(t, int32(1), disconnectCount.Load())

	hub.Unregister(healthy)
	assert.Equal(t, 0, hub.ClientCount())
}

// TestSSEHubEvictionDisabled verifies that setting MaxDropped=0 explicitly
// disables auto-eviction, preserving the original skip-and-move-on behavior.
func TestSSEHubEvictionDisabled(t *testing.T) {
	hub := NewSSEHub(SSEHubOptions{
		MaxDropped: 0, // explicitly disable eviction
	})
	defer hub.Close()

	// Tiny channel that fills immediately
	ch := make(chan any, 1)
	hub.Register(ch)

	// Broadcast many times — none should evict the client
	for i := range 20 {
		hub.BroadcastRaw(SSEvent{Type: "x", Data: i})
	}

	assert.Equal(t, 1, hub.ClientCount())

	hub.Unregister(ch)
}

// TestSSEHubHeartbeatDelivery verifies that when HeartbeatInterval is set,
// the hub periodically sends sseKeepalive values to all clients.
func TestSSEHubHeartbeatDelivery(t *testing.T) {
	hub := NewSSEHub(SSEHubOptions{
		HeartbeatInterval: 50 * time.Millisecond,
	})
	defer hub.Close()

	ch := make(chan any, 8)
	hub.Register(ch)

	// Wait long enough for at least one heartbeat tick
	time.Sleep(120 * time.Millisecond)

	// Should have received at least one keepalive
	received := false
	for len(ch) > 0 {
		evt := <-ch
		if _, ok := evt.(sseKeepalive); ok {
			received = true
			break
		}
	}
	assert.Equal(t, true, received)

	hub.Unregister(ch)
}

// TestSSEHubCloseStopsHeartbeat verifies that Close() terminates the heartbeat
// goroutine so no more keepalives are sent.
func TestSSEHubCloseStopsHeartbeat(t *testing.T) {
	hub := NewSSEHub(SSEHubOptions{
		HeartbeatInterval: 30 * time.Millisecond,
	})

	ch := make(chan any, 32)
	hub.Register(ch)

	// Let a few heartbeats fire
	time.Sleep(100 * time.Millisecond)

	// Stop the heartbeat
	hub.Close()

	// Drain whatever is already buffered
	for len(ch) > 0 {
		<-ch
	}

	// Wait and verify no more keepalives arrive
	time.Sleep(100 * time.Millisecond)
	assert.Equal(t, 0, len(ch))

	hub.Unregister(ch)
}

// TestSSEHubCloseIdempotent ensures calling Close() multiple times does not panic.
func TestSSEHubCloseIdempotent(t *testing.T) {
	hub := NewSSEHub(SSEHubOptions{
		HeartbeatInterval: 50 * time.Millisecond,
	})

	hub.Close()
	hub.Close() // should not panic
}

// TestSSEHubBackwardCompatibility verifies that NewSSEHub() with no arguments
// preserves the original behavior: channelSize=8, maxDropped=3.
func TestSSEHubBackwardCompatibility(t *testing.T) {
	hub := NewSSEHub()
	defer hub.Close()

	assert.Equal(t, 8, hub.opts.ChannelSize)
	assert.Equal(t, 3, hub.opts.MaxDropped)
	assert.Equal(t, time.Duration(0), hub.opts.HeartbeatInterval)
}

// TestSSEHubCustomChannelSize verifies that ChannelSize from options is used
// when creating client channels via Handler.
func TestSSEHubCustomChannelSize(t *testing.T) {
	hub := NewSSEHub(SSEHubOptions{
		ChannelSize: 16,
	})
	defer hub.Close()
	s := NewServer()

	handler := hub.Handler(s)
	ctx := s.newContext()

	err := handler(ctx)
	assert.Nil(t, err)

	// The channel capacity should match the configured size
	assert.Equal(t, 16, cap(ctx.sseEventsChan))

	ctx.sseCleanup()
}

// TestSSEHubOnDisconnectCalledOnUnregister verifies the OnDisconnect callback
// fires during normal unregistration (not just eviction).
func TestSSEHubOnDisconnectCalledOnUnregister(t *testing.T) {
	var called atomic.Int32

	hub := NewSSEHub(SSEHubOptions{
		OnDisconnect: func() {
			called.Add(1)
		},
	})
	defer hub.Close()

	ch := make(chan any, 8)
	hub.Register(ch)
	hub.Unregister(ch)

	assert.Equal(t, int32(1), called.Load())

	// Second unregister should be a no-op — callback should not fire again
	hub.Unregister(ch)
	assert.Equal(t, int32(1), called.Load())
}

// TestSSEHubConcurrentBroadcast runs many Broadcasts at once against a mix of
// draining and full clients. Every broadcast touches every client's drop
// counter while holding only the hub's read lock, so under -race this fails
// unless that counter is safe for concurrent update.
func TestSSEHubConcurrentBroadcast(t *testing.T) {
	hub := NewSSEHub(SSEHubOptions{ChannelSize: 4, MaxDropped: 0}) // no eviction: keep both clients the whole run
	defer hub.Close()

	// full never drains, so every broadcast after the fourth bumps its counter;
	// drained is read continuously, so its counter keeps being reset.
	full := make(chan any, 4)
	hub.Register(full)
	drained := make(chan any, 4)
	hub.Register(drained)

	stop := make(chan struct{})
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		for {
			select {
			case <-drained:
			case <-stop:
				return
			}
		}
	}()

	const senders, perSender = 8, 200
	done := make(chan struct{})
	for i := 0; i < senders; i++ {
		go func() {
			for j := 0; j < perSender; j++ {
				hub.BroadcastRaw(SSEvent{Type: "tick", Data: j})
			}
			done <- struct{}{}
		}()
	}
	for i := 0; i < senders; i++ {
		<-done
	}
	close(stop)
	<-drainDone

	assert.Equal(t, 2, hub.ClientCount())
}

// TestSSEHubOnDisconnectMayCallHub pins that OnDisconnect runs with no hub lock
// held. It used to run inside unregisterLocked, under the hub's write lock, so
// a callback that called back into the hub (ClientCount, Broadcast, Register)
// blocked on that lock forever. Both removal paths are covered: an explicit
// Unregister and the eviction of a stale client during a broadcast.
func TestSSEHubOnDisconnectMayCallHub(t *testing.T) {
	// callWithin fails the test if fn does not return in time, which is how a
	// self-deadlock shows up; the stuck goroutine is left behind.
	callWithin := func(t *testing.T, what string, fn func()) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn()
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s did not return: OnDisconnect deadlocked on the hub lock", what)
		}
	}

	t.Run("unregister", func(t *testing.T) {
		var hub *SSEHub
		countSeen := make(chan int, 1)
		hub = NewSSEHub(SSEHubOptions{OnDisconnect: func() {
			countSeen <- hub.ClientCount()
		}})
		defer hub.Close()

		ch := make(chan any, 8)
		hub.Register(ch)
		callWithin(t, "Unregister", func() { hub.Unregister(ch) })
		// The callback sees the hub after the removal.
		assert.Equal(t, 0, <-countSeen)
	})

	t.Run("eviction", func(t *testing.T) {
		var hub *SSEHub
		var calls atomic.Int32
		hub = NewSSEHub(SSEHubOptions{ChannelSize: 1, MaxDropped: 1, OnDisconnect: func() {
			calls.Add(1)
			_ = hub.ClientCount()
		}})
		defer hub.Close()

		stale := make(chan any) // unbuffered and never read: every send drops
		hub.Register(stale)
		callWithin(t, "BroadcastRaw", func() { hub.BroadcastRaw(SSEvent{Type: "x", Data: "1"}) })
		assert.Equal(t, 0, hub.ClientCount())
		assert.Equal(t, int32(1), calls.Load())
	})
}

// TestSSEHubCloseConcurrent closes a hub from many goroutines at once. A
// check-then-close on the done channel lets two callers both see it open and
// both close it, which panics; Close must be safe under concurrency.
func TestSSEHubCloseConcurrent(t *testing.T) {
	for range 50 {
		hub := NewSSEHub(SSEHubOptions{HeartbeatInterval: time.Hour})
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				hub.Close()
			}()
		}
		close(start)
		wg.Wait()
	}
}

// Broadcast's payload is the bytes it always was: json.Marshal of the map
// {"type", "data"}, whose keys come out sorted, data first. It now marshals
// a struct with Data declared first (P-05), which must keep those bytes for
// every kind of Data, since a client may compare the string rather than
// parse it.
func TestSSEHubBroadcastPayloadBytes(t *testing.T) {
	hub := NewSSEHub()
	defer hub.Close()
	ch := make(chan any, 1)
	hub.Register(ch)

	type point struct {
		X    int    `json:"x"`
		Name string `json:"name,omitempty"`
	}
	for _, ev := range []SSEvent{
		{Type: "update", Data: "hello"},
		{Type: "", Data: nil},
		{Type: "n", Data: 42},
		{Type: "f", Data: 3.5},
		{Type: "b", Data: true},
		{Type: "list", Data: []int{1, 2, 3}},
		{Type: "map", Data: map[string]any{"b": 1, "a": "two"}},
		{Type: "struct", Data: point{X: 7}},
		{Type: "ptr", Data: &point{X: 8, Name: "p"}},
		{Type: "html", Data: "<script>alert(1)</script> & co"},
		{Type: `quote"type<`, Data: "ünïcödé \u2028 line"},
		{Type: "raw", Data: json.RawMessage(`{"k": [1, 2]}`)},
	} {
		hub.Broadcast(ev)
		got := (<-ch).(SSEvent).Data.(string)
		want, err := json.Marshal(map[string]any{"type": ev.Type, "data": ev.Data})
		if err != nil {
			t.Fatal(err)
		}
		if got != string(want) {
			t.Errorf("Broadcast(%q, %#v) payload\n got %s\nwant %s", ev.Type, ev.Data, got, want)
		}
	}
}

// With no client registered, Broadcast returns before building anything
// (P-05): an app may broadcast on every change whether anyone listens or
// not. It used to build a map and marshal it for nobody.
func TestSSEHubBroadcastNoClientsNoWork(t *testing.T) {
	hub := NewSSEHub()
	defer hub.Close()
	ev := SSEvent{Type: "update", Data: map[string]any{"n": 1, "s": "x"}}
	if allocs := testing.AllocsPerRun(100, func() { hub.Broadcast(ev) }); allocs != 0 {
		t.Errorf("%v allocations per Broadcast to an empty hub, want none", allocs)
	}
}

// BenchmarkSSEHubBroadcast: one JSON-wrapped Broadcast to 0, 1, 10 and 100
// clients. Every client's channel is drained after each Broadcast, so each
// send succeeds, as with clients that keep up; the drain is the same work
// before and after a change to Broadcast.
func BenchmarkSSEHubBroadcast(b *testing.B) {
	data := map[string]any{"id": 42, "status": "shipped", "items": []string{"a", "b"}}
	for _, n := range []int{0, 1, 10, 100} {
		b.Run(fmt.Sprintf("clients=%d", n), func(b *testing.B) {
			hub := NewSSEHub()
			defer hub.Close()
			chans := make([]chan any, n)
			for i := range chans {
				chans[i] = make(chan any, 1)
				hub.Register(chans[i])
			}
			ev := SSEvent{Type: "order", Data: data}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				hub.Broadcast(ev)
				for _, c := range chans {
					<-c
				}
			}
		})
	}
}
