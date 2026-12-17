package rweb

// Keep-alive benchmarks for the request/response hot path, over loopback,
// plain TCP and TLS. They are the yardstick for the performance items
// (N-042 onwards): each measures one request and its whole response on a
// connection that stays open, so the per-request cost is what shows, not
// connection setup or the TLS handshake.
//
//	              hello (5 B text)   JSON (~200 B)      browser-like head    body at coalesceBodyMax  chunked stream
//	plain TCP     KeepAliveHello     KeepAliveJSON      KeepAliveBrowser     KeepAliveBodyCap         KeepAliveChunked
//	TLS           KeepAliveHelloTLS  KeepAliveJSONTLS   KeepAliveBrowserTLS  KeepAliveBodyCapTLS      KeepAliveChunkedTLS
//
// KeepAliveStaticFS (plain and TLS) serves small embedded assets from
// StaticFS, gzipped, identity and 304 (static_fs_bench_test.go).
//
// KeepAliveUpload (plain TCP; 4 KB, 64 KB, 1 MB sized and 1 MB chunked)
// POSTs a body the handler reads whole with Body(), for the cost of
// buffering request bodies.
//
// The browser-like request carries the eight or so headers a real browser
// sends (User-Agent, Accept*, Cookie, Referer...), about 700 bytes of head,
// so it is the one that shows the cost of reading a request head.
//
// Each reports cpu-ns/op beside ns/op where the platform allows: the CPU
// the process spent per request, which a busy machine disturbs far less
// than the round-trip time (see benchKeepAlive).
//
// To compare a change, build a test binary on each side (go test -c) and
// run them in turns, comparing medians rather than one run of each:
// loopback timings drift by tens of percent from one run to the next on a
// busy machine, and taking turns spreads that drift over both sides.
//
//	for i in $(seq 8); do
//		./old.test -test.run=NONE -test.bench=KeepAlive -test.benchtime=1s
//		./new.test -test.run=NONE -test.bench=KeepAlive -test.benchtime=1s
//	done

import (
	"bytes"
	"crypto/tls"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
)

// benchBrowserRequest is a request as a desktop browser sends it for a page
// navigation on a site it has visited before: a parameterised route, a query
// string and the usual headers, cookies included.
const benchBrowserRequest = "GET /products/42?ref=home HTTP/1.1\r\n" +
	"Host: shop.example.com\r\n" +
	"User-Agent: Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/130.0.0.0 Safari/537.36\r\n" +
	"Accept: text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8\r\n" +
	"Accept-Language: en-US,en;q=0.9\r\n" +
	"Accept-Encoding: gzip, deflate, br, zstd\r\n" +
	"Connection: keep-alive\r\n" +
	"Cookie: session=6f1c2b9e8a7d4c3b2a19f0e8d7c6b5a4; theme=dark; _ga=GA1.1.1234567890.1731300000; consent=1\r\n" +
	"Referer: https://shop.example.com/\r\n" +
	"Upgrade-Insecure-Requests: 1\r\n" +
	"\r\n"

// benchProduct is the JSON variant's payload: a handful of fields of the
// kinds an API returns, about 200 bytes encoded.
type benchProduct struct {
	ID       int      `json:"id"`
	Name     string   `json:"name"`
	Price    float64  `json:"price"`
	InStock  bool     `json:"in_stock"`
	Tags     []string `json:"tags"`
	Category string   `json:"category"`
	Summary  string   `json:"summary"`
}

var benchProductValue = benchProduct{
	ID: 42, Name: "Espresso machine", Price: 349.99, InStock: true,
	Tags: []string{"kitchen", "coffee", "appliance"}, Category: "home",
	Summary: "A compact pump espresso machine with a steam wand.",
}

func BenchmarkKeepAliveHelloTLS(b *testing.B) {
	benchKeepAlive(b, true, benchHelloRoutes, "GET / HTTP/1.1\r\nHost: bench\r\n\r\n")
}

func BenchmarkKeepAliveJSON(b *testing.B) {
	benchKeepAlive(b, false, benchJSONRoutes, "GET /api/product HTTP/1.1\r\nHost: bench\r\n\r\n")
}

func BenchmarkKeepAliveJSONTLS(b *testing.B) {
	benchKeepAlive(b, true, benchJSONRoutes, "GET /api/product HTTP/1.1\r\nHost: bench\r\n\r\n")
}

func BenchmarkKeepAliveBrowser(b *testing.B) {
	benchKeepAlive(b, false, benchBrowserRoutes, benchBrowserRequest)
}

