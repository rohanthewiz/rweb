package rweb

// Tests for the body accessors while Proxy's upstream request holds the body
// (N-090). A streamed upload is read by the Transport on its own goroutine
// (proxyRequestBody, proxy.go), and request.lazy.lease marks that the body's
// reading state, the bufio.Reader and the connection's reads are that
// goroutine's until settleBody or writeResponse ends the lease. A middleware
// around a Proxy route runs its code after ctx.Next() inside that window, so
// whatever it asks of the body must be answered without touching any of it.
//
// Run these with -race: before the fix, Body() in such a middleware read
// the connection alongside the Transport's parked Read (the response never
// came, since the client had stopped sending), and BodyErr read lazy.err
// with no ordering against the goroutine writing it.

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// leaseView is what a middleware around a Proxy route was given when it asked
// for the request body after ctx.Next().
type leaseView struct {
	body      []byte
	bodyErr   error
	readN     int
	readErr   error // a fresh BodyReader's first Read
	postValue string
	formValue string
	fileErr   error // GetFormFile's
	took      time.Duration
}

// lookAtBody calls every body accessor a middleware could, in the order a
// logging or audit middleware might, and records what each gave.
func lookAtBody(ctx Context) leaseView {
	start := time.Now()
	rq := ctx.Request()
	var v leaseView
	v.body = rq.Body()
	v.bodyErr = rq.BodyErr()
	v.readN, v.readErr = rq.BodyReader().Read(make([]byte, 512))
	v.postValue = rq.GetPostValue("a")
	v.formValue = rq.FormValue("a")
	_, _, v.fileErr = rq.GetFormFile("f")
	v.took = time.Since(start)
	return v
}

// leaseProxy serves a Proxy to upstream under /up, inside a middleware that
// looks at the body (lookAtBody) once the proxy's handler has returned and
// sends what it saw on the returned channel. With a hold channel, the
// middleware then waits for it to close before it returns.
func leaseProxy(t *testing.T, upstream *httptest.Server, hold <-chan struct{}) (addr string, seen <-chan leaseView) {
	t.Helper()
	ch := make(chan leaseView, 8)
	s := NewServer(ServerOptions{})
	s.Use(func(ctx Context) error {
		err := ctx.Next()
		ch <- lookAtBody(ctx)
		if hold != nil {
			select {
			case <-hold:
			case <-time.After(waitFor):
				t.Error("the middleware's hold was not released")
			}
		}
		return err
	})
	if err := s.Proxy("/up", upstream.URL, 1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.closeProxyIdleConns)
	return serveTest(t, s, transports[0]), ch
}

// expectBodyProxied checks that every accessor answered "the body is
// Proxy's": nothing returned, ErrBodyProxied where there is an error to
// return, and at once.
func expectBodyProxied(t *testing.T, v leaseView, multipart bool) {
	t.Helper()
	if v.body != nil {
		t.Errorf("Body() returned %d bytes during the lease, want nil", len(v.body))
	}
	if !errors.Is(v.bodyErr, ErrBodyProxied) {
		t.Errorf("BodyErr() = %v, want ErrBodyProxied", v.bodyErr)
	}
	if v.readN != 0 || !errors.Is(v.readErr, ErrBodyProxied) {
		t.Errorf("BodyReader().Read = %d, %v; want 0, ErrBodyProxied", v.readN, v.readErr)
	}
	if v.postValue != "" || v.formValue != "" {
		t.Errorf("GetPostValue %q, FormValue %q; want both empty", v.postValue, v.formValue)
	}
	if multipart && !errors.Is(v.fileErr, ErrBodyProxied) {
		t.Errorf("GetFormFile error = %v, want ErrBodyProxied", v.fileErr)
	}
	if v.took > time.Second {
		t.Errorf("the accessors took %v: something waited on the client's connection", v.took)
	}
}

