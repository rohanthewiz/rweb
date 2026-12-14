package rweb

// Tests for Proxy's request body (N-057): a large upload is streamed to the
// upstream from the client's connection (proxyRequestBody, proxy.go) instead
// of being buffered first, a small one is still buffered, and the ways a
// streamed upload can end early leave the client with the right answer and
// the server with nothing stuck.
//
// The upstream is an httptest.Server; the proxy is served over a raw
// loopback listener (serveTest) and spoken to byte by byte.

import (
	"bufio"
	"bytes"
	stdctx "context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

// uploadProxy serves a proxy to upstream under /up and returns its address
// and a counter holding how many body bytes the proxy had buffered for the
// last request when its handler returned.
func uploadProxy(t *testing.T, upstream *httptest.Server, opts ServerOptions) (addr string, held *atomic.Int64) {
	t.Helper()
	return uploadProxyOver(t, upstream, opts, transports[0])
}

// uploadProxyOver is uploadProxy with the client side on the given transport.
func uploadProxyOver(t *testing.T, upstream *httptest.Server, opts ServerOptions, tr transport) (addr string, held *atomic.Int64) {
	t.Helper()
	held = &atomic.Int64{}
	s := NewServer(opts)
	s.Use(func(ctx Context) error {
		err := ctx.Next()
		held.Store(int64(bufferedLen(ctx)))
		return err
	})
	if err := s.Proxy("/up", upstream.URL, 1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.closeProxyIdleConns)
	return serveTest(t, s, tr), held
}

// hashingUpstream reads each request body to its end and answers with what
// it saw: the byte count, the hash, and how the body was framed.
func hashingUpstream(t *testing.T) *httptest.Server {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := sha256.New()
		n, err := io.Copy(h, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, "%d %s cl=%d te=%v", n, hex.EncodeToString(h.Sum(nil)), r.ContentLength, r.TransferEncoding)
	}))
	t.Cleanup(up.Close)
	return up
}

// A 3 MB upload passes through the proxy without being held: with a
// Content-Length not a byte of it is buffered and the upstream gets the same
// length; chunked, only the first 256 KB the proxy reads before deciding to
// stream, and the upstream gets it chunked. The connection then serves the
// next request, since the upstream read the upload to its end.
func TestProxyStreamsLargeUpload(t *testing.T) {
	data := bytes.Repeat([]byte("proxied-upload--"), 3<<20/16)
	for _, tc := range []struct {
		framing  string
		wantHeld int64
		wantSeen string
	}{
		{"content-length", 0, fmt.Sprintf("%d %s cl=%d te=[]", len(data), sum(data), len(data))},
		{"chunked", proxyBufferBodyMax, fmt.Sprintf("%d %s cl=-1 te=[chunked]", len(data), sum(data))},
	} {
		t.Run(tc.framing, func(t *testing.T) {
			addr, held := uploadProxy(t, hashingUpstream(t), ServerOptions{})
			c := dialTest(t, addr, transports[0])
			br := bufio.NewReader(c)

			head := "POST /up/store HTTP/1.1\r\nHost: test\r\n"
			body := data
			if tc.framing == "chunked" {
				head += "Transfer-Encoding: chunked\r\n\r\n"
				body = chunkedBody(data, 90_000)
			} else {
				head += fmt.Sprintf("Content-Length: %d\r\n\r\n", len(data))
			}
			go func() {
				_, _ = io.WriteString(c, head)
				_, _ = c.Write(body)
			}()

			resp, got := readResp(t, br)
			if resp.StatusCode != 200 || got != tc.wantSeen {
				t.Fatalf("got %d %q, want %q", resp.StatusCode, got, tc.wantSeen)
			}
			if resp.Close {
				t.Fatal("Connection: close after an upload the upstream read to its end")
			}
			if held.Load() != tc.wantHeld {
				t.Fatalf("proxy buffered %d bytes of the upload, want %d", held.Load(), tc.wantHeld)
			}

			// Keep-alive: a second, small upload on the same connection.
			writeAll(t, c, "POST /up/store HTTP/1.1\r\nHost: test\r\nContent-Length: 5\r\n\r\nhello")
			if code, got := readBody(t, br); code != 200 || !strings.HasPrefix(got, "5 "+sum([]byte("hello"))) {
				t.Fatalf("second request on the connection: %d %q", code, got)
			}
		})
	}
}

