package rweb

// A length a peer declares is not memory to reserve (R-01 of the
// reliability plan). A request head that says "Content-Length: 100 MB", a
// chunk-size line, or a WebSocket frame header naming 10 MB used to have the
// server allocate all of it before one byte of it had arrived: a few dozen
// bytes per connection, then a stall or a hang-up, bought the whole cap in
// memory. Buffers now grow with the bytes that do arrive.
//
// Memory is measured as runtime.MemStats.TotalAlloc around the call that
// reads, not with testing.AllocsPerRun, which counts allocations rather
// than bytes. TotalAlloc is process-wide, so the bounds leave room for
// whatever else the test binary allocates meanwhile; the old behaviour is
// orders of magnitude past them.

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"testing"
)

// allocatedBy returns the bytes allocated (process-wide) while f runs.
func allocatedBy(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// Body() on a request whose declared body never arrives: the head and at
// most a byte of data, then the client hangs up. The old code reserved the
// whole declared length (a sized body) or the whole chunk (a chunked one,
// once the chunk's first byte had been read) before reading.
func TestDeclaredBodyLengthIsNotReservedUpFront(t *testing.T) {
	for _, tc := range []struct {
		name, req string
		max       int64 // MaxRequestBodySize; 0 = the default 100 MB
	}{
		{"sized", "POST /up HTTP/1.1\r\nHost: test\r\nContent-Length: 104857600\r\n\r\n", 0},
		{"sized, one byte sent", "POST /up HTTP/1.1\r\nHost: test\r\nContent-Length: 104857600\r\n\r\nx", 0},
		// 0x5000000 = 80 MB, inside the default 100 MB cap.
		{"chunked", "POST /up HTTP/1.1\r\nHost: test\r\nTransfer-Encoding: chunked\r\n\r\n5000000\r\nx", 0},
		// With no cap the old code reserved a 1 MB step at a time.
		{"sized, no cap", "POST /up HTTP/1.1\r\nHost: test\r\nContent-Length: 104857600\r\n\r\n", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allocated := make(chan uint64, 1)
			gotNil := make(chan bool, 1)
			s := NewServer(ServerOptions{Logger: &captureLogger{}, MaxRequestBodySize: tc.max})
			s.Post("/up", func(ctx Context) error {
				var body []byte
				allocated <- allocatedBy(func() { body = ctx.Request().Body() })
				gotNil <- body == nil
				return nil
			})
			c := dialTest(t, serveTest(t, s, transports[0]), transports[0])
			writeAll(t, c, tc.req)
			_ = c.(*net.TCPConn).CloseWrite()

			n := recv(t, allocated, "the handler's Body() to return")
			t.Logf("Body() allocated %d bytes", n)
			if !recv(t, gotNil, "Body's result") {
				t.Fatal("Body() returned bytes for a body cut short")
			}
			if n > 512<<10 {
				t.Fatalf("Body() allocated %d bytes for a body that never came; want at most 512 KB", n)
			}
		})
	}
}