// The upstream answers without reading the upload, and the client stops
// sending after 300 KB of a 20 MB body, so the Transport's Read of the body
// is parked in the client's connection when the middleware asks for the
// body. The middleware gets nothing, at once, whichever form accessor it
// uses, and the client gets the upstream's answer and a close, as it does
// without the middleware (TestProxyUpstreamAnswersBeforeUploadEnds).
func TestProxyLeaseUnfinishedBodyAccessors(t *testing.T) {
	for _, tc := range []struct {
		name, contentType string
		multipart         bool
	}{
		{"urlencoded", "application/x-www-form-urlencoded", false},
		{"multipart", "multipart/form-data; boundary=XyZ", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "not for you", http.StatusForbidden)
			}))
			t.Cleanup(up.Close)
			addr, seen := leaseProxy(t, up, nil)
			c := dialTest(t, addr, transports[0])
			br := bufio.NewReader(c)

			writeAll(t, c, "POST /up/store HTTP/1.1\r\nHost: test\r\nContent-Type: "+tc.contentType+
				"\r\nContent-Length: 20971520\r\n\r\na=1&"+strings.Repeat("u", 300_000))
			_ = c.SetReadDeadline(time.Now().Add(waitFor))
			resp, body := readResp(t, br)
			if resp.StatusCode != 403 || !strings.Contains(body, "not for you") || !resp.Close {
				t.Fatalf("got %d %q close=%v; want the upstream's 403 and close", resp.StatusCode, body, resp.Close)
			}
			expectConnClosed(t, c, br)
			expectBodyProxied(t, recv(t, seen, "the middleware's look at the body"), tc.multipart)
		})
	}
}

// The upstream answers at once and then reads the whole upload (full
// duplex), so the Transport is still reading the client's body, and writing
// its reading state, while the middleware asks for it: the case where a
// read of that state from the handler side is a race, not merely a wrong
// answer. The middleware holds until the upstream has read the upload, so
// the Transport's write of the body's end (finishBody) falls before the
// chain ends: settleBody's lease.finished() takes the lease's mutex, which
// would order any later write after the middleware's reads, and a parked
// Read writes nothing until detach, which orders it too. The middleware
// gets nothing; the client gets the upstream's whole answer.
func TestProxyLeaseFullDuplexUpload(t *testing.T) {
	uploaded := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		h := sha256.New()
		n, err := io.Copy(h, r.Body)
		close(uploaded)
		fmt.Fprintf(w, "%d %s %v", n, hex.EncodeToString(h.Sum(nil)), err)
	}))
	t.Cleanup(up.Close)
	addr, seen := leaseProxy(t, up, uploaded)
	c := dialTest(t, addr, transports[0])
	br := bufio.NewReader(c)

	// In 64 KB pieces a few milliseconds apart, so the upload is still on
	// its way when the upstream's headers come back and the middleware runs.
	const size, piece = 2 << 20, 64 << 10
	data := bytes.Repeat([]byte("d"), size)
	go func() {
		_, _ = fmt.Fprintf(c, "POST /up/store HTTP/1.1\r\nHost: test\r\nContent-Type: multipart/form-data; boundary=XyZ\r\nContent-Length: %d\r\n\r\n", size)
		for off := 0; off < size; off += piece {
			if _, err := c.Write(data[off : off+piece]); err != nil {
				return
			}
			time.Sleep(3 * time.Millisecond)
		}
	}()
	_ = c.SetReadDeadline(time.Now().Add(waitFor))
	resp, got := readResp(t, br)
	if want := fmt.Sprintf("%d %s <nil>", size, sum(data)); resp.StatusCode != 200 || got != want {
		t.Fatalf("got %d %q; want 200 %q", resp.StatusCode, got, want)
	}
	expectBodyProxied(t, recv(t, seen, "the middleware's look at the body"), true)
}

