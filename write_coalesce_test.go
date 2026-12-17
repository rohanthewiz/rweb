package rweb

// writeResponse sends the header block and a small in-memory body in one
// Write (one syscall on plain TCP, one record on TLS) rather than two. These
// tests watch the writes themselves, through a net.Conn wrapper that logs
// every Write the server makes, since the bytes a client reads are the same
// either way. The cases that must keep the header block on its own (HEAD,
// bodyless statuses, streams, chunked, HTTP/1.0 unframed, a large body) are
// checked here too, for their write pattern; their wire format is covered
// by bodyless_status_test.go, stream_body_test.go and
// connection_close_test.go.

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"
)

// writeLog is the list of Writes made to one connection, each a copy of the
// bytes passed.
type writeLog struct {
	mu     sync.Mutex
	writes [][]byte
}

func (l *writeLog) add(p []byte) {
	l.mu.Lock()
	l.writes = append(l.writes, bytes.Clone(p))
	l.mu.Unlock()
}

func (l *writeLog) snapshot() [][]byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([][]byte(nil), l.writes...)
}

// recordingConn logs each Write before passing it on. Wrapping the conn
// hides *net.TCPConn, so a sized stream is copied with ordinary Writes
// rather than sendfile, and those Writes are logged too.
type recordingConn struct {
	net.Conn
	log *writeLog
}

func (c *recordingConn) Write(p []byte) (int, error) {
	c.log.add(p)
	return c.Conn.Write(p)
}

// serveRecorded serves s through handleConnection, wrapping each accepted
// connection in a recordingConn, and hands the test each connection's log
// in the order they were accepted.
func serveRecorded(t *testing.T, s *Server) (addr string, logs <-chan *writeLog) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	ch := make(chan *writeLog, 64)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			l := &writeLog{}
			ch <- l
			go s.handleConnection(&recordingConn{Conn: c, log: l})
		}
	}()
	return ln.Addr().String(), ch
}

// recordedRoundTrip sends raw on a new connection, reads one response to it with
// net/http's parser (told the method, so a HEAD has no body), and returns
// the bytes that arrived and the server's log of Writes for that
// connection. Once the client has read the whole response, every Write
// that produced it has been logged, since the log is written first.
func recordedRoundTrip(t *testing.T, addr string, logs <-chan *writeLog, method, raw string) ([]byte, *http.Response, [][]byte) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, raw); err != nil {
		t.Fatal(err)
	}

	var l *writeLog
	select {
	case l = <-logs:
	case <-time.After(5 * time.Second):
		t.Fatal("connection not accepted")
	}

	var wire bytes.Buffer
	br := bufio.NewReader(io.TeeReader(c, &wire))
	resp, err := http.ReadResponse(br, &http.Request{Method: method})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return wire.Bytes(), resp, l.snapshot()
}

// headerBlockEnd returns the length of the header block at the start of p
// (through the blank line), or -1.
func headerBlockEnd(p []byte) int {
	i := bytes.Index(p, []byte("\r\n\r\n"))
	if i < 0 {
		return -1
	}
	return i + 4
}

func TestResponseCoalescedIntoOneWrite(t *testing.T) {
	atCap := strings.Repeat("a", coalesceBodyMax)
	overCap := strings.Repeat("b", coalesceBodyMax+1)

	routes := func(s *Server) {
		s.Get("/hello", func(ctx Context) error { return ctx.WriteString("hello") })
		s.Get("/json", func(ctx Context) error { return ctx.WriteJSON(map[string]int{"answer": 42}) })
		s.Get("/at-cap", func(ctx Context) error { return ctx.WriteString(atCap) })
		s.Get("/over-cap", func(ctx Context) error { return ctx.WriteString(overCap) })
		s.Get("/empty", func(ctx Context) error { return nil })
	}

	cases := []struct {
		name   string
		opts   ServerOptions
		path   string
		body   string
		writes int // Writes the whole response takes
	}{
		{"small text", ServerOptions{}, "/hello", "hello", 1},
		{"json", ServerOptions{}, "/json", `{"answer":42}`, 1},
		{"body at the cap", ServerOptions{}, "/at-cap", atCap, 1},
		{"no body", ServerOptions{}, "/empty", "", 1},
		// Under a write timeout everything goes through deadlineWriter,
		// which must pass the single write on as one.
		{"small text, write timeout", ServerOptions{WriteTimeout: 5 * time.Second}, "/hello", "hello", 1},
		// Past the cap the copy would cost more than the syscall it saves,
		// so the body keeps its own write.
		{"body over the cap", ServerOptions{}, "/over-cap", overCap, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServer(tc.opts)
			routes(s)
			addr, logs := serveRecorded(t, s)

			wire, resp, writes := recordedRoundTrip(t, addr, logs, "GET",
				"GET "+tc.path+" HTTP/1.1\r\nHost: test\r\n\r\n")
			if resp.StatusCode != 200 {
				t.Fatalf("status %d", resp.StatusCode)
			}
			if got := string(wire[headerBlockEnd(wire):]); got != tc.body {
				t.Fatalf("body: got %d bytes, want %d", len(got), len(tc.body))
			}
			if !bytes.Equal(bytes.Join(writes, nil), wire) {
				t.Fatalf("the writes logged are not the bytes received")
			}
			if len(writes) != tc.writes {
				t.Fatalf("response took %d writes (sizes %v), want %d", len(writes), writeSizes(writes), tc.writes)
			}
			if tc.writes == 2 && len(writes[0]) != headerBlockEnd(wire) {
				t.Fatalf("first write is not the header block alone (%d bytes)", len(writes[0]))
			}
		})
	}
}