func BenchmarkKeepAliveBrowserTLS(b *testing.B) {
	benchKeepAlive(b, true, benchBrowserRoutes, benchBrowserRequest)
}

// The BodyCap variants send a body of exactly coalesceBodyMax bytes, the
// largest that writeResponse copies into the header block's write: they
// are where that copy costs most against the syscall (and TLS record) it
// saves, so a change to the cap should be judged on them.
func BenchmarkKeepAliveBodyCap(b *testing.B) {
	benchKeepAlive(b, false, benchBodyCapRoutes, "GET /cap HTTP/1.1\r\nHost: bench\r\n\r\n")
}

func BenchmarkKeepAliveBodyCapTLS(b *testing.B) {
	benchKeepAlive(b, true, benchBodyCapRoutes, "GET /cap HTTP/1.1\r\nHost: bench\r\n\r\n")
}

// The Chunked variants stream a small body of unknown length (rweb.Stream
// with size -1), so the response goes out with chunked transfer encoding
// through writeChunkedBody: the path a proxied response without
// Content-Length, or an app's own stream, takes.
func BenchmarkKeepAliveChunked(b *testing.B) {
	benchKeepAlive(b, false, benchChunkedRoutes, "GET /chunked HTTP/1.1\r\nHost: bench\r\n\r\n")
}

func BenchmarkKeepAliveChunkedTLS(b *testing.B) {
	benchKeepAlive(b, true, benchChunkedRoutes, "GET /chunked HTTP/1.1\r\nHost: bench\r\n\r\n")
}

// The Upload variants POST a body that the handler reads whole with Body()
// (a form post, a JSON request, a file sent as the body), plain TCP only:
// the cost of buffering a request body, sized and chunked. Body() grows its
// buffer with the bytes that arrive rather than reserving a declared
// Content-Length (R-01, declared_length.go), so a body over 64 KB is
// regrown as it doubles; these put a number on that.
func BenchmarkKeepAliveUpload(b *testing.B) {
	for _, tc := range []struct {
		name    string
		size    int
		chunked bool
	}{
		{"4KB", 4 << 10, false},
		{"64KB", 64 << 10, false},
		{"1MB", 1 << 20, false},
		{"1MB-chunked", 1 << 20, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			body := bytes.Repeat([]byte("0123456789abcdef"), tc.size/16)
			var req []byte
			if tc.chunked {
				req = []byte("POST /upload HTTP/1.1\r\nHost: bench\r\nTransfer-Encoding: chunked\r\n\r\n")
				for rest := body; len(rest) > 0; {
					k := min(len(rest), 16<<10) // 16 KB chunks, as curl and Go clients send
					req = strconv.AppendInt(req, int64(k), 16)
					req = append(req, "\r\n"...)
					req = append(req, rest[:k]...)
					req = append(req, "\r\n"...)
					rest = rest[k:]
				}
				req = append(req, "0\r\n\r\n"...)
			} else {
				req = []byte("POST /upload HTTP/1.1\r\nHost: bench\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n")
				req = append(req, body...)
			}
			benchKeepAlive(b, false, benchUploadRoutes, string(req))
		})
	}
}

func benchUploadRoutes(s *Server) {
	s.Post("/upload", func(ctx Context) error {
		body := ctx.Request().Body()
		if ctx.Request().BodyErr() != nil || len(body) == 0 {
			return ctx.SetStatus(400).WriteString("bad request")
		}
		return ctx.WriteString("ok")
	})
}

func benchChunkedRoutes(s *Server) {
	s.Get("/chunked", func(ctx Context) error {
		return Stream(ctx, strings.NewReader("hello, chunked world"), -1)
	})
}

func benchBodyCapRoutes(s *Server) {
	body := bytes.Repeat([]byte("x"), coalesceBodyMax)
	s.Get("/cap", func(ctx Context) error { return ctx.Bytes(body) })
}

func benchHelloRoutes(s *Server) {
	s.Get("/", func(ctx Context) error { return ctx.WriteString("hello") })
}

func benchJSONRoutes(s *Server) {
	s.Get("/api/product", func(ctx Context) error { return ctx.WriteJSON(benchProductValue) })
}

// The browser route does what a page handler typically does with such a
// request before rendering: reads a path param and a header or two.
func benchBrowserRoutes(s *Server) {
	s.Get("/products/:id", func(ctx Context) error {
		id := ctx.Request().Param("id")
		lang := ctx.Request().Header("Accept-Language")
		if id == "" || lang == "" {
			return ctx.SetStatus(400).WriteString("bad request")
		}
		return ctx.WriteHTML("<p>product</p>")
	})
}