// A small body is buffered as before, and so reaches the upstream with a
// Content-Length even when the client sent it chunked.
func TestProxyBuffersSmallUpload(t *testing.T) {
	data := bytes.Repeat([]byte("s"), 5000)
	addr, held := uploadProxy(t, hashingUpstream(t), ServerOptions{})
	c := dialTest(t, addr, transports[0])
	writeAll(t, c, "POST /up/store HTTP/1.1\r\nHost: test\r\nTransfer-Encoding: chunked\r\n\r\n"+string(chunkedBody(data, 700)))
	want := fmt.Sprintf("%d %s cl=%d te=[]", len(data), sum(data), len(data))
	if code, got := readBody(t, bufio.NewReader(c)); code != 200 || got != want {
		t.Fatalf("got %d %q, want %q", code, got, want)
	}
	if held.Load() != int64(len(data)) {
		t.Fatalf("proxy held %d bytes, want the whole %d", held.Load(), len(data))
	}
}

// The upstream answers without reading the upload, while the client is
// still in the middle of sending it. The client gets that answer, marked
// "Connection: close", and the connection closes; nothing waits for the
// rest of the 20 MB. Over TLS as well: the upload's read is parked in the
// client's connection when the request ends, and is woken with a read
// deadline, which a tls.Conn has to survive long enough for the close.
func TestProxyUpstreamAnswersBeforeUploadEnds(t *testing.T) {
	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "not for you", http.StatusForbidden)
			}))
			t.Cleanup(up.Close)
			addr, _ := uploadProxyOver(t, up, ServerOptions{}, tr)
			c := dialTest(t, addr, tr)
			br := bufio.NewReader(c)

			// The head, 300 KB of the body, and then silence.
			writeAll(t, c, "POST /up/store HTTP/1.1\r\nHost: test\r\nContent-Length: 20971520\r\n\r\n"+strings.Repeat("u", 300_000))
			resp, body := readResp(t, br)
			if resp.StatusCode != 403 || !strings.Contains(body, "not for you") || !resp.Close {
				t.Fatalf("got %d %q close=%v; want the upstream's 403 and close", resp.StatusCode, body, resp.Close)
			}
			expectConnClosed(t, c, br)
		})
	}
}

// The client's "Expect: 100-continue" reaches the upstream for a streamed
// upload, so the upstream decides whether the body is sent at all: one that
// refuses on the headers stops the upload at the client (no 100 Continue,
// just the refusal), and one that reads the body has the client told to
// send it.
func TestProxyPassesExpectContinueOn(t *testing.T) {
	const size = 1 << 20
	head := fmt.Sprintf("POST /up/store HTTP/1.1\r\nHost: test\r\nContent-Length: %d\r\nExpect: 100-continue\r\n\r\n", size)

	t.Run("upstream refuses", func(t *testing.T) {
		var sawExpect atomic.Value
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			sawExpect.Store(r.Header.Get("Expect"))
			http.Error(w, "who are you", http.StatusUnauthorized)
		}))
		t.Cleanup(up.Close)
		addr, _ := uploadProxy(t, up, ServerOptions{})
		c := dialTest(t, addr, transports[0])
		writeAll(t, c, head)
		got, _ := readUntilClosed(c)
		if !strings.HasPrefix(got, "HTTP/1.1 401 ") {
			t.Fatalf("first line %q, want the upstream's 401 with no 100 Continue before it", firstLine(got))
		}
		if v, _ := sawExpect.Load().(string); !strings.EqualFold(v, "100-continue") {
			t.Fatalf("upstream saw Expect %q", v)
		}
	})

	t.Run("upstream accepts", func(t *testing.T) {
		addr, _ := uploadProxy(t, hashingUpstream(t), ServerOptions{})
		c := dialTest(t, addr, transports[0])
		br := bufio.NewReader(c)
		writeAll(t, c, head)
		expectInterim(t, c, br)
		data := bytes.Repeat([]byte("e"), size)
		go func() { _, _ = c.Write(data) }()
		if code, got := readBody(t, br); code != 200 || !strings.HasPrefix(got, fmt.Sprintf("%d %s", size, sum(data))) {
			t.Fatalf("got %d %q", code, got)
		}
	})
}