// The responses that are not a header block plus an in-memory body keep
// the header block in a write of its own, as before.
func TestResponseHeaderBlockAloneWhenNotCoalesced(t *testing.T) {
	s := NewServer()
	s.Get("/hello", func(ctx Context) error { return ctx.WriteString("hello") })
	s.Get("/no-content", func(ctx Context) error {
		return ctx.SetStatus(204).WriteString("dropped")
	})
	s.Get("/not-modified", func(ctx Context) error {
		return ctx.SetStatus(304).WriteString("dropped")
	})
	s.Get("/chunked", func(ctx Context) error {
		return Stream(ctx, strings.NewReader("streamed"), -1)
	})
	addr, logs := serveRecorded(t, s)

	cases := []struct {
		name, method, raw, body string
	}{
		{"HEAD", "HEAD", "HEAD /hello HTTP/1.1\r\nHost: t\r\n\r\n", ""},
		{"204", "GET", "GET /no-content HTTP/1.1\r\nHost: t\r\n\r\n", ""},
		{"304", "GET", "GET /not-modified HTTP/1.1\r\nHost: t\r\n\r\n", ""},
		{"chunked stream", "GET", "GET /chunked HTTP/1.1\r\nHost: t\r\n\r\n", "streamed"},
		// HTTP/1.0 cannot read chunked, so the stream goes out unframed and
		// the close ends it.
		{"HTTP/1.0 unframed", "GET", "GET /chunked HTTP/1.0\r\n\r\n", "streamed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wire, _, writes := recordedRoundTrip(t, addr, logs, tc.method, tc.raw)
			if !bytes.Equal(bytes.Join(writes, nil), wire) {
				t.Fatalf("the writes logged are not the bytes received")
			}
			head := headerBlockEnd(wire)
			if head < 0 || len(writes) == 0 || len(writes[0]) != head {
				t.Fatalf("first write is not the header block alone (sizes %v, head %d)", writeSizes(writes), head)
			}
			if tc.body == "" && len(writes) != 1 {
				t.Fatalf("bodyless response took %d writes (sizes %v)", len(writes), writeSizes(writes))
			}
			if tc.body != "" && !bytes.Contains(wire[head:], []byte(tc.body)) {
				t.Fatalf("body %q missing from %q", tc.body, wire[head:])
			}
		})
	}
}

// A sized stream after an in-memory body: the in-memory part rides with
// the header block, and the stream follows in writes of its own (by
// sendfile, for a file on plain TCP).
func TestResponseSizedStreamAfterCoalescedBody(t *testing.T) {
	s := NewServer()
	s.Get("/mixed", func(ctx Context) error {
		if err := ctx.WriteString("pre-"); err != nil {
			return err
		}
		return Stream(ctx, strings.NewReader("streamed"), int64(len("streamed")))
	})
	addr, logs := serveRecorded(t, s)

	wire, resp, writes := recordedRoundTrip(t, addr, logs, "GET", "GET /mixed HTTP/1.1\r\nHost: t\r\n\r\n")
	if resp.ContentLength != int64(len("pre-streamed")) {
		t.Fatalf("Content-Length %d", resp.ContentLength)
	}
	head := headerBlockEnd(wire)
	if got := string(wire[head:]); got != "pre-streamed" {
		t.Fatalf("body %q", got)
	}
	if !bytes.Equal(bytes.Join(writes, nil), wire) {
		t.Fatalf("the writes logged are not the bytes received")
	}
	if len(writes) < 2 || string(writes[0][head:]) != "pre-" {
		t.Fatalf("want header block + in-memory body, then the stream (sizes %v)", writeSizes(writes))
	}
}