// benchKeepAlive serves the routes that setup registers on a loopback
// listener of its own, through handleConnection (the per-connection path
// Run and Serve use, without their signal handling), and times req and its
// response on one keep-alive connection, plain or over TLS.
//
// The client side is kept out of the numbers as far as it can be: req is
// written as is, and the response, whose length is learned on a first
// untimed round trip, is read with io.ReadFull into a buffer allocated
// once. b.ReportAllocs counts every goroutine's allocations, so what it
// reports is the server's, plus whatever crypto/tls allocates per record on
// the client (nothing, in steady state).
func benchKeepAlive(b *testing.B, useTLS bool, setup func(*Server), req string) {
	s := NewServer()
	setup(s)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	if useTLS {
		ln = tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{testCert(b)}})
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.handleConnection(c)
		}
	}()

	var conn net.Conn
	if useTLS {
		conn, err = tls.Dial("tcp", ln.Addr().String(), &tls.Config{InsecureSkipVerify: true})
	} else {
		conn, err = net.Dial("tcp", ln.Addr().String())
	}
	if err != nil {
		b.Fatal(err)
	}
	defer conn.Close()

	reqBytes := []byte(req)

	// First round trip (untimed; it also runs the TLS handshake): learn the
	// response's length.
	if _, err := conn.Write(reqBytes); err != nil {
		b.Fatal(err)
	}
	resp := make([]byte, readFirstResponse(b, conn))

	b.ReportAllocs()
	cpuStart, cpuOK := processCPUTime()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := conn.Write(reqBytes); err != nil {
			b.Fatal(err)
		}
		if _, err := io.ReadFull(conn, resp); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()

	// cpu-ns/op is the CPU the whole process (server, client, runtime)
	// spent per request, user and system time together. ns/op is a
	// round-trip latency, and on a busy machine most of it can be waiting
	// to be scheduled, which swamps a change of a few percent; CPU time
	// counts only work done, a syscall or a wake-up saved included, so it
	// is the steadier figure to compare changes on.
	if cpuEnd, ok := processCPUTime(); cpuOK && ok {
		b.ReportMetric(float64(cpuEnd-cpuStart)/float64(b.N), "cpu-ns/op")
	}
}

// readFirstResponse reads one response off conn, framed by Content-Length
// or chunked, and returns its length on the wire. It insists on a 200, so a benchmark
// request that the server refuses (a 400 that closes the connection, say)
// fails loudly rather than timing an error path.
func readFirstResponse(b *testing.B, conn net.Conn) int {
	b.Helper()
	var got []byte
	buf := make([]byte, 4096)
	for {
		if end := bytes.Index(got, []byte("\r\n\r\n")); end >= 0 {
			head := string(got[:end])
			if strings.HasPrefix(head, "HTTP/1.1 304 ") {
				// A 304 is its head alone (no Content-Length, no body): the
				// revalidation variants of BenchmarkKeepAliveStaticFS.
				if len(got) > end+4 {
					b.Fatalf("more than one response arrived (%d bytes, expected %d)", len(got), end+4)
				}
				return end + 4
			}
			if !strings.HasPrefix(head, "HTTP/1.1 200 ") {
				b.Fatalf("benchmark request not answered 200:\n%s", head)
			}
			length := -1
			chunked := false
			for _, line := range strings.Split(head, "\r\n")[1:] {
				k, v, _ := strings.Cut(line, ":")
				if strings.EqualFold(k, "Content-Length") {
					length, _ = strconv.Atoi(strings.TrimSpace(v))
				}
				if strings.EqualFold(k, "Transfer-Encoding") && strings.TrimSpace(v) == "chunked" {
					chunked = true
				}
			}
			if chunked {
				// The body ends with the last chunk and the empty trailer.
				if last := bytes.Index(got[end+4:], []byte("0\r\n\r\n")); last >= 0 {
					total := end + 4 + last + len("0\r\n\r\n")
					if len(got) > total {
						b.Fatalf("more than one response arrived (%d bytes, expected %d)", len(got), total)
					}
					return total
				}
				length = -2 // keep reading
			}
			if length == -1 {
				b.Fatalf("response has no Content-Length:\n%s", head)
			}
			if total := end + 4 + length; length >= 0 && len(got) >= total {
				if len(got) > total {
					b.Fatalf("more than one response arrived (%d bytes, expected %d)", len(got), total)
				}
				return total
			}
		}
		n, err := conn.Read(buf)
		if err != nil {
			b.Fatal(err)
		}
		got = append(got, buf[:n]...)
	}
}
