package rweb

// Clean keeps a pooled context's buffers for the next request, but only up
// to maxRetainedBuf: one large upload or response must not pin its size for
// the life of a keep-alive connection, nor in the pool afterwards. Internal
// test so it can look at the capacities directly.

import (
	"bytes"
	"crypto/rand"
	"io"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"github.com/rohanthewiz/rweb/consts"
	"github.com/rohanthewiz/rweb/core/rtr"
)

func TestCleanReleasesOversizedBuffers(t *testing.T) {
	s := NewServer()
	big := bytes.Repeat([]byte("x"), 4*maxRetainedBuf)
	s.Post("/big", func(ctx Context) error {
		return ctx.Bytes(big)
	})

	ctx := s.newContext()
	ctx.request.body = append(ctx.request.body, big...)
	ctx.request.baseCtx = s.baseContext()
	s.handleRequest(ctx, "POST", "/big", io.Discard)
	// The status line and headers of a normal response are small; grow the
	// scratch buffer as a response with very large headers would.
	ctx.respBuf.Grow(4 * maxRetainedBuf)

	if cap(ctx.request.body) <= maxRetainedBuf || cap(ctx.response.body) <= maxRetainedBuf ||
		ctx.respBuf.Cap() <= maxRetainedBuf {
		t.Fatalf("test setup: buffers did not grow past the cap (%d, %d, %d)",
			cap(ctx.request.body), cap(ctx.response.body), ctx.respBuf.Cap())
	}

	ctx.Clean()

	if c := cap(ctx.request.body); c > maxRetainedBuf {
		t.Errorf("request body capacity %d kept after Clean, cap is %d", c, maxRetainedBuf)
	}
	if c := cap(ctx.response.body); c > maxRetainedBuf {
		t.Errorf("response body capacity %d kept after Clean, cap is %d", c, maxRetainedBuf)
	}
	if c := ctx.respBuf.Cap(); c > maxRetainedBuf {
		t.Errorf("respBuf capacity %d kept after Clean, cap is %d", c, maxRetainedBuf)
	}
	if len(ctx.request.body) != 0 || len(ctx.response.body) != 0 || ctx.respBuf.Len() != 0 {
		t.Errorf("buffers not empty after Clean")
	}
}

// Buffers within the cap are kept, so the common small request reuses them
// rather than allocating afresh.
func TestCleanKeepsSmallBuffers(t *testing.T) {
	s := NewServer()
	ctx := s.newContext()
	ctx.request.body = append(ctx.request.body, make([]byte, 8<<10)...)
	ctx.response.body = append(ctx.response.body, make([]byte, 8<<10)...)
	reqCap, respCap := cap(ctx.request.body), cap(ctx.response.body)

	ctx.Clean()

	if cap(ctx.request.body) != reqCap || cap(ctx.response.body) != respCap {
		t.Errorf("small buffers released: request %d -> %d, response %d -> %d",
			reqCap, cap(ctx.request.body), respCap, cap(ctx.response.body))
	}
}

// The header lists get the same treatment (N-069): a 1 MB head of tiny
// header lines grows request.headers to about 8 MB of entries, which Clean
// must not keep.
func TestCleanReleasesOversizedHeaderLists(t *testing.T) {
	s := NewServer()
	ctx := s.newContext()
	for range 100_000 {
		ctx.request.headers = append(ctx.request.headers, Header{Key: "a", Value: ""})
		ctx.response.headers = append(ctx.response.headers, Header{Key: "b", Value: ""})
	}

	ctx.Clean()

	if c := cap(ctx.request.headers); c > maxRetainedHeaders {
		t.Errorf("request header capacity %d kept after Clean, cap is %d", c, maxRetainedHeaders)
	}
	if c := cap(ctx.response.headers); c > maxRetainedHeaders {
		t.Errorf("response header capacity %d kept after Clean, cap is %d", c, maxRetainedHeaders)
	}
	if len(ctx.request.headers) != 0 || len(ctx.response.headers) != 0 {
		t.Errorf("header lists not empty after Clean")
	}
}