func writeSizes(writes [][]byte) []int {
	n := make([]int, len(writes))
	for i, w := range writes {
		n[i] = len(w)
	}
	return n
}

// A body at the coalescing cap grows respBuf to hold it, and the growth
// must be kept for the next request rather than dropped by Clean (N-041's
// retention cap) and paid for again: coalesceBodyMax, plus room for the
// headers, has to stay under maxRetainedBuf.
func TestCoalescedRespBufKeptByClean(t *testing.T) {
	if coalesceBodyMax+64<<10 > maxRetainedBuf {
		t.Fatalf("coalesceBodyMax %d leaves too little room under maxRetainedBuf %d", coalesceBodyMax, maxRetainedBuf)
	}
	s := NewServer()
	body := bytes.Repeat([]byte("c"), coalesceBodyMax)
	s.Get("/at-cap", func(ctx Context) error { return ctx.Bytes(body) })

	ctx := s.newContext()
	ctx.request.baseCtx = s.baseContext()
	s.handleRequest(ctx, "GET", "/at-cap", io.Discard)
	grown := ctx.respBuf.Cap()
	if grown < coalesceBodyMax {
		t.Fatalf("respBuf capacity %d: the body was not coalesced into it", grown)
	}

	ctx.Clean()

	if c := ctx.respBuf.Cap(); c != grown {
		t.Fatalf("respBuf capacity %d after Clean, want %d kept", c, grown)
	}
}

// A small StaticFS file is held in memory, so it goes out as a small body
// does: in the header block's Write (P-01). It used to be handed to Stream
// as a bytes.Reader, which kept the header block on its own, so every
// small asset cost two syscalls on plain TCP and two records on TLS. A
// file over coalesceBodyMax still follows the header block, as any large
// body does, in one Write from the file's bytes: through Stream it was
// copied through io.Copy's buffer, a fresh one per response, in 32 KB
// Writes.
func TestStaticFSSmallFileOneWrite(t *testing.T) {
	css := []byte(strings.Repeat(".card { margin: 0 auto; padding: 4px 8px; }\n", 60)) // ~2.6 KB, gzips well
	big := make([]byte, 10*coalesceBodyMax)                                            // past io.Copy's 32 KB buffer
	for i := range big {
		big[i] = byte(i * 7 % 251) // .bin: a type StaticFS never compresses
	}
	fsys := fstest.MapFS{"app.css": {Data: css}, "big.bin": {Data: big}}
	// With a WriteTimeout the response goes through deadlineWriter, which
	// cuts a Write into writeSlice pieces: the large body is still one.
	for _, opts := range []ServerOptions{{}, {WriteTimeout: 5 * time.Second}} {
		s := NewServer(opts)
		s.StaticFS("/s/", fsys, 1)
		addr, logs := serveRecorded(t, s)
		t.Run("WriteTimeout="+opts.WriteTimeout.String(), func(t *testing.T) {
			staticFSWrites(t, addr, logs, css, big)
		})
	}
}