// The client goes away in the middle of a streamed upload: the upstream's
// read of the body fails (it does not see a short body as a whole one), and
// the proxy is left able to serve the next client.
func TestProxyClientLeavesMidUpload(t *testing.T) {
	upErr := make(chan error, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			_, err := io.Copy(io.Discard, r.Body)
			upErr <- err
			return
		}
		_, _ = io.WriteString(w, "alive")
	}))
	t.Cleanup(up.Close)
	addr, _ := uploadProxy(t, up, ServerOptions{})

	c := dialTest(t, addr, transports[0])
	writeAll(t, c, "POST /up/store HTTP/1.1\r\nHost: test\r\nContent-Length: 2097152\r\n\r\n"+strings.Repeat("u", 400_000))
	time.Sleep(settle) // let the upload reach the upstream
	_ = c.Close()

	if err := recv(t, upErr, "upstream's body read to end"); err == nil {
		t.Fatal("upstream read a cut-short upload to a clean end")
	}

	c2 := dialTest(t, addr, transports[0])
	writeAll(t, c2, getReq("/up/ping"))
	if code, got := readBody(t, bufio.NewReader(c2)); code != 200 || got != "alive" {
		t.Fatalf("proxy after the abandoned upload: %d %q", code, got)
	}
}

// A streamed chunked upload that turns out malformed past the part the proxy
// buffered: the client is answered 400 by the server, as for any malformed
// body, not 502 for an upstream that did nothing wrong.
func TestProxyStreamedUploadMalformedIs400(t *testing.T) {
	addr, _ := uploadProxy(t, hashingUpstream(t), ServerOptions{})
	c := dialTest(t, addr, transports[0])

	good := chunkedBody(bytes.Repeat([]byte("g"), 400_000), 50_000)
	good = good[:len(good)-len("0\r\n\r\n")] // drop the last-chunk marker
	go func() {
		_, _ = io.WriteString(c, "POST /up/store HTTP/1.1\r\nHost: test\r\nTransfer-Encoding: chunked\r\n\r\n")
		_, _ = c.Write(good)
		_, _ = io.WriteString(c, "5\r\nhelloXX\r\n0\r\n\r\n") // chunk data not followed by CRLF
	}()
	got, _ := readUntilClosed(c)
	if !strings.HasPrefix(got, "HTTP/1.1 400 ") {
		t.Fatalf("got %q, want 400", firstLine(got))
	}
}

// --- the body buffer handed to the upstream request (R-03) ------------------
//
// Go's Transport writes a request body on a goroutine of its own, and may go
// on reading it after client.Do has returned: an upstream that answers before
// it has taken the whole upload is sent the rest for as long as the Transport
// keeps the connection (RoundTrip "may close the body in a separate goroutine
// even after RoundTrip returns"). The body Proxy hands it is the context's
// pooled request.body: the whole of a buffered body, or the buffered head of
// a streamed one. These tests hold the Transport's write partway through the
// upload until the client's request is over, then let it go on, and look at
// what became of that buffer.

// heldUpload is the upstream side of those tests. The upstream answers 401
// as soon as it has a request's head, without reading the body. Between it
// and the proxy's Transport sits a tap (heldConn) that records every byte
// written upstream, and holds the write that takes the total past gateAt, as
// an upstream that has stopped reading would. unblock lets that write
// return, reporting success whatever became of the connection meanwhile (the
// Transport closes it when it gives up on the upload), so the Transport
// carries on reading the body as it would for an upstream that resumed
// reading. wrote is closed once the Transport has finished writing the
// request, or given up on it: from then on, sent holds all it took from the
// body.
type heldUpload struct {
	gateAt  int
	release chan struct{}
	unblock func()
	wrote   chan struct{}

	mu   sync.Mutex
	sent []byte
	held bool // a write has been held at the gate
}

// heldUploadProxy mounts a proxy under /up on s, its upstream behind a
// heldUpload. Call it before s serves anything: it swaps the proxy client's
// dialer and transport.
func heldUploadProxy(t *testing.T, s *Server, gateAt int) *heldUpload {
	t.Helper()
	h := &heldUpload{gateAt: gateAt, release: make(chan struct{}), wrote: make(chan struct{})}
	var releaseOnce sync.Once
	h.unblock = func() { releaseOnce.Do(func() { close(h.release) }) }
	// Never leave the Transport's write goroutine parked past the test.
	t.Cleanup(h.unblock)

	if err := s.Proxy("/up", "http://"+earlyRefusingUpstream(t), 1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.closeProxyIdleConns)

	client := s.proxyHTTPClient()
	tr := client.Transport.(*http.Transport)
	tr.DialContext = func(ctx stdctx.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &heldConn{Conn: c, h: h}, nil
	}
	// WroteRequest is called when the Transport's write of the request
	// returns, whether it wrote the whole body or a body read failed.
	var wroteOnce sync.Once
	client.Transport = tracedTransport{tr, &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) { wroteOnce.Do(func() { close(h.wrote) }) },
	}}
	return h
}