// A header list within the cap keeps its array, but with every entry zeroed,
// so the previous request's keys and values are not kept reachable past len.
func TestCleanKeepsSmallHeaderListsZeroed(t *testing.T) {
	s := NewServer()
	ctx := s.newContext()
	big := string(bytes.Repeat([]byte("v"), 1<<20))
	for range 20 {
		ctx.request.headers = append(ctx.request.headers, Header{Key: "X-Big", Value: big})
		ctx.response.headers = append(ctx.response.headers, Header{Key: "X-Big", Value: big})
	}
	reqCap, respCap := cap(ctx.request.headers), cap(ctx.response.headers)

	ctx.Clean()

	if cap(ctx.request.headers) != reqCap || cap(ctx.response.headers) != respCap {
		t.Errorf("small header lists released: request %d -> %d, response %d -> %d",
			reqCap, cap(ctx.request.headers), respCap, cap(ctx.response.headers))
	}
	for i, h := range ctx.request.headers[:reqCap] {
		if h != (Header{}) {
			t.Fatalf("request header slot %d still holds %q after Clean", i, h.Key)
		}
	}
	for i, h := range ctx.response.headers[:respCap] {
		if h != (Header{}) {
			t.Fatalf("response header slot %d still holds %q after Clean", i, h.Key)
		}
	}
}

// serveKept runs one synthetic request on ctx the way Server.Request does,
// but leaves ctx with the caller, so a test can Clean it and look at what it
// keeps for the next request.
func serveKept(s *Server, ctx *context, method, url string, headers []Header, body []byte) {
	ctx.synthetic = true
	ctx.request.baseCtx = s.baseContext()
	ctx.request.headers = append(ctx.request.headers, headers...)
	for _, h := range headers {
		if strings.EqualFold(h.Key, consts.HeaderContentType) {
			ctx.request.ContentType = s2b(h.Value)
		}
	}
	ctx.request.body = append(ctx.request.body, body...)
	s.handleRequest(ctx, method, url, io.Discard)
}

// argsHeld is what an Args holds on to after a reset, in three parts: its
// scratch buffer, its slot array, and the key and value arrays its slots
// keep (every slot up to the capacity, since allocArg reuses them).
func argsHeld(a *Args) (buf, slots, kv int) {
	for _, s := range a.args[:cap(a.args)] {
		kv += cap(s.key) + cap(s.value)
	}
	return cap(a.buf), cap(a.args) * int(unsafe.Sizeof(argsKV{})), kv
}