func staticFSWrites(t *testing.T, addr string, logs <-chan *writeLog, css, big []byte) {

	req := func(method, path string, extra ...string) string {
		r := method + " " + path + " HTTP/1.1\r\nHost: t\r\n"
		for i := 0; i+1 < len(extra); i += 2 {
			r += extra[i] + ": " + extra[i+1] + "\r\n"
		}
		return r + "\r\n"
	}
	tag := contentETag(css, "")

	for _, tc := range []struct {
		name, method, raw string
		wantStatus        int
		wantBody          []byte // after decoding a gzip body
		gzip              bool
		oneWrite          bool
	}{
		{"gzip copy", "GET", req("GET", "/s/app.css", "Accept-Encoding", "gzip"), 200, css, true, true},
		{"identity", "GET", req("GET", "/s/app.css"), 200, css, false, true},
		{"range", "GET", req("GET", "/s/app.css", "Range", "bytes=10-109"), 206, css[10:110], false, true},
		{"head", "HEAD", req("HEAD", "/s/app.css"), 200, nil, false, true},
		{"304", "GET", req("GET", "/s/app.css", "If-None-Match", tag), 304, nil, false, true},
		{"over the cap", "GET", req("GET", "/s/big.bin"), 200, big, false, false},
		{"head over the cap", "HEAD", req("HEAD", "/s/big.bin"), 200, nil, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wire, resp, writes := recordedRoundTrip(t, addr, logs, tc.method, tc.raw)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			body := wire[headerBlockEnd(wire):]
			if tc.gzip {
				if resp.Header.Get("Content-Encoding") != "gzip" {
					t.Fatalf("Content-Encoding %q, want gzip", resp.Header.Get("Content-Encoding"))
				}
				body = gunzip(t, body)
			}
			if !bytes.Equal(body, tc.wantBody) {
				t.Errorf("body is %d bytes, want %d", len(body), len(tc.wantBody))
			}
			if tc.method == "HEAD" && resp.ContentLength != int64(len(css)) && resp.ContentLength != int64(len(big)) {
				t.Errorf("HEAD Content-Length %d, want the file's", resp.ContentLength)
			}
			sizes := writeSizes(writes)
			switch {
			case tc.oneWrite && len(writes) != 1:
				t.Errorf("sent in %d Writes %v, want one", len(writes), sizes)
			case !tc.oneWrite && (len(writes) != 2 || headerBlockEnd(writes[0]) != len(writes[0])):
				t.Errorf("Writes %v: want the header block alone, then the body in one", sizes)
			}
		})
	}
}

// The in-memory body is a copy of the file, not the file: a middleware that
// rewrites the response body in place after Next() changes that response
// alone. Were the pooled body to alias the fsFile's bytes, the scribble
// would be served to every later request for the file (and Clean would
// let the next request's Write append over it).
func TestStaticFSBodyNotShared(t *testing.T) {
	css := []byte(strings.Repeat("body { color: #333; }\n", 20))
	s := NewServer()
	s.Use(func(ctx Context) error {
		err := ctx.Next()
		if ctx.Request().Header("X-Scribble") != "" {
			b := ctx.Response().Body()
			for i := range b {
				b[i] = 'X'
			}
		}
		return err
	})
	// big is over coalesceBodyMax: a memoryStream, which Body() reads into
	// the response's own buffer.
	// Counted lines, so a reader that lost or repeated a piece shows.
	var bigB strings.Builder
	for i := 0; bigB.Len() < 2*coalesceBodyMax; i++ {
		fmt.Fprintf(&bigB, "line %d\n", i)
	}
	big := []byte(bigB.String())
	s.StaticFS("/s/", fstest.MapFS{"a.css": {Data: css}, "big.bin": {Data: big}}, 1)

	for _, f := range []struct {
		path string
		data []byte
	}{{"/s/a.css", css}, {"/s/big.bin", big}} {
		scribbled := s.Request("GET", f.path, []Header{{Key: "X-Scribble", Value: "1"}}, nil)
		if want := bytes.Repeat([]byte("X"), len(f.data)); !bytes.Equal(scribbled.Body(), want) {
			t.Fatalf("%s: the middleware's own response is %d bytes, not all X", f.path, len(scribbled.Body()))
		}
		for i := range 3 {
			if r := s.Request("GET", f.path, nil, nil); !bytes.Equal(r.Body(), f.data) {
				t.Fatalf("%s: request %d after the scribble got %d bytes, not the file", f.path, i, len(r.Body()))
			}
		}
	}
}

// sendFileBytes replaces a pending stream, as Stream does: the file is the
// body, and the stream is closed unread rather than sent after it.
func TestSendFileBytesReplacesPendingStream(t *testing.T) {
	s := NewServer()
	pending := &closeRecorder{Reader: strings.NewReader("stale")}
	s.Get("/x", func(ctx Context) error {
		_ = Stream(ctx, pending, 5)
		return sendFileBytes(ctx, []byte("file"))
	})
	if r := s.Request("GET", "/x", nil, nil); string(r.Body()) != "file" {
		t.Errorf("body %q, want the file alone", r.Body())
	}
	if !pending.closed.Load() {
		t.Error("the pending stream was not closed")
	}
}

// closeRecorder is a stream that notes being closed.
type closeRecorder struct {
	io.Reader
	closed atomic.Bool
}

func (c *closeRecorder) Close() error { c.closed.Store(true); return nil }
