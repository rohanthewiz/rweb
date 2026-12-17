package rweb

// BenchmarkWSEchoClient is BenchmarkWSEcho with a real client-role WSConn
// (DialWebSocket) on the client side, so the client's own work is counted:
// WriteMessage builds and masks each frame (a fresh mask key from
// crypto/rand per frame, RFC 6455 §5.3), ReadMessage parses the echo. One
// op is one message: text16 is one round trip per message, text16x64
// writes 64 messages and then reads the 64 echoes, where per-frame client
// costs (the mask key among them) weigh most. The gate for P-06.
//
// BenchmarkWSMaskKey is that mask key alone, crypto/rand.Read of 4 bytes,
// for scale: the most P-06 (fewer, larger crypto/rand reads) could save
// per message. Measured 2026-12-17 (darwin/arm64, Go 1.26): 68 ns, against
// 20-29 us per message for text16 and 6.5-8.5 us for text16x64, so at
// most ~0.3 % and ~1 %; P-06 was declined on that ceiling, unbuilt.

import (
	stdctx "context"
	"crypto/rand"
	"net"
	"strings"
	"testing"
)

func BenchmarkWSEchoClient(b *testing.B) {
	s := echoServer(WSOptions{}, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	go func() { _ = s.Serve(ln) }()
	b.Cleanup(func() { _ = s.Shutdown(stdctx.Background()) })

	payload := []byte(strings.Repeat("a", 16))
	for _, burst := range []int{1, 64} {
		name := "text16"
		if burst > 1 {
			name = "text16x64"
		}
		b.Run(name, func(b *testing.B) {
			ws, _, err := DialWebSocket(stdctx.Background(), "ws://"+ln.Addr().String()+"/ws", WSDialOptions{})
			if err != nil {
				b.Fatal(err)
			}
			defer ws.Close(1000, "")
			round := func() {
				for range burst {
					if err := ws.WriteMessage(TextMessage, payload); err != nil {
						b.Fatal(err)
					}
				}
				for range burst {
					if _, err := ws.ReadMessage(); err != nil {
						b.Fatal(err)
					}
				}
			}
			round() // untimed: the server's handler is in its read loop
			b.ReportAllocs()
			cpuStart, cpuOK := processCPUTime()
			b.ResetTimer()
			for i := 0; i < b.N; i += burst {
				round()
			}
			b.StopTimer()
			if cpuEnd, ok := processCPUTime(); cpuOK && ok {
				b.ReportMetric(float64(cpuEnd-cpuStart)/float64(b.N), "cpu-ns/op")
			}
		})
	}
}

func BenchmarkWSMaskKey(b *testing.B) {
	var mask [4]byte
	for range b.N {
		_, _ = rand.Read(mask[:])
	}
}