// A form or a query string of any size is parsed into Args whose slots keep
// their key and value arrays for the next request. Past the caps, Clean must
// let them go: one 1 MB form value, or 20,000 empty args, must not stay
// pinned in a pooled context (R-02). The cases take the caps one at a time:
// the large value is held in one slot's array (and, for the query, in the
// buffer Parse copies it into); the empty args hold 1.1 MB of slots but only
// 160 KB of arrays, so only the cap on slots lets those go.
func TestCleanReleasesOversizedArgs(t *testing.T) {
	s := NewServer()
	s.Post("/form", func(ctx Context) error {
		_ = ctx.Request().FormValue("a")
		_ = ctx.Request().QueryParam("q")
		return ctx.WriteString("ok")
	})

	cases := []struct {
		name, query string
		body        string
	}{
		{"one large value", "q=" + strings.Repeat("y", 1<<20), "a=" + strings.Repeat("x", 1<<20)},
		{"many args", strings.Repeat("q&", 20_000), strings.Repeat("a&", 20_000)},
	}
	for _, c := range cases {
		ctx := s.newContext()
		serveKept(s, ctx, "POST", "/form?"+c.query,
			[]Header{{Key: consts.HeaderContentType, Value: "application/x-www-form-urlencoded"}}, []byte(c.body))
		qb, qs, qkv := argsHeld(&ctx.request.queryArgs)
		_, ps, pkv := argsHeld(&ctx.request.postArgs)
		if qb+qs+qkv <= maxRetainedBuf || ps+pkv <= maxRetainedBuf ||
			(c.name == "many args" && (qkv > maxRetainedBuf || pkv > maxRetainedBuf)) {
			t.Fatalf("%s: setup: the args did not grow past the cap (query %d+%d+%d, post %d+%d)",
				c.name, qb, qs, qkv, ps, pkv)
		}

		ctx.Clean()

		for _, a := range []struct {
			name string
			args *Args
		}{{"query", &ctx.request.queryArgs}, {"post", &ctx.request.postArgs}} {
			buf, slots, kv := argsHeld(a.args)
			if buf > maxRetainedBuf {
				t.Errorf("%s: %s args keep a %d-byte buffer after Clean, cap is %d", c.name, a.name, buf, maxRetainedBuf)
			}
			if n := cap(a.args.args); n > maxRetainedHeaders {
				t.Errorf("%s: %s args keep %d slots (%d bytes) after Clean, cap is %d", c.name, a.name, n, slots, maxRetainedHeaders)
			}
			if kv > maxRetainedBuf {
				t.Errorf("%s: %s args keep %d bytes of keys and values after Clean, cap is %d", c.name, a.name, kv, maxRetainedBuf)
			}
			if a.args.Len() != 0 {
				t.Errorf("%s: %s args not empty after Clean", c.name, a.name)
			}
		}
	}
}

// Small args keep their slots and the slots' arrays, which is what lets the
// next request parse its form without allocating.
func TestCleanKeepsSmallArgs(t *testing.T) {
	s := NewServer()
	s.Post("/form", func(ctx Context) error {
		_ = ctx.Request().FormValue("a")
		_ = ctx.Request().QueryParam("q")
		return ctx.WriteString("ok")
	})
	ctx := s.newContext()
	serveKept(s, ctx, "POST", "/form?q=1&r=2",
		[]Header{{Key: consts.HeaderContentType, Value: "application/x-www-form-urlencoded"}}, []byte("a=1&b=2"))
	qb, qs, qkv := argsHeld(&ctx.request.queryArgs)
	_, ps, pkv := argsHeld(&ctx.request.postArgs)

	ctx.Clean()

	qb2, qs2, qkv2 := argsHeld(&ctx.request.queryArgs)
	_, ps2, pkv2 := argsHeld(&ctx.request.postArgs)
	if qb2 != qb || qs2 != qs || qkv2 != qkv || ps2 != ps || pkv2 != pkv {
		t.Errorf("small args released: query %d/%d/%d -> %d/%d/%d, post %d/%d -> %d/%d",
			qb, qs, qkv, qb2, qs2, qkv2, ps, pkv, ps2, pkv2)
	}
	if qs == 0 || ps == 0 {
		t.Fatalf("setup: no args parsed (query slots %d, post slots %d)", qs, ps)
	}
}

// Clean zeroes the params' whole array, not only up to len: a lookup that
// misses (or falls back) has written the values it captured on the way past
// the slice's length, and those strings must not stay reachable from a
// pooled context.
func TestCleanZeroesParams(t *testing.T) {
	s := NewServer()
	s.Get("/users/:id/profile", func(ctx Context) error { return ctx.WriteString("p") })
	s.Get("/a/:x/:y/:z", func(ctx Context) error { return ctx.WriteString("a") })

	for _, path := range []string{"/a/1/2/3", "/users/42/settings"} {
		ctx := s.newContext()
		serveKept(s, ctx, "GET", path, nil, nil)
		ctx.Clean()
		for i, p := range ctx.params[:cap(ctx.params)] {
			if p != (rtr.Parameter{}) {
				t.Errorf("%s: params slot %d still holds %s=%q after Clean", path, i, p.Key, p.Value)
			}
		}
	}
}