// Bodies that do arrive are buffered whole and byte for byte, across the
// sizes where the growth rule changes (at and around declaredReserveMax),
// sent in one write and trickled in small writes (partial reads, and reads
// into a nearly full buffer), sized and chunked, several on one keep-alive
// connection so a pooled buffer's spare room is reused.
func TestBodyBufferedWholeAcrossGrowthSizes(t *testing.T) {
	sizes := []int{0, 1, 511, 512, declaredReserveMax - 1, declaredReserveMax,
		declaredReserveMax + 1, 3*declaredReserveMax + 7, 1<<20 + 3, 300 << 10, 5}

	s := NewServer()
	s.Post("/sum", func(ctx Context) error {
		b := ctx.Request().Body()
		if err := ctx.Request().BodyErr(); err != nil {
			return err
		}
		return ctx.WriteString(fmt.Sprintf("%d %s", len(b), sum(b)))
	})
	addr := serveTest(t, s, transports[0])

	for _, chunked := range []bool{false, true} {
		for _, trickle := range []bool{false, true} {
			t.Run(fmt.Sprintf("chunked=%v/trickle=%v", chunked, trickle), func(t *testing.T) {
				c := dialTest(t, addr, transports[0])
				br := bufio.NewReader(c)
				for _, n := range sizes {
					data := bytes.Repeat([]byte("0123456789abcdefghijklmnopqrstu"), n/31+1)[:n]
					var req []byte
					if chunked {
						req = append([]byte("POST /sum HTTP/1.1\r\nHost: test\r\nTransfer-Encoding: chunked\r\n\r\n"),
							chunkedBody(data, 100_000)...)
					} else {
						req = append(fmt.Appendf(nil, "POST /sum HTTP/1.1\r\nHost: test\r\nContent-Length: %d\r\n\r\n", n), data...)
					}
					go func() {
						if !trickle {
							_, _ = c.Write(req)
							return
						}
						for len(req) > 0 {
							k := min(len(req), 3001) // an odd size, so reads end mid-buffer
							if _, err := c.Write(req[:k]); err != nil {
								return
							}
							req = req[k:]
						}
					}()
					code, body := readBody(t, br)
					if want := fmt.Sprintf("%d %s", n, sum(data)); code != 200 || body != want {
						t.Fatalf("size %d: got %d %q, want 200 %q", n, code, body, want)
					}
				}
			})
		}
	}
}

// What growing with the bytes costs a body that does arrive, in small
// pieces (each socket read a few KB): the buffer doubles, exactly, so the
// bytes allocated come to about twice the body (64 KB + 128 KB + … + 2 MB).
// Caught at 3×: growing on every read that does not fit the declared
// remainder (hundreds of MB), append's own growth, which lands near 2.4×
// per step (7.5 MB here), and, for the chunked body, growing chunk by chunk
// (11 MB, the old code) or doubling a full buffer to read the last chunk.
func TestTrickledBodyGrowthCost(t *testing.T) {
	const size = 2 << 20
	data := bytes.Repeat([]byte("0123456789abcdef"), size/16)
	for _, chunked := range []bool{false, true} {
		t.Run(fmt.Sprintf("chunked=%v", chunked), func(t *testing.T) {
			allocated := make(chan uint64, 1)
			s := NewServer()
			s.Post("/up", func(ctx Context) error {
				var body []byte
				allocated <- allocatedBy(func() { body = ctx.Request().Body() })
				return ctx.WriteString(sum(body))
			})
			c := dialTest(t, serveTest(t, s, transports[0]), transports[0])
			req := fmt.Appendf(nil, "POST /up HTTP/1.1\r\nHost: test\r\nContent-Length: %d\r\n\r\n%s", size, data)
			if chunked {
				req = append([]byte("POST /up HTTP/1.1\r\nHost: test\r\nTransfer-Encoding: chunked\r\n\r\n"),
					chunkedBody(data, 8<<10)...)
			}
			go func() {
				for len(req) > 0 {
					k := min(len(req), 3001)
					if _, err := c.Write(req[:k]); err != nil {
						return
					}
					req = req[k:]
				}
			}()
			if code, body := readBody(t, bufio.NewReader(c)); code != 200 || body != sum(data) {
				t.Fatalf("got %d %q", code, body)
			}
			n := recv(t, allocated, "Body()")
			t.Logf("Body() allocated %d bytes for a %d-byte body", n, size)
			if n > 3*size {
				t.Fatalf("Body() allocated %d bytes for a %d-byte body; want at most 3x", n, size)
			}
		})
	}
}

