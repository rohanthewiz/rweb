## Intro
RWeb is a light, high performance web server for Go.

It is a fork of Akyoto's [web](http://git.akyoto.dev/go/web) with some additional features and changes.

> Imitation is the sincerest form of flattery.

Thanks and credit to Akyoto, especially for the radix tree!

- **This library includes AI-agent documentation at `ai_oocs/SKILL.md`**.
- Can we make this a standard, so there is **one, easily discoverable, source of truth for a library's SKILL**?

## Features

- High performance
- Low latency
- Server Sent Events
- Request cancellation: `ctx.Request().Context()` is cancelled when the client disconnects (see below)
- Graceful shutdown: `s.Shutdown(ctx)` drains in-flight requests; `Run` does it on SIGINT/SIGTERM; `s.Serve(listener)` for your own listener
- WebSockets, with optional permessage-deflate compression (`s.WebSocketWithOptions`), and a
  client (`rweb.DialWebSocket`)
- Flexible static files handling, from disk or from an `embed.FS` (gzipped once, content-hash ETags; see below)
- Scales incredibly well with the number of routes
- Route grouping with middleware support
- Stylus CSS middleware — serve compiled [Stylus](https://stylus-lang.com/) stylesheets via [go-styl](https://github.com/rohanthewiz/go-styl) (see below)

## Installation

```shell
go get -u github.com/rohanthewiz/rweb
```

## Usage

(See examples in examples/hello/main.go)

```go
package main

import (
	"fmt"
	"io"
	"log"
	"os"
	"time"

	"github.com/rohanthewiz/rweb"
)

func main() {
	s := rweb.NewServer(rweb.ServerOptions{
		Address: "localhost:8080",
		Verbose: true, Debug: true,
		TLS: rweb.TLSCfg{
			UseTLS:   false,
			KeyFile:  "certs/localhost.key",
			CertFile: "certs/localhost.crt",
		},
	})

	// Middleware
	s.Use(func(ctx rweb.Context) error {
		start := time.Now()

		defer func() {
			fmt.Println(ctx.Request().Method(), ctx.Request().Path(), time.Since(start))
		}()

		return ctx.Next()
	})

	s.Use(func(ctx rweb.Context) error {
		fmt.Println("In Middleware 2")
		return ctx.Next()
	})

	s.Get("/", func(ctx rweb.Context) error {
		return ctx.WriteString("Welcome\n")
	})

	// Similar URLs, one with a parameter, other without - works great!
	s.Get("/greet/:name", func(ctx rweb.Context) error {
		return ctx.WriteString("Hello " + ctx.Request().Param("name"))
	})
	s.Get("/greet/city", func(ctx rweb.Context) error {
		return ctx.WriteString("Hi big city!")
	})

	// Long URL is not a problem
	s.Get("/long/long/long/url/:thing", func(ctx rweb.Context) error {
		return ctx.WriteString("Hello " + ctx.Request().Param("thing"))
	})
	s.Get("/long/long/long/url/otherthing", func(ctx rweb.Context) error {
		return ctx.WriteString("Hey other thing!")
	})

	s.Get("/home", func(ctx rweb.Context) error {
		return ctx.WriteHTML("<h1>Welcome home</h1>")
	})

	s.Get("/some-json", func(ctx rweb.Context) error {
		data := map[string]string{
			"message": "Hello, World!",
			"status":  "success",
		}
		return ctx.WriteJSON(data)
	})

	s.Get("/css", func(ctx rweb.Context) error {
		return rweb.CSS(ctx, "body{}")
	})

	s.Post("/post-form-data/:form_id", func(ctx rweb.Context) error {
		return ctx.WriteString("Posted - form_id: " + ctx.Request().Param("form_id"))
	})

	// We could do this for one specific file, but better to use s.StaticFiles to map a whole directory
	s.Get("/static/my.css", func(ctx rweb.Context) error {
		body, err := os.ReadFile("assets/my.css")
		if err != nil {
			return err
		}
		return rweb.File(ctx, "the.css", body)
	})

	// Large files and generated downloads are streamed, never held in memory.
	// SendFile/SendFileAs stream a file from disk (sendfile(2) on plain TCP) with
	// headers by extension, ETag and Last-Modified (If-None-Match / If-Modified-Since -> 304),
	// and single byte ranges (Range -> 206), so downloads resume and videos seek.
	s.Get("/backup", func(ctx rweb.Context) error {
		return rweb.SendFileAs(ctx, "/var/backups/tmp-8341.dump", "db.dump")
	})

	// Stream sends any io.Reader. Pass its size for a Content-Length, or -1 when it is
	// unknown until EOF (sent with chunked encoding). The copy runs after the handler
	// returns, so produce into an io.Pipe from a goroutine. If the producer fails
	// (CloseWithError), the client gets a truncated download, never a short "complete" one.
	s.Get("/export", func(ctx rweb.Context) error {
		pr, pw := io.Pipe()
		go func() { pw.CloseWithError(writeExport(ctx.Request().Context(), pw)) }()
		ctx.Response().SetHeader("Content-Disposition", `attachment; filename="export.csv"`)
		return rweb.Stream(ctx, pr, -1)
	})

	// e.g. http://localhost:8080/static/images/laptop.png
	s.StaticFiles("static/images/", "/assets/images", 2)

	// e.g. http://localhost:8080/css/my.css
	s.StaticFiles("/css/", "assets/css", 1)

	// e.g. http://localhost:8080/.well-known/some-file.txt
	s.StaticFiles("/.well-known/", "/", 0)

	// StaticFiles' target is always relative to the working directory -- a leading "/" does not
	// change that ("/assets/images" above is ./assets/images, and "/" is the working directory).
	// The working directory is read once, when the route is registered: a later os.Chdir does not
	// move it, so register static routes after any Chdir done at startup.
	// To serve a directory by its absolute path, e.g. one under the user's home, use StaticFilesAbs.
	// e.g. http://localhost:8080/editor/vs/loader.js -> /Users/me/.cache/app/editor/vs/loader.js
	s.StaticFilesAbs("/editor/", "/Users/me/.cache/app/editor", 1)

	// Static routes answer ETag/Last-Modified revalidation (304) and byte ranges (206).
	// StaticFilesWithOptions adds a Cache-Control header, an index file for directories,
	// and a fallback file for a single-page app's client-side routes. "/" mounts at the root.
	s.StaticFilesWithOptions("/app/", "dist", 1, rweb.StaticOptions{
		Index:        "index.html",
		SPAFallback:  "index.html", // /app/users/42 -> dist/index.html (200)
		CacheControl: "no-cache",
	})

	// File upload
	s.Post("/upload", func(c rweb.Context) error {
		req := c.Request()

		// Get form fields
		name := req.FormValue("vehicle")
		fmt.Println("vehicle:", name)

		// Get uploaded file
		file, _, err := req.GetFormFile("file")
		if err != nil {
			return err
		}
		defer file.Close()

		// Save the file
		data, err := io.ReadAll(file)
		if err != nil {
			return err
		}
		err = os.WriteFile("uploaded_file.txt", data, 0666)
		if err != nil {
			return err
		}
		return nil
	})

	// Server Sent Events
	eventsChan := make(chan any, 8)
	eventsChan <- "event 1"
	eventsChan <- "event 2"
	eventsChan <- "event 3"
	eventsChan <- "event 4"
	eventsChan <- "event 5"
	// Non-string payloads are sent as text: numbers/bools via strconv, error and
	// fmt.Stringer via their method, anything else as JSON. A multi-line payload
	// becomes one "data:" line per line. Send rweb.SSEClose to end the stream.
	// rweb.SSEvent{Type: "t", Data: d, ID: "17", Retry: 5 * time.Second} adds
	// id: and retry: lines (a reconnecting browser sends Last-Event-ID).
	// Every client of this route shares eventsChan, so each event reaches one
	// client; rweb.SSEHub sends every event to every client.
	// Streams send no Access-Control-Allow-Origin unless the server lists the
	// origins allowed to read them: rweb.WithSSEAllowedOrigins(...) / SSECfg.AllowedOrigins.

	s.Get("/events", s.SSEHandler(eventsChan))

	// PROXY
	// Here we are proxying all routes with a prefix of `/admin` to the targetURL (optionally) prefixed with incoming
	// e.g. curl -X POST http://localhost:8080/admin/post-form-data/330 -d '{"hi": "there"}' -H 'Content-Type: application/json'
	// e.g. curl http://localhost:8080/via-proxy/usa/status
	// 		- This will proxy to http://localhost:8081/usa/proxy-incoming/status
	// The upstream's response is streamed to the client as it arrives, 3xx redirects are passed
	// through rather than followed, hop-by-hop headers are dropped both ways, and X-Forwarded-For,
	// -Proto and -Host are set (a trusted peer's -Proto and -Host, see TrustedProxies below, are
	// passed on). An upstream with no response headers within
	// ProxyResponseHeaderTimeout (WithProxyResponseHeaderTimeout; default 60s) gets a 504, an
	// unreachable one a 502. A request whose ".." (or "%2e%2e") climbs above the prefix, such as
	// /via-proxy/usa/../x, gets a 400 and never reaches the upstream (v0.5.1+).
	err := s.Proxy("/via-proxy/usa", "http://localhost:8081/proxy-incoming", 1)
	if err != nil {
		log.Fatal(err)
	}

	/*	// Enable this to proxy from root
		// You should disable the root route above if doing this
		err = s.Proxy("/", "http://localhost:8081/")
		if err != nil {
			log.Fatal(err)
		}
	*/

	// Run returns nil after a graceful shutdown (Ctrl-C / SIGTERM), so only a
	// real error, such as the port being taken, is fatal.
	if err := s.Run(); err != nil {
		log.Fatal(err)
	}
}
```

## Static Files from an embed.FS

`StaticFS` serves an `fs.FS` (an `embed.FS`, typically) so that a binary carries its own
assets and runs from any directory. It takes the same URL prefix, token stripping and
`StaticOptions` as `StaticFiles`, but reads every file into memory once, when the route is
registered, and does the per-file work there:

- **ETag from the content** (128 bits of SHA-256): an `embed.FS` has no modification
  times, so there is no `Last-Modified`, and `If-Modified-Since` is ignored for its files.
  `If-None-Match` revalidation (304), `If-Match` (412) and byte ranges (206, 416) work as
  for `StaticFiles`.
- **A gzip copy** of each text, SVG, WebAssembly or uncompressed font file, kept when it is
  at least a tenth smaller (compressed in parallel at startup). A client whose
  `Accept-Encoding` admits gzip gets it, with `Content-Encoding: gzip`; every response for
  such a file carries `Vary: Accept-Encoding`. A request with a `Range` gets the file's own
  bytes.
- **Sent from memory** (v0.5.1+): a body of up to 8 KB (most gzip copies) goes out in the
  same write as its headers, one syscall or TLS record, and a larger one is written
  straight from the held bytes; the headers are worked out once per file, at registration.

```go
//go:embed static
var staticFiles embed.FS

sub, _ := fs.Sub(staticFiles, "static")

// e.g. http://localhost:8080/static/js/app.js -> static/js/app.js in the binary
s.StaticFS("/static/", sub, 1)

// Cached for good: a hash of the files in the path, so a new build is a new URL.
// The page references /static/v-<hash>/js/app.js; relative imports stay under it.
s.StaticFSWithOptions("/static/v-"+hash+"/", sub, 2, rweb.StaticOptions{
	CacheControl: "public, max-age=31536000, immutable",
})
```

The files are a snapshot: an `os.DirFS` passed here is not re-read when it changes, so serve a
directory being edited with `StaticFiles`. Middleware that rewrites bodies must leave a response
with a `Content-Encoding` alone (the critical CSS middleware does).

## Route Parameters

`ctx.Request().Param("name")` gives a `:name` segment's value, percent-decoded once.
Routes of the same method that are the same up to a parameter share it, so they must
give it the same name: `/users/:id` with `/users/:id/posts` is fine, but adding
`/users/:userId/profile` panics when it is registered (the message names the route).
Earlier versions accepted it silently, and its handler then got `Param("userId") == ""`.
Different methods, and parameters after different static segments (`/admin/:userId`
beside `/users/:id`), never share.

When routes overlap, the one that stays static longest wins, position by position, then a
`:param`, then a `*wildcard`. A path that starts down a static route but does not finish it
falls back to the `:param` or `*wildcard` beside it (v0.5.1+): with `/static/*path` and
`/:page`, `GET /stats` reaches `/:page` (it was a 404), and with `/*path` beside
`/users/:id/profile`, `GET /users/42` reaches `/*path`. A `:param` never takes an empty
segment, so `/users//admin` is not `/users/:id`. A handler reached by such a fallback, and the
404 and 405 hooks, see only the params of the route that matched, never a value captured on
the way. A route holding the byte 0x00 or 0xFF panics when registered (the router cannot index
them, and neither occurs in text).

## Logging

The server writes its own log lines (errors it cannot return to anyone,
warnings about misuse, and traces when asked for) through
`ServerOptions.Logger`. Left nil, it writes through
[github.com/rohanthewiz/logger](https://github.com/rohanthewiz/logger), so
the app configures format, level and hooks once with `logger.InitLog`. A
handler error built with [serr](https://github.com/rohanthewiz/serr)
(`serr.Wrap(err, "userId", id)`) is logged through `logger.LogErr`, so its
attributes and wrap locations become log fields:

```go
logger.InitLog(logger.LogConfig{Formatter: "json", LogLevel: "info"})
defer logger.CloseLog()

s := rweb.NewServer(rweb.ServerOptions{Address: ":8080"})
```

Any value with `Debug`, `Info`, `Warn` and `Error(msg string, keyVals ...any)`
methods can take its place; a `*slog.Logger` fits as it is:

```go
s := rweb.NewServer(rweb.ServerOptions{Logger: slog.Default()})
// or: rweb.NewServerWithOptions(rweb.WithLogger(slog.Default()))
```

Errors and warnings are always logged. Info lines (listening address, proxy
targets, SSE streams starting and ending) need `Verbose`; debug lines
(routing trace, request bodies, clients that left mid-response) need
`Debug`, and the logger's own level must let debug through as well (with the
default logger, `logger.InitLog`'s default level is debug; without `InitLog`
it is info). The `rweb.RequestInfo` middleware logs one info line per
request. `SSEHub` has no server and takes its own `SSEHubOptions.Logger`.

## Request Bodies

A request body is read only when a handler asks for it (v0.3.0+). Until then it stays on the
connection, so a request to an unknown path, or one a handler rejects on its headers, costs
nothing for its body, however large.

```go
// The whole body, in memory (read on the first call, kept for later ones):
data := ctx.Request().Body()

// As a stream, never held whole: copy an upload to disk, decode JSON as it arrives
s.Post("/upload/:name", func(ctx rweb.Context) error {
	f, err := os.Create(filepath.Join("uploads", filepath.Base(ctx.Request().Param("name"))))
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = io.Copy(f, ctx.Request().BodyReader())
	return err
})

// A cap for some routes, below the server-wide MaxRequestBodySize (default 100 MB)
api := s.Group("/api", rweb.MaxBody(1<<20))
```

- `Body()`, `GetPostValue`, `FormValue` and `PostArgs` read the body into memory on first use.
  A multipart form (`GetFormFile`, `GetFormFiles`, `FormValue`) is parsed straight off the
  connection, so file parts beyond `MultipartMaxMemory` go to temp files without the upload
  ever being held in memory.
- `BodyReader()` yields what `Body()` already buffered, then the rest from the connection.
  Without an earlier `Body()` call it is a one-shot stream: a later `Body()` returns only what
  was left unread. Use it on the handler's goroutine, before the handler returns.
- `Body()` grows its buffer with the bytes that arrive (v0.5.1+), not with the
  `Content-Length` or chunk size the client declares: a request that names 100 MB and sends
  nothing costs 64 KB, not 100 MB. A body over 64 KB is regrown as it doubles, so buffering it
  allocates about twice its size; read a large upload with `BodyReader()` instead.
- **A body that cannot be read** (malformed chunking, over the cap, slower than `ReadTimeout`,
  client gone) is answered by the server (`400`, `408`, `413`) and the connection closed,
  whatever the handler wrote. The handler is told through its accessor: `BodyReader()`'s `Read`
  and the multipart accessors return the error (`rweb.ErrBodyTooLarge` for the cap); `Body()`
  returns nil and `GetPostValue`/`FormValue` return `""`, with `Request().BodyErr()` saying
  why. A handler that acts on the body (stores it, say) checks before it does:

  ```go
  data := ctx.Request().Body()
  if err := ctx.Request().BodyErr(); err != nil {
  	return err // the server answers 400/408/413 itself; not sent to the error handler
  }
  ```

  A handler that was handed an empty body this way and never checked `BodyErr` is logged as a
  warning with its route; otherwise the failure is a debug line.
- **Middleware around a `Proxy` route** that asks for the body after `ctx.Next()` gets it only
  if the proxy buffered it (up to 256 KB). A larger body was streamed to the upstream as it
  arrived and may still be on its way, so `Body()` returns nil, `BodyErr()`, `BodyReader()`'s
  `Read` and the multipart accessors return `rweb.ErrBodyProxied`, and form values are `""`.
  Returning that error keeps the upstream's response (no error page). `ctx.GetConn()` still
  returns the connection, for its address; reading from it would take the upload's bytes.
- **What a handler leaves unread** is drained after it returns if it is small (up to 256 KB
  arriving within 1 s), and the connection is kept. Otherwise the response is sent with
  `Connection: close`. A client that sent `Expect: 100-continue` is only told to send the body
  when something reads it, so an upload a handler turns away (`401`, a `MaxBody` cap) is never
  sent.
- **An event stream starts only once the request body is finished** (v0.5.1+): the stream's
  disconnect detection would take a late body byte for the client leaving. A body the handler
  left unread gets the same drain (up to 256 KB within 1 s); past it the stream is refused,
  and the hub registration undone, with `413` (larger), `408` (slower) or `417` (the client is
  waiting for `100 Continue`, which is not sent), then the connection closes. Read the body in
  the handler (a POST that streams its answer) and none of this applies. Earlier versions read
  any unread body to its end first, with no size or time limit.
- `rweb.MaxBody(n)` is middleware (`s.Use`, `s.Group`): a `Content-Length` over `n` gets `413`
  before the rest of the chain runs, a chunked body when it passes `n`. It only lowers the cap;
  to give one route more room, raise `MaxRequestBodySize` and cap the other groups.
- `Request().Context()` reports a client disconnect only once the body has been read to its
  end (the watch reads the connection, where the body is).

## Connection Limits and Timeouts

Connections are bounded by default. Each limit is a `ServerOptions` field with a matching
`With…` option; zero selects the default and a negative value disables the limit.

| Option | `With…` | Default | Bounds |
|--------|---------|---------|--------|
| `MaxHeaderBytes` | `WithMaxHeaderBytes` | 1 MB | request line + headers of one request (over: `431`) |
| `ReadHeaderTimeout` | `WithReadHeaderTimeout` | 30 s | reading a request's head; on a new connection also the TLS handshake (late: `408`) |
| `IdleTimeout` | `WithIdleTimeout` | 120 s | waiting for the next request on a keep-alive connection (then closed) |
| `ReadTimeout` | `WithReadTimeout` | off | reading the request body, from the handler's first read of it (late: `408`) |
| `WriteTimeout` | `WithWriteTimeout` | off | any single stalled write of a response, not the whole response |
| `SSECfg.WriteTimeout` | `WithSSEWriteTimeout` | 30 s | each flush of an SSE stream, so a client that stops reading is let go |

```go
s := rweb.NewServerWithOptions(
	rweb.WithAddress(":8080"),
	rweb.WithReadHeaderTimeout(10*time.Second),
	rweb.WithWriteTimeout(30*time.Second),
)
```

Request framing is strict, so a proxy in front and rweb cannot disagree about where a request
ends: both `Content-Length` and `Transfer-Encoding`, a non-numeric or conflicting
`Content-Length`, a malformed header line (no colon, whitespace before the colon, obsolete
line folding) or malformed chunked framing gets `400`, and a transfer coding other than
`chunked` gets `501`; the connection is closed after either.

`Expect: 100-continue` is honoured: an HTTP/1.1 upload that asks for it gets `100 Continue`
when a handler starts reading the body, and an oversized one, or one no handler reads, gets its
answer (`413`, the handler's `401`, ...) without its body ever being sent. Other expectations
get `417`.

Keep-alive follows RFC 9112: an HTTP/1.1 connection stays open unless the request (or the
handler's response) says `Connection: close`, and an HTTP/1.0 connection closes after each
response unless the client asks for `Connection: keep-alive`. An HTTP/1.0 client is never sent
chunked encoding: a body of unknown length goes to it unframed and the connection closes after.

## Client IP Behind Proxies

`ctx.ClientIP()` reads `X-Forwarded-For` and `X-Real-IP` only when the connection's peer is a
trusted proxy; from any other peer it returns the peer's own address, so a client cannot choose
the IP your rate limits and logs see. `X-Forwarded-For` is read right to left, past the trusted
proxies, so an entry a client forged ahead of them is never the answer.

| `ServerOptions.TrustedProxies` | Trusted peers |
|--------------------------------|---------------|
| `nil` (default) | loopback and private ranges (`127.0.0.0/8`, `::1`, `10/8`, `172.16/12`, `192.168/16`, `fc00::/7`): nginx on the host, Docker, a VPC load balancer |
| `rweb.NoTrustedProxies()` | none |
| `rweb.TrustAllProxies()` | all: the leftmost `X-Forwarded-For` entry, as before v0.3.0 |
| your own `[]netip.Prefix` | those, e.g. `append(rweb.DefaultTrustedProxies(), netip.MustParsePrefix("203.0.113.0/24"))` |

```go
s := rweb.NewServerWithOptions(
	rweb.WithAddress(":8080"),
	rweb.WithTrustedProxies(netip.MustParsePrefix("10.20.0.0/16")), // only the load balancer's subnet
)
```

The same list decides whether a `Proxy` route passes a peer's `X-Forwarded-Proto` and
`X-Forwarded-Host` on to the upstream (trusted) or replaces them with its own (untrusted). It
also decides whether `ctx.Request().Scheme()` takes a peer's `X-Forwarded-Proto` (so behind a
TLS-terminating nginx it reports `https`), and whether the WebSocket origin check admits a
browser's origin through a peer's `X-Forwarded-Host`. `Request().Host()` never reads
`X-Forwarded-Host`: many proxies pass a client's own copy through unchanged.

## Request Context and Cancellation

`ctx.Request().Context()` returns a `context.Context` for the request, like net/http's
`Request.Context()`. It is cancelled when the client closes the connection while the handler
is still running, when the server shuts down (see below), and always once the request is
finished. Pass it to slow work so that work stops when nobody is waiting for the answer:

```go
s.Post("/report", func(ctx rweb.Context) error {
	rows, err := db.QueryContext(ctx.Request().Context(), heavyQuery)
	if err != nil {
		return err // context.Canceled if the browser tab was closed
	}
	defer rows.Close()
	// ...
})
```

The context is created on first use; handlers that never call it pay nothing. For
Server-Sent Events it stays live for the whole stream and is cancelled when the client leaves,
so an event producer can stop on `<-rc.Done()`. After a WebSocket upgrade or `ctx.GetConn()`
the connection belongs to the caller, so the context is only cancelled when the handler
returns (a WebSocket peer leaving shows up as a `ReadMessage` error). A pipelined request
(the client already sent its next one) is not watched either.

## Graceful Shutdown

`s.Run()` serves until the process gets SIGINT or SIGTERM, then shuts down gracefully and
returns nil, so check its error rather than passing it straight to `log.Fatal`
(`if err := s.Run(); err != nil { log.Fatal(err) }`); `log.Fatal(s.Run())` prints `<nil>`
and exits 1 on every clean stop. It waits up to `ShutdownTimeout` (`WithShutdownTimeout`;
default 10 s, negative = close everything at once) for requests in progress, and stops
listening for those signals before it returns, so a later SIGTERM ends the process as
usual. `RunWithHttpsRedirect()`
does the same for the HTTPS server and its plain-HTTP redirector together (the redirector
stops accepting at once, not after the HTTPS side has drained, v0.5.1+); an error on
either side stops both.

To control the lifecycle yourself, serve a listener and call `Shutdown`:

```go
ln, err := net.Listen("tcp", ":8080") // or tls.NewListener(ln, cfg), a systemd socket, ...
if err != nil {
	log.Fatal(err)
}
go func() {
	if err := s.Serve(ln); !errors.Is(err, rweb.ErrServerClosed) {
		log.Fatal(err)
	}
}()

// ... later, e.g. on your own signal handling:
ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
defer cancel()
if err := s.Shutdown(ctx); err != nil {
	log.Println("forced shutdown:", err) // context.DeadlineExceeded
}
```

`Shutdown` closes the listeners (`Serve` returns `rweb.ErrServerClosed`), cancels every
`Request().Context()`, closes idle keep-alive connections at once, sends each WebSocket a
close frame (1001, going away), ends SSE streams, and waits for requests in progress to
finish. If its context ends first, it closes the remaining connections and returns the
context's error. It is safe to call more than once; a server can be served again afterwards.

## HTTPS, Redirects and Certificate Renewal

With `TLS.UseTLS` the server listens on `TLS.TLSAddr`; `Address` is then the plain-HTTP
address. `RunWithHttpsRedirect()` serves both: TLS on `TLSAddr`, and on `Address` a 301 to
the same host, path and query over https, on the TLS listener's port (or
`TLS.RedirectPort`, for a port mapping such as a container's `:8443` published as 443).
The port the client used for plain HTTP is never carried over, so `Host: example.org:80`
goes to `https://example.org/`.

To renew certbot certificates with the site up, set `TLS.ACMEWebroot`: the plain-HTTP side
then answers `/.well-known/acme-challenge/<token>` from that directory before redirecting
the rest, and `certbot renew --webroot -w <dir>` runs unattended. Only valid ACME tokens
are read; nothing else under the directory can be fetched. Pair it with a `TLS.Config`
whose `GetCertificate` reloads the renewed files, or the new certificate is not served
until a restart.

```go
s := rweb.NewServer(rweb.ServerOptions{
	Address: ":80",
	TLS: rweb.TLSCfg{
		UseTLS:      true,
		TLSAddr:     ":443",
		Config:      &tls.Config{GetCertificate: reloader.GetCertificate},
		ACMEWebroot: "/var/www/certbot",
	},
})
if err := s.RunWithHttpsRedirect(); err != nil {
	log.Fatal(err)
}
```

The two pieces are also exported as net/http handlers, for a port-80 server of your own:
`rweb.HTTPSRedirectHandler(tlsPort)` and `rweb.ACMEWebrootHandler(webroot, next)`. With
Let's Encrypt's autocert, wrap the redirect in the manager's handler (its own fallback
redirect drops a non-443 port):

```go
go http.ListenAndServe(":80", m.HTTPHandler(rweb.HTTPSRedirectHandler("443")))
```

## WebSockets

```go
s.WebSocket("/ws", func(ws *rweb.WSConn) error {
	for {
		msg, err := ws.ReadMessage()
		if err != nil {
			return nil // peer gone
		}
		_ = ws.WriteMessage(msg.Type, msg.Data)
	}
})
```

`s.WebSocketWithOptions(path, rweb.WSOptions{...}, handler)` takes per-route options. The
defaults are chosen to be safe, and apply to `s.WebSocket` and `ctx.UpgradeWebSocket()` too:

| Option | Default | Effect |
|--------|---------|--------|
| `AllowedOrigins`, `CheckOrigin` | same origin | A browser handshake whose `Origin` host differs from the request's `Host` gets 403 (browsers send cookies cross-site and apply no CORS to WebSockets). Behind a trusted proxy that rewrites `Host`, the proxy's `X-Forwarded-Host` counts like `Host` (v0.3.0+). No `Origin` header (non-browser clients) is allowed. `AllowedOrigins` adds origins (`"*"` allows all); `CheckOrigin` replaces the check. |
| `PingInterval` | 30 s (negative disables) | The server pings the peer; every frame received extends the read deadline to interval + `PongTimeout` (10 s), so a vanished peer makes `ReadMessage` fail instead of blocking forever. `ws.SetReadDeadline` still applies; the earlier deadline wins. |
| `WriteTimeout` | 10 s (negative disables) | Each socket write must finish in time, so a peer that stops reading cannot block a writer forever. `ws.SetWriteDeadline` overrides it while set. |
| `Subprotocols` | none | The first protocol the client offers that is listed is selected (`ws.Subprotocol()`); with no match, no `Sec-WebSocket-Protocol` is sent. |
| `Compression` | off | permessage-deflate with clients that offer it. |

A handshake is a GET whose `Upgrade` lists `websocket` and whose `Connection` lists `upgrade`,
as whole tokens on any of their lines (v0.5.1+): `Connection: keep-alive` and
`Connection: Upgrade` on two lines is a handshake, `Connection: x-upgrade` is not, and an
extension offer on a second `Sec-WebSocket-Extensions` line is seen. Before, only the first
line of each was read, `Connection` by substring, and any method but HEAD counted, so a POST
carrying the headers went through `Proxy` as a handshake, its body buffered whole.
`ctx.IsWebSocketUpgrade()` applies the same rule.

Writes, `ws.Close` and the callback setters (`SetPingHandler`, `SetPongHandler`, `OnClose`)
are safe from any goroutine, also while the handler is blocked in `ReadMessage`. Reading is
single-owner: a `Close` from a hub never reads alongside the handler's `ReadMessage` (which
returns the peer's answering close frame), and two `ReadMessage` callers take turns.

Control frames over 125 bytes or without FIN fail the connection with close code 1002.
So does a data frame out of sequence: a new message before a fragmented one has ended, or a
continuation with no message to continue (`ReadMessage` returns `rweb.ErrWebSocketBadFragment`).
A text message that is not valid UTF-8 fails it with 1007 (`rweb.ErrWebSocketInvalidUTF8`);
it is checked whole, after reassembly and inflating, so a character split across fragments is
fine. Both rules hold for the client (`DialWebSocket`) too.
A close frame with no body (a browser's `ws.close()`) is answered with one with no body
(`OnClose` reports it as 1005, which is never sent on the wire). A close frame with a 1-byte
body or a code that may not be sent (1005, 1006, 1015, unassigned) fails the connection with
1002, and one whose reason is not UTF-8 with 1007 (`rweb.ErrWebSocketBadClose`).
The other protocol errors send a close frame too: 1002 for unnegotiated RSV bits, wrong
masking or a reserved opcode (`ErrWebSocketBadRSV`, `ErrWebSocketBadMask`,
`ErrWebSocketInvalidOpcode`), 1009 for a frame or message (reassembled or inflated) over the
limit (`ErrWebSocketPayloadTooLarge`), 1007 for compressed data that does not inflate.
`ws.Close(code, reason)` always sends a close frame a peer accepts: the reason is made UTF-8
and cut to 123 bytes at a character boundary, and a code that may not be sent (0, 1006, …)
goes out as no code. `WritePing` refuses more than 125 bytes (`ErrWebSocketBadControlFrame`),
sending nothing. `WriteMessage`/`WriteMessages` send text, binary, ping and pong only: any
other type, `CloseMessage` included, returns `ErrWebSocketBadMessageType` with nothing sent
(close with `ws.Close`, which checks the code, marks the connection closed and waits for the
answer). On a closed connection they return `ErrWebSocketAlreadyClosed` first, so the echo
loop above, handing back the peer's `CloseMessage`, gets that and its next read ends it.
An error the handler returns after the upgrade skips the error handler (no page can be sent
on a WebSocket) and is logged only if it is more than the peer leaving (EOF, closed
connection, reset).

### WebSocket client

`rweb.DialWebSocket` connects to any WebSocket server and returns the same `*rweb.WSConn`
a handler gets:

```go
ws, resp, err := rweb.DialWebSocket(ctx, "wss://example.com/ws", rweb.WSDialOptions{
	Header: http.Header{"Authorization": {"Bearer " + token}},
})
if err != nil {
	return err // a refusal wraps rweb.ErrWebSocketBadHandshake; resp has its status and body
}
defer ws.Close(1000, "")
_ = ws.WriteMessage(rweb.TextMessage, []byte("hello"))
msg, err := ws.ReadMessage()
```

`ctx` bounds the dial and handshake only (`HandshakeTimeout`, default 30 s, also applies).
`WSDialOptions` adds request headers, subprotocols, permessage-deflate, a TLS config and a
custom dialer; write timeout, pings and the dead-peer read deadline default as on the
server. Call `ws.Close` when done, also after a read error. See
`examples/websocket_client`.

## Route Groups

Route groups allow you to organize routes with common prefixes and apply middleware to specific sets of routes:

```go
// Basic group
api := s.Group("/api")
api.Get("/users", getUsersHandler)
api.Post("/users", createUserHandler)

// Group with middleware
admin := s.Group("/admin", authMiddleware, loggerMiddleware)
admin.Get("/dashboard", dashboardHandler)
admin.Delete("/users/:id", deleteUserHandler)

// Nested groups
v1 := api.Group("/v1")
v1.Get("/status", statusHandler)  // Available at /api/v1/status

// Add middleware after group creation
v2 := api.Group("/v2")
v2.Use(rateLimiterMiddleware)
v2.Get("/users", v2UsersHandler)
```

Group middleware works like `s.Use` middleware: it passes control on only by calling `ctx.Next()`. A group middleware that returns without calling `Next()` (for example after writing a 401) ends the request there; later group middleware and the route handler do not run.

Groups support all HTTP methods (`Get`, `Post`, `Put`, `Patch`, `Delete`, `Head`, `Options`, `Connect`, `Trace`) as well as `StaticFiles`, `StaticFS` and `Proxy`.

## Cookies

RWeb provides built-in cookie support with secure defaults and a simple API:

### Basic Usage

```go
// Set a simple session cookie (expires when browser closes)
s.Get("/set-cookie", func(ctx rweb.Context) error {
    err := ctx.SetCookie("session_id", "abc123")
    return ctx.WriteString("Cookie set!")
})

// Read a cookie value
s.Get("/get-cookie", func(ctx rweb.Context) error {
    value, err := ctx.GetCookie("session_id")
    if err != nil {
        return ctx.WriteString("No cookie found")
    }
    return ctx.WriteString("Session ID: " + value)
})

// Check if a cookie exists
s.Get("/check-cookie", func(ctx rweb.Context) error {
    if ctx.HasCookie("session_id") {
        return ctx.WriteString("You have a session")
    }
    return ctx.WriteString("No session found")
})

// Delete a cookie
s.Post("/logout", func(ctx rweb.Context) error {
    ctx.DeleteCookie("session_id")
    return ctx.WriteString("Logged out")
})

// Flash messages pattern (read once and delete)
s.Post("/save", func(ctx rweb.Context) error {
    // Set flash message
    ctx.SetCookie("flash", "Settings saved successfully!")
    return ctx.Redirect(302, "/settings")
})

s.Get("/settings", func(ctx rweb.Context) error {
    // Get and immediately clear flash message
    flash, _ := ctx.GetCookieAndClear("flash")
    return ctx.WriteHTML("<h1>Settings</h1><p>" + flash + "</p>")
})
```

### Advanced Options

```go
// Set cookie with custom options
s.Post("/remember-me", func(ctx rweb.Context) error {
    cookie := &rweb.Cookie{
        Name:     "remember_token",
        Value:    "unique_token_here",
        Path:     "/",
        Domain:   "example.com",
        Expires:  time.Now().Add(30 * 24 * time.Hour), // 30 days
        MaxAge:   30 * 24 * 60 * 60,                    // 30 days in seconds
        Secure:   true,                                  // HTTPS only
        HttpOnly: true,                                  // No JavaScript access
        SameSite: rweb.SameSiteStrictMode,              // CSRF protection
    }
    return ctx.SetCookieWithOptions(cookie)
})
// SetCookieWithOptions only reads the *Cookie (v0.5.1+): the server's defaults go into a
// copy, so one struct may serve as a template shared by handlers.

// Configure server-wide cookie defaults
s := rweb.NewServer(rweb.ServerOptions{
    Address: ":8080",
    Cookie: rweb.CookieConfig{
        HttpOnly: true,                  // Default for all cookies
        SameSite: rweb.SameSiteLaxMode, // Default CSRF protection
        Path:     "/",                   // Default path
        Secure:   true,                  // Force HTTPS (auto-detected with TLS)
    },
})
```

### Cookie Security

By default, RWeb cookies are secure:
- `HttpOnly: true` - Prevents JavaScript access (XSS protection)
- `SameSite: Lax` - CSRF protection
- `Secure: true` - Automatically enabled when using TLS
- `Path: "/"` - Available site-wide by default

Set `CookieConfig.EncryptionKey` (16, 24 or 32 bytes) to encrypt and
authenticate every cookie value with AES-GCM. `GetCookie` returns the
plaintext, or `rweb.ErrCookieDecrypt` for a value that was tampered with,
sealed under another key or cookie name, or never encrypted. A key of the
wrong length fails closed: cookie operations return an error rather than
writing plaintext.

### Complete Example

For a comprehensive example including session management, login/logout, flash messages, and remember me functionality, see [examples/cookies/main.go](examples/cookies/main.go).



## Stylus CSS Middleware

`middleware/stylus` serves compiled Stylus (`.styl`) stylesheets, powered by
[go-styl](https://github.com/rohanthewiz/go-styl) (a pure-Go Stylus compiler — no
Node.js). Stylesheets compile on first request and are cached, recompiling when the
source or any of its `@import`s change. Responses carry ETags (with 304 handling),
and `SourceMaps: true` serves `<name>.css.map` alongside for browser DevTools.

```go
import (
    "github.com/rohanthewiz/go-styl/stylserve"
    "github.com/rohanthewiz/rweb/middleware/stylus"
)

// GET /css/<name>.css compiles ./styles/<name>.styl
s.Get("/css/*path", stylus.Handler(stylserve.Options{
    Dir:        "./styles",
    SourceMaps: true, // dev: serve <name>.css.map + sourceMappingURL comment
}))
```

Responses carry a strong ETag; `If-None-Match` is read as RFC 9110 has it (a list of tags,
weak comparison, `*`; v0.5.1+), and a match is a `304`.

Or embed the stylesheets in the binary:

```go
//go:embed styles/*.styl
var styles embed.FS

sub, _ := fs.Sub(styles, "styles")
s.Get("/css/*path", stylus.Handler(stylserve.Options{FS: sub}))
```

Compile errors return `500` with a positioned `file:line:col` message; unknown
paths return `404`. This lives in a subpackage, so apps that don't import it
don't build the compiler. See [examples/stylus_css](examples/stylus_css/) for a
runnable demo.

## Benchmarks

Benchmarks have not been updated.
TODO: need to re-run these...

![wrk Benchmark](https://i.imgur.com/6cDeZVA.png)

## License

Please see the [license documentation](https://akyoto.dev/license).

## Copyright

© 2025 Rohan Allison