// The request-scoped maps cannot be shrunk in place (neither delete nor
// clear gives back a map's buckets), so Clean replaces one that held many
// entries: a Cookie header of 2,000 cookies, or a handler that stored 1,000
// values, must not leave a map that size in a pooled context. A small map is
// emptied and kept.
func TestCleanReplacesLargeMaps(t *testing.T) {
	s := NewServer()
	var n int
	s.Get("/", func(ctx Context) error {
		_, _ = ctx.GetCookie("c0")
		for i := range n {
			ctx.Set("k"+strconv.Itoa(i), i)
		}
		return ctx.WriteString("ok")
	})
	cookieHeader := func(n int) string {
		var b strings.Builder
		for i := range n {
			if i > 0 {
				b.WriteString("; ")
			}
			b.WriteString("c" + strconv.Itoa(i) + "=v")
		}
		return b.String()
	}

	// Large: replaced (and made again on first use).
	n = 2_000
	ctx := s.newContext()
	serveKept(s, ctx, "GET", "/", []Header{{Key: "Cookie", Value: cookieHeader(n)}}, nil)
	if len(ctx.parsedCookies) != n || len(ctx.data) != n {
		t.Fatalf("setup: %d cookies and %d values, want %d", len(ctx.parsedCookies), len(ctx.data), n)
	}
	ctx.Clean()
	if ctx.parsedCookies != nil {
		t.Errorf("a cookie map that held %d entries is kept after Clean", n)
	}
	if ctx.data != nil {
		t.Errorf("a data map that held %d entries is kept after Clean", n)
	}

	// Small: emptied and kept.
	n = 3
	ctx = s.newContext()
	serveKept(s, ctx, "GET", "/", []Header{{Key: "Cookie", Value: cookieHeader(n)}}, nil)
	cookies, data := ctx.parsedCookies, ctx.data
	ctx.Clean()
	if ctx.parsedCookies == nil || len(ctx.parsedCookies) != 0 {
		t.Errorf("small cookie map: %v after Clean, want kept and empty", ctx.parsedCookies)
	}
	if !sameMap(cookies, ctx.parsedCookies) || !sameMap(data, ctx.data) {
		t.Errorf("small maps were replaced; they should be emptied and kept")
	}
	if len(ctx.data) != 0 {
		t.Errorf("data map holds %d entries after Clean", len(ctx.data))
	}

	// After a replaced map, the accessors work as before.
	n = 2_000
	serveKept(s, ctx, "GET", "/", []Header{{Key: "Cookie", Value: cookieHeader(n)}}, nil)
	ctx.Clean()
	n = 1
	serveKept(s, ctx, "GET", "/", []Header{{Key: "Cookie", Value: "c0=w"}}, nil)
	if v, err := ctx.GetCookie("c0"); err != nil || v != "w" {
		t.Errorf("GetCookie after a replaced map = %q, %v; want \"w\"", v, err)
	}
	if !ctx.Has("k0") || ctx.Get("k0") != 0 {
		t.Errorf("Get after a replaced map = %v, want 0", ctx.Get("k0"))
	}
}

// sameMap reports whether a and b are the same map (not equal contents).
func sameMap[K comparable, V any](a, b map[K]V) bool {
	return *(*unsafe.Pointer)(unsafe.Pointer(&a)) == *(*unsafe.Pointer)(unsafe.Pointer(&b))
}