// upstreamBody is what the Transport wrote upstream after the request head.
func (h *heldUpload) upstreamBody() []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	if i := bytes.Index(h.sent, []byte("\r\n\r\n")); i >= 0 {
		return bytes.Clone(h.sent[i+4:])
	}
	return nil
}

func (h *heldUpload) wasHeld() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.held
}

// heldConn is the proxy Transport's connection to the upstream, tapped and
// gated for a heldUpload.
type heldConn struct {
	net.Conn
	h *heldUpload
}

func (c *heldConn) Write(p []byte) (int, error) {
	h := c.h
	h.mu.Lock()
	h.sent = append(h.sent, p...)
	hold := !h.held && len(h.sent) > h.gateAt
	h.held = h.held || hold
	h.mu.Unlock()
	if !hold {
		return c.Conn.Write(p)
	}
	<-h.release
	_, _ = c.Conn.Write(p)
	return len(p), nil
}

// tracedTransport sends each request through the Transport with a
// ClientTrace attached. The embedded Transport keeps CloseIdleConnections
// working for closeProxyIdleConns.
type tracedTransport struct {
	*http.Transport
	trace *httptrace.ClientTrace
}

func (t tracedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return t.Transport.RoundTrip(r.WithContext(httptrace.WithClientTrace(r.Context(), t.trace)))
}

// earlyRefusingUpstream is a raw upstream that answers each request 401 as
// soon as it has read the head, then discards whatever else arrives. It
// returns its address.
func earlyRefusingUpstream(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				if _, err := http.ReadRequest(br); err != nil {
					return
				}
				_, _ = io.WriteString(c, "HTTP/1.1 401 Unauthorized\r\nContent-Length: 4\r\n\r\nnope")
				_, _ = io.Copy(io.Discard, br)
			}()
		}
	}()
	return ln.Addr().String()
}

// patterned is n bytes of s, repeated.
func patterned(s string, n int) []byte {
	return bytes.Repeat([]byte(s), n/len(s)+1)[:n]
}

// A buffered upload (up to 256 KB) is the context's own request.body, and
// the context serves the connection's next request with the same buffer.
// Here the upstream answers before taking the upload, the answer is relayed,
// and the next request on the connection has its body read, all while the
// Transport is still in the middle of the first upload. What the Transport
// sends upstream after that must still be the first upload, never the
// second request's bytes (on another connection, through the context pool,
// they would be another client's).
func TestProxyBufferedUploadNotOverwrittenByNextRequest(t *testing.T) {
	const size = 200_000 // under proxyBufferBodyMax: buffered whole
	first := patterned("abcdefghijklmnopqrstuvwxyz", size)
	second := patterned("ABCDEFGHIJKLMNOPQRSTUVWXYZ0123", size) // differs from first at every offset

	s := NewServer(ServerOptions{})
	h := heldUploadProxy(t, s, 64<<10)
	gotSecond := make(chan int, 1)
	finish := make(chan struct{})
	s.Post("/sink", func(ctx Context) error {
		gotSecond <- len(ctx.Request().Body())
		<-finish // the second body stays in its buffer until the Transport is done
		return ctx.WriteString("ok")
	})
	addr := serveTest(t, s, transports[0])
	var finishOnce sync.Once
	endSink := func() { finishOnce.Do(func() { close(finish) }) }
	t.Cleanup(endSink)

	c := dialTest(t, addr, transports[0])
	br := bufio.NewReader(c)
	go func() {
		_, _ = fmt.Fprintf(c, "POST /up/a HTTP/1.1\r\nHost: test\r\nContent-Length: %d\r\n\r\n", size)
		_, _ = c.Write(first)
	}()
	resp, body := readResp(t, br)
	if resp.StatusCode != 401 || body != "nope" || resp.Close {
		t.Fatalf("got %d %q close=%v; want the upstream's 401, connection kept", resp.StatusCode, body, resp.Close)
	}

	go func() {
		_, _ = fmt.Fprintf(c, "POST /sink HTTP/1.1\r\nHost: test\r\nContent-Length: %d\r\n\r\n", size)
		_, _ = c.Write(second)
	}()
	if n := recv(t, gotSecond, "the second request's body"); n != size {
		t.Fatalf("second request's body: %d bytes, want %d", n, size)
	}
	h.unblock()
	recv(t, h.wrote, "the Transport to end its write of the first upload")
	endSink()
	if code, got := readBody(t, br); code != 200 || got != "ok" {
		t.Fatalf("second request: %d %q", code, got)
	}

	if !h.wasHeld() {
		t.Fatal("the Transport was never held mid-upload; the test proves nothing")
	}
	up := h.upstreamBody()
	for i := range up {
		if up[i] != first[i] {
			t.Fatalf("upstream was sent %q at offset %d of the first upload: the next request's bytes, read from the pooled body buffer after it was reused",
				up[i:min(i+16, len(up))], i)
		}
	}
}