// The upstream reads the whole upload before it answers, so the lease is
// finished by the time the middleware runs; it is still held (only
// settleBody ends it), and the answer does not depend on how far the
// Transport has got: the body went upstream, the middleware cannot have it.
// The connection is kept, and a small upload on it afterwards is buffered
// as usual and readable by the middleware.
func TestProxyLeaseFinishedBodyAccessors(t *testing.T) {
	addr, seen := leaseProxy(t, hashingUpstream(t), nil)
	c := dialTest(t, addr, transports[0])
	br := bufio.NewReader(c)

	const size = 1 << 20
	data := strings.Repeat("f", size)
	go func() {
		_, _ = fmt.Fprintf(c, "POST /up/store HTTP/1.1\r\nHost: test\r\nContent-Length: %d\r\n\r\n%s", size, data)
	}()
	resp, got := readResp(t, br)
	if resp.StatusCode != 200 || !strings.HasPrefix(got, fmt.Sprintf("%d %s", size, sum([]byte(data)))) || resp.Close {
		t.Fatalf("got %d %q close=%v; want the upstream's 200 with the upload's hash, kept alive", resp.StatusCode, got, resp.Close)
	}
	expectBodyProxied(t, recv(t, seen, "the middleware's look at the body"), false)

	writeAll(t, c, "POST /up/store HTTP/1.1\r\nHost: test\r\nContent-Length: 5\r\n\r\nhello")
	if code, got := readBody(t, br); code != 200 || !strings.HasPrefix(got, "5 "+sum([]byte("hello"))) {
		t.Fatalf("second request on the connection: %d %q", code, got)
	}
	if v := recv(t, seen, "the middleware's look at the second body"); string(v.body) != "hello" || v.bodyErr != nil {
		t.Fatalf("a buffered proxied body: Body() %q, BodyErr %v; want \"hello\", nil", v.body, v.bodyErr)
	}
}

// A middleware that follows the documented pattern (Body, then return
// BodyErr's error) around a Proxy route returns ErrBodyProxied for a
// streamed upload. That is not the application failing: the upload did go
// upstream, so the upstream's answer is sent, and the error handler is not
// called.
func TestProxyLeaseErrBodyProxiedKeepsUpstreamAnswer(t *testing.T) {
	var handled atomic.Int32
	s := NewServer(ServerOptions{})
	s.SetErrorHandler(func(ctx Context, err error) {
		handled.Add(1)
		ctx.SetStatus(http.StatusInternalServerError)
	})
	s.Use(func(ctx Context) error {
		if err := ctx.Next(); err != nil {
			return err
		}
		_ = ctx.Request().Body()
		return ctx.Request().BodyErr()
	})
	if err := s.Proxy("/up", hashingUpstream(t).URL, 1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.closeProxyIdleConns)
	c := dialTest(t, serveTest(t, s, transports[0]), transports[0])
	br := bufio.NewReader(c)

	const size = 1 << 20
	data := strings.Repeat("e", size)
	go func() {
		_, _ = fmt.Fprintf(c, "POST /up/store HTTP/1.1\r\nHost: test\r\nContent-Length: %d\r\n\r\n%s", size, data)
	}()
	resp, got := readResp(t, br)
	if resp.StatusCode != 200 || !strings.HasPrefix(got, fmt.Sprintf("%d %s", size, sum([]byte(data)))) {
		t.Fatalf("got %d %q; want the upstream's 200 with the upload's hash", resp.StatusCode, got)
	}
	if n := handled.Load(); n != 0 {
		t.Fatalf("the error handler was called %d times for ErrBodyProxied", n)
	}
}

// GetConn in a middleware around a Proxy route, the way an app reads the
// peer's address, while the upload is still going upstream: it does not try
// to read the rest of the body first (the client has stopped sending, and
// the body is the Transport's), and the upload is not cut off for it.
func TestProxyLeaseGetConnLeavesUpload(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not for you", http.StatusForbidden)
	}))
	t.Cleanup(up.Close)
	addrs := make(chan string, 1)
	s := NewServer(ServerOptions{})
	s.Use(func(ctx Context) error {
		err := ctx.Next()
		addrs <- ctx.GetConn().RemoteAddr().String()
		return err
	})
	if err := s.Proxy("/up", up.URL, 1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.closeProxyIdleConns)
	c := dialTest(t, serveTest(t, s, transports[0]), transports[0])
	br := bufio.NewReader(c)

	writeAll(t, c, "POST /up/store HTTP/1.1\r\nHost: test\r\nContent-Length: 20971520\r\n\r\n"+strings.Repeat("u", 300_000))
	_ = c.SetReadDeadline(time.Now().Add(waitFor))
	resp, body := readResp(t, br)
	if resp.StatusCode != 403 || !strings.Contains(body, "not for you") || !resp.Close {
		t.Fatalf("got %d %q close=%v; want the upstream's 403 and close", resp.StatusCode, body, resp.Close)
	}
	if got := recv(t, addrs, "the middleware's GetConn"); got != c.LocalAddr().String() {
		t.Fatalf("GetConn().RemoteAddr() = %s, want the client's %s", got, c.LocalAddr())
	}
	expectConnClosed(t, c, br)
}