// A WebSocket frame header that names a payload near the message limit, then
// a few bytes and a hang-up. readFrame used to make([]byte, length) first.
func TestDeclaredFrameLengthIsNotReservedUpFront(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	ws := NewWSConn(serverConn, true)

	// A masked binary frame header with a 64-bit length of 10 MB - 1, the
	// mask key, and 16 bytes of the payload.
	hdr := []byte{0x82, 0x80 | 127, 0, 0, 0, 0, 0, 0x9f, 0xff, 0xff, 1, 2, 3, 4}
	go func() {
		_, _ = clientConn.Write(append(hdr, make([]byte, 16)...))
		_ = clientConn.Close()
	}()

	var err error
	n := allocatedBy(func() { _, err = ws.ReadMessage() })
	t.Logf("ReadMessage allocated %d bytes", n)
	if err == nil {
		t.Fatal("ReadMessage returned a message for a frame cut short")
	}
	if n > 256<<10 {
		t.Fatalf("ReadMessage allocated %d bytes for a frame that never came; want at most 256 KB", n)
	}
}

// Frame payloads above declaredReserveMax are read into a buffer that grows,
// so check them whole: sizes around the boundary and well past it, in one
// write and one byte per socket read (every partial read), masked.
func TestLargeFramePayloadsReadWhole(t *testing.T) {
	sizes := []int{declaredReserveMax - 1, declaredReserveMax, declaredReserveMax + 1,
		2*declaredReserveMax + 5, 1<<20 + 3}
	for _, oneByte := range []bool{false, true} {
		t.Run(fmt.Sprintf("oneByteReads=%v", oneByte), func(t *testing.T) {
			serverConn, clientConn := net.Pipe()
			defer clientConn.Close()
			var conn net.Conn = serverConn
			if oneByte {
				conn = oneByteConn{serverConn}
			}
			ws := NewWSConn(conn, true)

			var stream bytes.Buffer
			payloads := make([][]byte, len(sizes))
			for i, n := range sizes {
				payloads[i] = bytes.Repeat([]byte{byte('a' + i)}, n)
				payloads[i][n/2] = 'X' // not uniform, so an offset slip shows
				_ = writeRawFrame(&stream, wsBinary, true, true, payloads[i])
			}
			go func() { _, _ = clientConn.Write(stream.Bytes()) }()

			for i, want := range payloads {
				msg, err := ws.ReadMessage()
				if err != nil {
					t.Fatalf("size %d: %v", sizes[i], err)
				}
				if !bytes.Equal(msg.Data, want) {
					t.Fatalf("size %d: payload differs (got %d bytes)", sizes[i], len(msg.Data))
				}
			}
		})
	}
}

// A continuation that would take a fragmented message over the limit fails
// before it is appended. The append used to come first: with the message so
// far at the limit's edge, it grew the buffer to about twice the limit just
// to find the message too large. Fragments of 64 KB (read with one exact
// allocation each) against a 100 KB limit: the old order allocated ~160 KB
// more for the append's growth.
func TestOverLimitContinuationIsNotAppended(t *testing.T) {
	const frag = declaredReserveMax
	var best uint64
	for i := range 5 { // the least of five runs: TotalAlloc is process-wide
		serverConn, clientConn := net.Pipe()
		ws := NewWSConn(serverConn, true)
		ws.SetMaxMessageSize(100 << 10)
		peer := NewWSConn(clientConn, false)
		code := closeCodeFrom(peer)

		var stream bytes.Buffer
		_ = writeRawFrame(&stream, wsBinary, false, true, make([]byte, frag))
		_ = writeRawFrame(&stream, wsContinuation, true, true, make([]byte, frag))
		go func() { _, _ = clientConn.Write(stream.Bytes()) }()

		var err error
		n := allocatedBy(func() { _, err = ws.ReadMessage() })
		if !errors.Is(err, ErrWebSocketPayloadTooLarge) {
			t.Fatalf("ReadMessage error = %v, want ErrWebSocketPayloadTooLarge", err)
		}
		if c := recv(t, code, "the close frame"); c != wsCloseMessageTooBig {
			t.Fatalf("close code %d, want %d", c, wsCloseMessageTooBig)
		}
		_ = serverConn.Close()
		_ = clientConn.Close()
		if i == 0 || n < best {
			best = n
		}
	}
	// Three 64 KB buffers are needed: two frames and the first fragment's
	// copy. The append's growth would add ~160 KB on top.
	t.Logf("ReadMessage allocated %d bytes (least of five runs)", best)
	if limit := uint64(3*frag + 48<<10); best > limit {
		t.Fatalf("ReadMessage allocated %d bytes; want at most %d (no append past the limit)", best, limit)
	}
}