// permessage-deflate state belongs to a connection, not to a pooled context,
// but lives as long as the connection: one large message must not pin its
// size there. The window carried between messages (client role, context
// takeover) stays near maxWindow, and the compressor's output buffer is let
// go past maxRetainedWriteBuf, as WSConn.wbuf is.
func TestDeflateKeepsNoLargeBuffers(t *testing.T) {
	server, client := deflatePair()
	defer server.conn.Close()
	defer client.conn.Close()

	// 1 MB that compresses well, server to client with context takeover:
	// the client's window takes the decompressed message.
	msg := bytes.Repeat([]byte("window "), (1<<20)/7)
	errc := make(chan error, 1)
	go func() { errc <- server.WriteMessage(TextMessage, msg) }()
	got, err := client.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Data, msg) {
		t.Fatalf("message garbled: %d bytes, want %d", len(got.Data), len(msg))
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if c := cap(client.deflate.dict); c > 2*maxWindow {
		t.Errorf("window capacity %d after a %d-byte message, want at most %d", c, len(msg), 2*maxWindow)
	}
	if got := client.deflate.dict; len(got) != maxWindow || !bytes.Equal(got, msg[len(msg)-maxWindow:]) {
		t.Errorf("window is not the message's last %d bytes (len %d)", maxWindow, len(got))
	}

	// A message one byte short of the window, onto a full window: the most
	// the window ever has to take by appending.
	short := bytes.Repeat([]byte("Wind0w!"), maxWindow/7+1)[:maxWindow-1]
	go func() { errc <- server.WriteMessage(TextMessage, short) }()
	if got, err := client.ReadMessage(); err != nil || !bytes.Equal(got.Data, short) {
		t.Fatalf("short message: %d bytes, %v", len(got.Data), err)
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if c := cap(client.deflate.dict); c > 2*maxWindow {
		t.Errorf("window capacity %d after a full window and a %d-byte message, want at most %d", c, len(short), 2*maxWindow)
	}
	both := append(append([]byte{}, msg...), short...)
	if got := client.deflate.dict; !bytes.Equal(got, both[len(both)-maxWindow:]) {
		t.Errorf("window is not the last %d bytes of the two messages (len %d)", maxWindow, len(got))
	}

	// 2 MB that does not compress: the compressor's buffer grows past it.
	noise := make([]byte, 2<<20)
	_, _ = rand.Read(noise)
	go func() { errc <- server.WriteMessage(BinaryMessage, noise) }()
	got, err = client.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Data, noise) {
		t.Fatalf("message garbled: %d bytes, want %d", len(got.Data), len(noise))
	}
	if err := <-errc; err != nil {
		t.Fatal(err)
	}
	if c := server.deflate.wbuf.Cap(); c > maxRetainedWriteBuf {
		t.Errorf("compressor buffer capacity %d kept after a %d-byte message, cap is %d", c, len(noise), maxRetainedWriteBuf)
	}

	// The connection still works, both ways, after the buffers were dropped.
	for _, m := range [][]byte{[]byte("after"), bytes.Repeat([]byte("window "), 100)} {
		go func() { errc <- server.WriteMessage(TextMessage, m) }()
		if got, err := client.ReadMessage(); err != nil || !bytes.Equal(got.Data, m) {
			t.Fatalf("after the large messages: %q, %v", got.Data, err)
		}
		if err := <-errc; err != nil {
			t.Fatal(err)
		}
	}
}

// BenchmarkClean is Clean on a context that has served a typical request:
// one route param, a query of three args. Clean runs once per request, so
// what the retention caps add to it (a scan of the args' slots, zeroing the
// params array to its capacity, two map lengths) is paid by every request.
// The query is parsed once, before the loop: the slots it leaves stay, so
// every Clean scans them, and the parser (most of a request's arg cost, and
// sensitive to where the linker puts it) stays out of the measurement.
func BenchmarkClean(b *testing.B) {
	s := NewServer()
	ctx := s.newContext()
	ctx.request.baseCtx = s.baseContext()
	ctx.request.query = "a=1&b=2&c=3"
	ctx.request.parseQueryArgs()
	b.ReportAllocs()
	for b.Loop() {
		ctx.request.params = append(ctx.request.params, rtr.Parameter{Key: "id", Value: "42"})
		ctx.Clean()
	}
}