// A chunked upload too long to buffer is streamed, but what the proxy read
// before deciding so (the first 256 KB) is in the context's request.body and
// goes upstream first. When the upstream answers before taking it, the
// client's request ends with its connection (Connection: close), and the
// context goes back to the pool, for any connection to fill its body buffer,
// while the Transport may still be reading that part. So the context must
// come back without it.
func TestProxyStreamedUploadPrefixNotKeptByContext(t *testing.T) {
	const size = 512 << 10
	s := NewServer(ServerOptions{})
	type lent struct {
		ctx *context
		buf *byte // request.body's array when the handlers returned
	}
	seen := make(chan lent, 1)
	s.Use(func(ctx Context) error {
		err := ctx.Next()
		c := ctx.(*context)
		seen <- lent{c, unsafe.SliceData(c.request.body)}
		return err
	})
	heldUploadProxy(t, s, 64<<10)

	// One connection served by hand, to know when its request loop has
	// ended: by then its context has been cleaned and put back in the pool.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	served := make(chan struct{})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		s.handleConnection(conn)
		close(served)
	}()

	c := dialTest(t, ln.Addr().String(), transports[0])
	br := bufio.NewReader(c)
	go func() {
		_, _ = io.WriteString(c, "POST /up/a HTTP/1.1\r\nHost: test\r\nTransfer-Encoding: chunked\r\n\r\n")
		// One chunk: the proxy's buffer then grows to exactly 256 KB, a
		// size the context would keep.
		_, _ = c.Write(chunkedBody(patterned("abcdefghijklmnopqrstuvwxyz", size), size))
	}()
	resp, body := readResp(t, br)
	if resp.StatusCode != 401 || body != "nope" || !resp.Close {
		t.Fatalf("got %d %q close=%v; want the upstream's 401 and close", resp.StatusCode, body, resp.Close)
	}
	expectConnClosed(t, c, br)
	_ = c.Close() // ends the server's lingering close at once

	l := recv(t, seen, "the proxied request")
	if l.buf == nil {
		t.Fatal("the proxy buffered none of the upload; the test proves nothing")
	}
	recv(t, served, "the connection's request loop to end")
	if unsafe.SliceData(l.ctx.request.body) == l.buf {
		t.Fatalf("the context went back to the pool holding the upload's buffered part (cap %d), which the Transport may still be reading",
			cap(l.ctx.request.body))
	}
}

// A proxied request without a body lends nothing: net/http sends no body and
// never sees the buffer, so the context keeps its pooled buffer for the next
// request instead of allocating a new one.
func TestProxyBodylessRequestLendsNothing(t *testing.T) {
	s := NewServer(ServerOptions{})
	lent := make(chan bool, 1)
	s.Use(func(ctx Context) error {
		err := ctx.Next()
		lent <- ctx.(*context).request.bodyLent
		return err
	})
	if err := s.Proxy("/up", hashingUpstream(t).URL, 1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.closeProxyIdleConns)
	c := dialTest(t, serveTest(t, s, transports[0]), transports[0])
	writeAll(t, c, getReq("/up/x"))
	if code, got := readBody(t, bufio.NewReader(c)); code != 200 {
		t.Fatalf("proxied GET: %d %q", code, got)
	}
	if recv(t, lent, "the proxied GET") {
		t.Fatal("a proxied GET marked its empty body buffer lent: the context would drop its pooled buffer for nothing")
	}
}