// A body stream whose stated size is larger than what it yields, read into
// memory by Response().Body() (middleware that rewrites a body does this):
// the size comes from the app, or through Proxy from an upstream's
// Content-Length, so it is not reserved whole either.
func TestMaterializedStreamSizeIsNotReservedUpFront(t *testing.T) {
	allocated := make(chan uint64, 1)
	got := make(chan string, 1)
	s := NewServer(ServerOptions{Logger: &captureLogger{}})
	s.Get("/x", func(ctx Context) error {
		if err := Stream(ctx, strings.NewReader("short"), 64<<20); err != nil {
			return err
		}
		var body []byte
		allocated <- allocatedBy(func() { body = ctx.Response().Body() })
		got <- string(body)
		return nil
	})
	_ = s.Request("GET", "/x", nil, nil)

	n := recv(t, allocated, "Body()")
	t.Logf("Body() allocated %d bytes", n)
	if n > 256<<10 {
		t.Fatalf("Body() allocated %d bytes for a 5-byte stream; want at most 256 KB", n)
	}
	if b := recv(t, got, "the body"); b != "short" {
		t.Fatalf("body %q, want %q", b, "short")
	}
}

// readFullGrow reads exactly n bytes after what dst holds, keeps what did
// arrive on an error, and reports a stream that ends early as
// io.ErrUnexpectedEOF once anything was read (io.EOF when nothing was), as
// io.ReadFull does.
func TestReadFullGrow(t *testing.T) {
	src := bytes.Repeat([]byte("abcdefg"), 100_000) // 700 KB
	for _, n := range []int{0, 1, declaredReserveMax, declaredReserveMax + 1, len(src)} {
		got, err := readFullGrow(bytes.NewReader(src), []byte("pre"), int64(n))
		if err != nil || !bytes.Equal(got, append([]byte("pre"), src[:n]...)) {
			t.Fatalf("n=%d: got %d bytes, %v", n, len(got), err)
		}
	}
	got, err := readFullGrow(bytes.NewReader(src[:10]), nil, 1<<30)
	if !errors.Is(err, io.ErrUnexpectedEOF) || !bytes.Equal(got, src[:10]) {
		t.Fatalf("short source: got %q, %v", got, err)
	}
	if cap(got) > declaredReserveMax {
		t.Fatalf("short source: cap %d, want at most %d", cap(got), declaredReserveMax)
	}
	got, err = readFullGrow(bytes.NewReader(nil), nil, 100)
	if err != io.EOF || len(got) != 0 {
		t.Fatalf("empty source: got %q, %v; want io.EOF", got, err)
	}

	// A source that ends exactly where a growth step does: the read after
	// the step gets nothing at all, which io.ReadFull reports as a bare
	// io.EOF. Bytes did arrive, so the body is cut short, not empty.
	got, err = readFullGrow(bytes.NewReader(src[:declaredReserveMax]), nil, 1<<20)
	if !errors.Is(err, io.ErrUnexpectedEOF) || len(got) != declaredReserveMax {
		t.Fatalf("source ending on a step: got %d bytes, %v; want %d, io.ErrUnexpectedEOF", len(got), err, declaredReserveMax)
	}

	// Room dst already has is used, but never past the n bytes asked for:
	// what follows in the reader is the next frame's or request's.
	r := bytes.NewReader(src[:100])
	got, err = readFullGrow(r, make([]byte, 0, 1024), 10)
	if err != nil || !bytes.Equal(got, src[:10]) || r.Len() != 90 {
		t.Fatalf("roomy dst: got %q, %v, %d left in the reader; want 10 bytes taken, 90 left", got, err, r.Len())
	}
}
