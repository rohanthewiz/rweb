---
name: rweb-light-go-webserver
description: Build HTTP web servers with the light and low-dependency RWeb Go framework. Covers routing, middleware, cookies, groups, SSE, SSE Hub (multi-client broadcast), WebSockets (server and client), static files, proxying, and file uploads.
---

# RWeb Framework Skill

RWeb is a high-performance, lightweight HTTP web server framework for Go featuring a custom radix tree router and practically zero third party dependencies.

## Getting Started

### Basic Server Setup

```go
package main

import (
    "log"
    "github.com/rohanthewiz/rweb"
)

func main() {
    s := rweb.NewServer(rweb.ServerOptions{
        Address: ":8080",  // Use ":port" format for Docker compatibility
        Verbose: true,     // Info lines: listening address, proxy targets, SSE streams
        Debug:   false,    // Debug lines: routing trace, request bodies, client disconnects
        // Logger: slog.Default(), // nil (default) logs through github.com/rohanthewiz/logger
    })

    s.Get("/", func(ctx rweb.Context) error {
        return ctx.WriteString("Hello, World!")
    })

    // Run returns nil after a graceful shutdown (Ctrl-C / SIGTERM)
    if err := s.Run(); err != nil {
        log.Fatal(err)
    }
}
```

### TLS/HTTPS Configuration

Note: the TLS listener binds `TLS.TLSAddr` (not `Address`). `Address` is the plain-HTTP address, used by `RunWithHttpsRedirect()` for the 80 -> 443 redirect server. The redirect goes to the same host, path and query on the TLS listener's port (`TLS.RedirectPort` overrides it, for a port mapping); the client's plain-HTTP port is dropped (v0.5.0+).

```go
s := rweb.NewServer(rweb.ServerOptions{
    Address: ":80",
    TLS: rweb.TLSCfg{
        UseTLS:   true,
        TLSAddr:  ":443",
        KeyFile:  "certs/localhost.key",
        CertFile: "certs/localhost.crt",
    },
})
```

For dynamic certificates — Let's Encrypt autocert or hot-reload of renewed cert files — supply `TLS.Config` instead of Cert/KeyFile; it is used as the listener's `*tls.Config` (MinVersion defaults to TLS 1.2 if unset):

```go
m := &autocert.Manager{
    Prompt:     autocert.AcceptTOS,
    HostPolicy: autocert.HostWhitelist("example.org"),
    Cache:      autocert.DirCache("certs/autocert"),
}
s := rweb.NewServer(rweb.ServerOptions{
    Address: ":80",
    TLS: rweb.TLSCfg{
        UseTLS:  true,
        TLSAddr: ":443",
        Config:  m.TLSConfig(), // GetCertificate handles issuance + renewal + TLS-ALPN challenges
    },
})
// Serve HTTP-01 challenges and redirect everything else to HTTPS.
// rweb.HTTPSRedirectHandler, not nil: autocert's own fallback drops a non-443 port.
go http.ListenAndServe(":80", m.HTTPHandler(rweb.HTTPSRedirectHandler("443")))
if err := s.Run(); err != nil { // nil after a graceful shutdown
    log.Fatal(err)
}
```

Certbot renewing cert files with the site up (v0.5.0+): set `TLS.ACMEWebroot` and run
`RunWithHttpsRedirect()`. Port 80 then serves `/.well-known/acme-challenge/<token>` from
that directory (valid ACME tokens only, nothing else is readable) and 301s the rest, so
`certbot renew --webroot -w /var/www/certbot` works unattended. Supply a `TLS.Config` whose
`GetCertificate` reloads the files when they change, or the new cert waits for a restart.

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

For a port-80 server of your own, the pieces are net/http handlers:
`rweb.HTTPSRedirectHandler(tlsPort)` and `rweb.ACMEWebrootHandler(webroot, next)`.

### Connection Limits and Timeouts (v0.3.0+)

Every connection is bounded by default. For each option, **zero selects the
default and a negative value disables it**.

| Option | Default | Bounds | On breach |
|--------|---------|--------|-----------|
| `MaxHeaderBytes` | 1 MB | request line + all headers of one request | `431`, close |
| `ReadHeaderTimeout` | 30 s | first byte of a request → end of its headers (new conn: also the TLS handshake and the wait for the first byte) | `408`, close (silent close if nothing arrived) |
| `IdleTimeout` | 120 s | wait for the next request on a keep-alive conn | silent close |
| `ReadTimeout` | off | reading the request body, from the handler's first read of it | `408`, close |
| `WriteTimeout` | off | any single stalled write (each ≤ 1 MB piece), **not** the whole response | response ends, close |
| `SSECfg.WriteTimeout` | 30 s | each flush of an event stream (on even when `WriteTimeout` is off) | stream ends, cleanup runs |
| `ProxyResponseHeaderTimeout` | 60 s | a `Proxy` route's wait for the upstream's response headers (not the body) | `504` (see Reverse Proxy) |
| `ProxyReadTimeout` | off | each read of a `Proxy` route's upstream body (the wait on the upstream only, not writes to the client) | body cut off, client conn closed |

```go
s := rweb.NewServerWithOptions(
    rweb.WithAddress(":8080"),
    rweb.WithMaxHeaderBytes(64<<10),
    rweb.WithReadHeaderTimeout(10*time.Second),
    rweb.WithIdleTimeout(60*time.Second),
    rweb.WithReadTimeout(time.Minute),
    rweb.WithWriteTimeout(30*time.Second),
    rweb.WithSSEWriteTimeout(15*time.Second),
)
// or the same fields on rweb.ServerOptions{...}
```

Read deadlines are cleared before the handler runs, and write deadlines after
each response, so handlers, `Request().Context()`, WebSockets and `GetConn`
never meet a request's deadline. Because `WriteTimeout` bounds a *stalled*
write, a long download that keeps moving is not cut off; static files keep
using sendfile.

A request refused before any handler runs (`400`, `408`, `413`, `417`, `431`,
`501`) is closed gently: the server shuts its write side after the response
and reads and discards whatever the client still sends for up to 1 s, so a
client caught mid-upload reads the `413` instead of a connection reset.

### Graceful Shutdown (v0.3.0+)

`s.Run()` serves until SIGINT/SIGTERM, then shuts down gracefully and returns
nil. It waits up to `ShutdownTimeout` for requests in progress (`WithShutdownTimeout`;
0 = default 10 s, negative = close everything at once; if the timeout runs out
Run returns an error wrapping `context.DeadlineExceeded`). It calls
`signal.Stop` before returning, so a later SIGTERM ends the process normally.
Because a clean stop returns nil, write `if err := s.Run(); err != nil { log.Fatal(err) }`,
not `log.Fatal(s.Run())`, which prints `<nil>` and exits 1 on every Ctrl-C.
`RunWithHttpsRedirect()` shuts down the HTTPS server and its redirector together (the
redirector stops at once, while the HTTPS side drains: v0.5.1+); an error on either side
stops both.

Own listener / own lifecycle — `Serve` and `Shutdown` (net/http style):

```go
ln, _ := net.Listen("tcp", ":8080") // TLS: tls.NewListener(ln, cfg)
go func() {
    if err := s.Serve(ln); !errors.Is(err, rweb.ErrServerClosed) {
        log.Fatal(err)
    }
}()
<-readyCh // WithReadyChan: Serve is accepting; GetListenAddr() is ln's address

ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
defer cancel()
err := s.Shutdown(ctx) // nil = drained; ctx.Err() = remaining conns were closed
```

What `Shutdown` does, in order: close listeners (`Serve` returns
`ErrServerClosed`) → cancel every `Request().Context()` → close idle keep-alive
connections at once → send each WebSocket a close frame (1001 going away) → end
SSE streams (flush + cleanup) → wait for in-flight requests → at ctx's end,
close whatever is left (stuck handlers keep running, but their conn is closed)
→ close the `Proxy` client's idle upstream connections.
Safe to call repeatedly/concurrently; the server can be served again after.
Handlers should watch `ctx.Request().Context()` to finish early. Don't call
`Shutdown` before `ReadyChan` fires for a `Serve` started in a goroutine: a
Shutdown that runs before Serve starts has nothing to stop.

Tests: prefer `Serve` + `Shutdown` over sending SIGTERM to the test process —
once no `Run` is listening, SIGTERM kills the process.

### Strict Request Framing (v0.3.0+)

Requests whose length two parsers could read differently (the basis of request
smuggling behind a proxy) are refused and the connection closed:

- `400`: both `Content-Length` and `Transfer-Encoding`; a `Content-Length` that is
  not all digits (`-5`, `+5`, `5, 5`) or repeated with a different value; a
  header name that is not a token (`Name : v`, `X(y): v`); a line starting with
  space/tab (obsolete folding); a header line with no colon; `Transfer-Encoding`
  whose last coding is not `chunked`; a second `Transfer-Encoding` line; chunk
  data not followed by CRLF; a malformed chunk size.
- `400`: a request line that is not `METHOD SP target SP version` (or
  `METHOD SP target`) with single spaces: a space inside the target
  (`GET /a b HTTP/1.1`), two spaces in a row, a tab for a space, a trailing
  space; and any control byte in the request line or in a header value (NUL,
  ESC, a bare CR, VT, FF, DEL; HTAB inside a value and UTF-8 are fine). Such
  bytes are refused rather than stripped, as net/http does. Header values are
  trimmed of spaces and tabs only.
- `501`: `Transfer-Encoding` naming a coding besides `chunked` (`gzip, chunked`).

Chunked bodies accept chunk extensions (ignored) and trailers (read and
discarded, counted against `MaxHeaderBytes`).

A bare LF is taken as a line ending wherever CRLF is (RFC 9112 §2.2): the
request line, header lines, the empty line that ends the head, chunk-size
lines and trailers. The one exception is the end of chunk data, which must be
exactly CRLF.

`Expect: 100-continue` on an HTTP/1.1 request with a body gets
`HTTP/1.1 100 Continue` when a handler first reads the body, so a request that is
refused (`413` over `MaxRequestBodySize` or `MaxBody`) or whose handler never reads
the body (a `401`, an unknown path) never has its body sent; the connection closes
after such a response. Any other `Expect` value gets `417` and a close. HTTP/1.0
requests get no `100`.

### Keep-Alive and `Connection: close` (v0.3.0+)

- HTTP/1.1 connections persist unless the request says `Connection: close`; the
  response then carries `Connection: close` and the server closes after it.
- HTTP/1.0 connections close after each response (with `Connection: close`)
  unless the request says `Connection: keep-alive`, which the response confirms
  with `Connection: keep-alive`.
- A handler that sets `Connection: close` on its response gets the connection
  closed after it.
- A body of unknown length (`rweb.Stream(ctx, r, -1)`) goes to an HTTP/1.0 client
  without chunked encoding: unframed, ended by closing the connection.

## Routing

### HTTP Methods

```go
s.Get("/path", handler)
s.Post("/path", handler)
s.Put("/path", handler)
s.Delete("/path", handler)
```

### Route Parameters

```go
// Access via ctx.Request().PathParam("name")
s.Get("/users/:id", func(ctx rweb.Context) error {
    id := ctx.Request().PathParam("id")
    return ctx.WriteString("User ID: " + id)
})

// Nested parameters
s.Get("/orgs/:org/repos/:repo", func(ctx rweb.Context) error {
    org := ctx.Request().PathParam("org")
    repo := ctx.Request().PathParam("repo")
    return ctx.WriteJSON(map[string]string{"org": org, "repo": repo})
})
```

Parameter values are percent-decoded, once: `/greet/John%20Doe` gives
`"John Doe"`, `%2520` gives `"%20"`, and `+` stays `+` (it means a space
only in a query). A value with a bad escape (`50%`, `%zz`) is kept as sent.
`ctx.Request().Path()` stays undecoded. Don't decode a param again yourself:
v0.2.0 and earlier did not decode them, so code that did must drop its own
`url.PathUnescape`. A decoded value can contain `/` (from `%2F`) and `..`
(from `%2e%2e`), so check it before building a file path from it.

**One name per parameter position (v0.3.0+).** Routes of the same method that
are the same up to a parameter share that parameter, so they must give it the
same name. A clash panics when the route is registered, naming the route:

```go
s.Get("/users/:id", getUser)
s.Get("/users/:id/posts", listPosts)       // ✓ same name at the shared position
s.Get("/users/:userId/profile", profile)   // ✗ panics: :userId where an earlier route has :id
s.Get("/posts/:year/:title", showPost)
s.Get("/posts/:year/:slug", showBySlug)    // ✗ panics: same shape as the route above
s.Delete("/users/:userId", deleteUser)     // ✓ other methods have their own routes
s.Get("/admin/:userId", adminUser)         // ✓ different static prefix, not shared
```

Before v0.3.0 such a route registered silently and its handler got its value
under the earlier route's name (`Param("userId")` was `""`), so an app that
upgrades and panics at startup had that bug already: rename the parameter to
match.

### Fixed vs Parameterized Routes

Fixed routes take precedence over parameterized ones when there's an exact match:

```go
s.Get("/greet/:name", handler)    // Matches /greet/john, /greet/mary
s.Get("/greet/city", handler)     // Exact match takes priority for /greet/city
```

**Which route matches (v0.5.1+).** Among `:param` and `*wildcard` routes, the one that stays
static longest wins, position by position, then a `:param`, then a `*wildcard`; a path that
starts down a static route but does not finish it falls back to the `:param` or `*wildcard`
beside it:

```go
s.StaticFiles("/static/", "assets", 1)  // registers /static/*path
s.Get("/:page", page)
// GET /static/app.css → StaticFiles;  GET /stats, /s, /static → page (were 404s)

s.Get("/*path", spa)
s.Get("/users/:id/profile", profile)
// GET /users/42/profile → profile;  GET /users/42, /users/42/x → spa (/users/42 was a 404)
```

- A `:param` takes one non-empty segment: `/users//admin` is not `/users/:id` (it used to
  match with `id = "/admin"`).
- A handler reached by falling back, and the 404/405 hooks, see only the params of the route
  that matched: `spa` above gets `path` and no `id` (before, it also got `id=42` from the
  route that did not match).
- A route holding the byte 0x00 or 0xFF panics at registration: the router cannot index them,
  and neither occurs in UTF-8 text.

### 404, 405 and 501 (v0.3.0+)

A request whose path is routed, but not under its method, gets
`405 Method Not Allowed` with an `Allow` header listing the methods that are
routed (e.g. `Allow: GET, HEAD, POST`). A path routed under no method still gets
`404`. A method rweb has no routes for at all (`PROPFIND`, `PURGE`, ...) gets
`501 Not Implemented`, before any middleware runs.

### Error, not-found and 405 hooks

```go
// Replaces the default error page (log under a random code, send a short
// HTML page with that code and the status's reason phrase, e.g.
// "502 Bad Gateway"). Called for a returned error or a recovered panic.
s.SetErrorHandler(func(ctx rweb.Context, err error) {
    log.Println(err)
    if ctx.Response().Status() < 400 { // keep a status the handler chose
        ctx.SetStatus(500)
    }
    _ = ctx.WriteJSON(map[string]string{"error": "internal"})
})

// Runs for a path routed under no method, after middleware, with the
// status already 404 — writing a body is enough.
s.SetNotFoundHandler(func(ctx rweb.Context) error {
    return ctx.WriteHTML("<h1>Page not found</h1>")
})

// Runs for a path routed under other methods only, with 405 and the Allow
// header already set.
s.SetMethodNotAllowedHandler(func(ctx rweb.Context) error {
    return ctx.WriteJSON(map[string]string{"allow": ctx.Response().Header("Allow")})
})
```

Passing `nil` to any of them restores the default. Call them before serving.
Only unrouted requests reach the not-found hook: a route's own 404 (a missing
file under `StaticFiles`, or a handler that sets 404) is that route's
response. An error a hook returns goes to the error handler.

`s.Routes()` returns every route (`[]rtr.RouteList`: Method, Path,
HandlerRef), `:param` and `*wildcard` routes included, sorted by path then
method; `s.ListRoutes()` prints the same as a table.

### HEAD (v0.3.0+)

A HEAD with no HEAD route is served by the GET handler: it runs as for GET
(`ctx.Request().Method()` reports `"HEAD"`), and the response carries GET's
headers, `Content-Length` included, without the body. `Allow` lists HEAD
wherever GET is routed. An explicit `s.Head(...)` route still takes precedence,
e.g. to skip expensive body work. Such a route can state the length GET would
send with `ctx.Response().SetHeader("Content-Length", "1234")` and write no
body; that length is sent (an invalid one gives `Content-Length: 0`). A HEAD to
an SSE route gets the stream's headers and no events; a HEAD never upgrades a
WebSocket route.

## Response Types

```go
// Plain text
ctx.WriteString("Hello")

// HTML
ctx.WriteHTML("<h1>Welcome</h1>")

// JSON (auto-marshals Go structs/maps)
ctx.WriteJSON(map[string]string{"status": "ok"})

// CSS helper
rweb.CSS(ctx, "body { color: red; }")

// File download (bytes already in memory)
rweb.File(ctx, "filename.txt", fileBytes)

// Large file from disk -- streamed, never read into memory
// (ETag, 304/412, and single byte ranges -> 206/416, as static files; see Static Files)
rweb.SendFile(ctx, "/data/report.pdf")
rweb.SendFileAs(ctx, "/tmp/dump-8341.bin", "db.dump") // choose the download name

// Any io.Reader -- size for Content-Length, or -1 for chunked (unknown length).
// The copy runs after the handler returns: produce into an io.Pipe from a goroutine.
pr, pw := io.Pipe()
go func() { pw.CloseWithError(writeDump(ctx.Request().Context(), pw)) }()
rweb.Stream(ctx, pr, -1)

// Set status code
ctx.SetStatus(404).WriteString("Not found")

// Redirect
ctx.Redirect(302, "/new-location")

// 204 No Content
ctx.NoContent()
```

Response headers are checked as they are set (v0.3.0+), by `SetHeader`, `AddHeader` and
everything built on them (`Redirect`, `SetCookie`, `SendFileAs`, ...): CR, LF and NUL in a
value are replaced with a space, so a value taken from the request cannot start a header line
of its own, and a header whose name is not an RFC 9110 token (a space, `:`, non-ASCII, empty)
is dropped with a log line. `Header()` returns the value as it will be sent. This does not make
`ctx.Redirect(302, ctx.Request().QueryParam("to"))` safe as an open redirect; validate the
target yourself.

Response header names are case-insensitive (v0.3.0+): `Header("content-type")` finds
`Content-Type`, and `SetHeader("content-type", ...)` replaces the one `WriteJSON` set instead
of sending a second line. `SetHeader` replaces every value under the name (including ones
added with `AddHeader`, in any case) and the name is sent as spelled in the last `SetHeader`.
`AddHeader` still appends, for headers that repeat, like `Set-Cookie`.

The text helpers state UTF-8 (v0.3.0+): `WriteHTML`/`WriteHTMLBytes` and `rweb.HTML` send
`text/html; charset=utf-8`, `WriteText`/`WriteTextBytes` and `rweb.Text` send
`text/plain; charset=utf-8`, and `rweb.CSS`, `rweb.JS` and `rweb.CSV` do the same for their
types (constants `consts.MIMEHTMLUTF8`, `MIMETextPlainUTF8`, ...). The header outranks a
`<meta charset>` in the page. `WriteJSON`, `rweb.JSON` and `rweb.XML` stay bare (JSON is UTF-8
by definition; XML declares its own encoding). To send another encoding, set `Content-Type`
yourself and write with `WriteString`/`Write`, which leave it alone; a later `WriteHTML`
would replace it. Compare a Content-Type with `mime.ParseMediaType`, not `==`.

A 1xx, 204 or 304 response is sent as its status line and headers only: no
`Content-Length`, no `Transfer-Encoding`, and no body. Anything the handler
wrote, or a pending `rweb.Stream`, is dropped (the stream is closed unread), and
an SSE stream on such a status is not started.

The server frames every body itself (v0.3.0+), so don't set `Content-Length` or
`Transfer-Encoding`: a copy you set is not sent, since a second framing header
next to the server's makes the response ambiguous to a proxy in front. The
length sent is always that of the body written (or the `rweb.Stream` size), and
a length you set that differs from it is logged as a warning. To send a body
of unknown length, use `rweb.Stream(ctx, r, -1)`, which is chunked. The one
place your `Content-Length` is used is a HEAD reply with no body (see HEAD).

Every response carries a `Date` header (v0.3.0+; RFC 9110 requires one), unless
you set your own, which is then the only one sent. The status line always reads
`HTTP/1.1 <code> <reason>`, with the reason from Go's `http.StatusText` for codes
rweb's table lacks (`429 Too Many Requests`), and an empty reason after the space
for a code nobody names.

## Middleware

Middleware executes in registration order. Call `ctx.Next()` to continue the chain.

```go
// Global middleware
s.Use(func(ctx rweb.Context) error {
    start := time.Now()
    defer func() {
        fmt.Printf("%s %s -> %d [%s]\n",
            ctx.Request().Method(),
            ctx.Request().Path(),
            ctx.Response().Status(),
            time.Since(start))
    }()
    return ctx.Next()
})

// Built-in request info logger -- highly recommended.
// One info line per request (method, path, status, duration) through the
// server's Logger (ServerOptions.Logger; default github.com/rohanthewiz/logger).
s.Use(rweb.RequestInfo)
```

## Context Data Storage

Store request-scoped data accessible to all middleware and handlers:

```go
// Set data (typically in middleware)
ctx.Set("userId", "123")
ctx.Set("isAdmin", true)

// Get data
userId := ctx.Get("userId").(string)

// Check existence
if ctx.Has("isLoggedIn") {
    // user is logged in
}

// Delete data
ctx.Delete("userId")
```

### Authentication Pattern

```go
s.Use(func(ctx rweb.Context) error {
    authHeader := ctx.Request().Header("Authorization")
    if authHeader == "Bearer valid-token" {
        ctx.Set("isLoggedIn", true)
        ctx.Set("userId", "123")
    }
    return ctx.Next()
})

s.Get("/profile", func(ctx rweb.Context) error {
    if !ctx.Has("isLoggedIn") || !ctx.Get("isLoggedIn").(bool) {
        return ctx.SetStatus(401).WriteString("Unauthorized")
    }
    return ctx.WriteJSON(map[string]string{"userId": ctx.Get("userId").(string)})
})
```

## Route Groups

Organize routes with common prefixes and middleware:

```go
// API versioning
api := s.Group("/api")
v1 := api.Group("/v1")
v1.Get("/status", statusHandler)  // GET /api/v1/status

// Protected routes with middleware
users := v1.Group("/users", authMiddleware)
users.Get("/", listUsers)         // GET /api/v1/users
users.Get("/:id", getUser)        // GET /api/v1/users/:id
users.Post("/", createUser)       // POST /api/v1/users

// Multiple middleware (executed in order)
admin := s.Group("/admin", authMiddleware, adminMiddleware)
admin.Get("/dashboard", dashboardHandler)
```

Group middleware follows the same contract as `s.Use` middleware: the chain continues
only when it calls `ctx.Next()`. Returning without calling `Next()` (nil or an error)
ends the request there, so later group middleware and the route handler do not run:

```go
func authMiddleware(ctx rweb.Context) error {
    if ctx.Request().Header("Authorization") != "Bearer valid-token" {
        return ctx.SetStatus(401).WriteString("Unauthorized") // stops here
    }
    ctx.Set("userId", "123")
    return ctx.Next() // continue to the next middleware / handler
}
```

## Cookies

### Server-wide Cookie Config

```go
s := rweb.NewServer(rweb.ServerOptions{
    Address: ":8080",
    Cookie: rweb.CookieConfig{
        HttpOnly: true,
        SameSite: rweb.SameSiteLaxMode,
        Path:     "/",
    },
})
```

### Cookie Operations

```go
// Set simple cookie
ctx.SetCookie("name", "value")

// Set cookie with options
cookie := &rweb.Cookie{
    Name:    "session_id",
    Value:   sessionID,
    Expires: time.Now().Add(30 * 24 * time.Hour),
    MaxAge:  30 * 24 * 60 * 60,
}
ctx.SetCookieWithOptions(cookie) // reads cookie only; server defaults go into a copy (v0.5.1+)

// Get cookie
value, err := ctx.GetCookie("name")

// Check if cookie exists
if ctx.HasCookie("session_id") {
    // cookie exists
}

// Delete cookie
ctx.DeleteCookie("name")

// Get and clear (useful for flash messages)
value, err := ctx.GetCookieAndClear("flash")
```

### Encrypted Cookies (v0.3.0+)

Set `CookieConfig.EncryptionKey` (16, 24 or 32 bytes: AES-128/192/256) and
every cookie value is sealed with AES-GCM on `SetCookie`/`SetCookieWithOptions`
and opened on `GetCookie`/`GetCookieAndClear`. Handlers only see plaintext.

```go
s := rweb.NewServerWithOptions(rweb.WithCookie(rweb.CookieConfig{
    EncryptionKey: key, // e.g. 32 random bytes loaded from config, not source
}))

v, err := ctx.GetCookie("session")
if errors.Is(err, rweb.ErrCookieDecrypt) {
    // tampered, sealed under another key or cookie name, or never encrypted
}
```

- Applies to **all** cookies the server reads: one it did not seal (set by
  client-side JS, or before the key was configured) fails with `ErrCookieDecrypt`.
- The cookie name is authenticated, so a sealed value can't be moved to another cookie.
- `HasCookie` reports presence only; it does not decrypt.
- A key of the wrong length fails closed: `NewServer` logs it, and every cookie
  set/get returns the key error instead of falling back to plaintext.
- Rotating the key invalidates every existing cookie.

## Static Files

```go
// StaticFiles(urlPrefix, localPath, stripPrefixSegments)

// /static/images/photo.png -> ./assets/images/photo.png
s.StaticFiles("/static/images/", "./assets/images", 2)

// /css/style.css -> ./assets/css/style.css
s.StaticFiles("/css/", "./assets/css", 1)

// /.well-known/acme -> ./.well-known/acme
s.StaticFiles("/.well-known/", "./", 0)
```

`StaticFiles`' `localPath` is **always relative to the process's working directory** — a
leading `/` does not change that: `"/assets/css"`, `"assets/css"` and `"./assets/css"` all
mean `./assets/css`, and `"/"` means the working directory itself. It cannot reach a
directory outside the working directory.

The working directory is read **once, when the route is registered** (v0.3.0+): an
`os.Chdir` afterwards does not move the served directory. Register static routes after any
`Chdir` the app does at startup. (Before v0.3.0 the root was resolved against the working
directory at each request.) Files are still looked up per request, so changes in the
directory, a directory swapped in by rename, or a moved `current -> releases/N` link are
seen at once.

### Absolute Paths: StaticFilesAbs (v0.1.30+)

To serve a directory by its absolute filesystem path — a per-user data or cache directory,
or anything whose location must not depend on where the process was started — use
`StaticFilesAbs`. Same arguments, same token stripping, same traversal protection.

```go
// /editor/vs/loader.js -> /Users/me/.cache/app/editor/vs/loader.js
s.StaticFilesAbs("/editor/", "/Users/me/.cache/app/editor", 1)

// Build the path at startup rather than hardcoding it
home, _ := os.UserHomeDir()
s.StaticFilesAbs("/assets/", filepath.Join(home, ".local", "share", "myapp", "assets"), 1)

// Also on groups
admin := s.Group("/admin", authMiddleware)
admin.StaticFilesAbs("/files/", "/var/lib/myapp/files", 2) // strips "admin" and "files"
```

Group middleware runs in front of `g.StaticFiles`, `g.StaticFilesAbs` and `g.Proxy`
(v0.3.0+), as for any other group route, so files or an upstream mounted on an
authenticated group are behind that authentication. Earlier versions registered these
routes bare, without the group's middleware.

- `localPath` must be absolute; a relative one is refused at registration (a message is
  printed and no route is added). Do NOT pass an absolute path to `StaticFiles` expecting
  this behavior — it will be treated as relative to the working directory and 404.
- The directory does not have to exist at registration: requests 404 until the files
  appear, then are served with no restart.
- Both methods apply global middleware, reject `..` (plain or percent-encoded) and NUL,
  and refuse directories (unless `StaticOptions.Index` is set, below).
- Caching and ranges (v0.3.0+), shared with `SendFile`/`SendFileAs`: every file response
  carries `ETag` (strong, from mod time and size), `Last-Modified` and
  `Accept-Ranges: bytes`. `If-None-Match` (ahead of `If-Modified-Since`) gives 304,
  `If-Match`/`If-Unmodified-Since` give 412, and a GET with one byte range
  (`bytes=a-b`, `a-`, `-n`) gives 206 with `Content-Range`, or 416 when it starts past the
  end; `If-Range` with a stale validator gets the whole file. A list of ranges, another
  unit or a malformed range is ignored (200, whole file). Spans still go out by sendfile.
- Middleware that rewrites a file's body should leave a 206 alone and weaken or drop the
  file's `ETag` (as `middleware/critical` does): the tag describes the file on disk.
- Types: an extension not in rweb's own table is looked up with `mime.TypeByExtension`
  (Go's table plus the system's `mime.types`) before falling back to an
  `application/octet-stream` download, so the answer can differ between machines.
- Download names are encoded properly (v0.3.0+): `attachment; filename="Q3 report.zip"`,
  and a non-ASCII name also as `filename*=utf-8''...`. `x-filename` is
  `encodeURIComponent`-style (`%20` for a space, not `+`).
- Files are streamed from disk, not read into memory (`sendfile` on plain TCP), and a HEAD
  never reads the file. Middleware that calls `ctx.Response().Body()`, `SetBody` or writes
  after `ctx.Next()` still sees the file's bytes: touching the body loads it, for that
  request only.
- Symlinks are followed wherever they point (as nginx and `net/http` do). If the served
  directory is writable by anyone less trusted than the operator — uploads, extracted
  archives, per-user content — set `StaticContainSymlinks` (v0.1.31+): a link resolving
  outside the root then 404s, while links inside it, and a root that is itself a link,
  still serve. The file is opened through `os.Root`, so a link swapped in while the
  request runs cannot slip past the check.

```go
s := rweb.NewServer(rweb.ServerOptions{Address: ":8080", StaticContainSymlinks: true})
// or: rweb.NewServerWithOptions(rweb.WithAddress(":8080"), rweb.WithStaticContainSymlinks())
```

### Static Options: Cache-Control, Index, SPA Fallback (v0.3.0+)

`StaticFilesWithOptions` and `StaticFilesAbsWithOptions` (on `Server` and `Group`) take a
`StaticOptions`; its zero value is plain `StaticFiles`.

```go
// A single-page app at the site root ("/" can be mounted since v0.3.0) ...
s.StaticFilesWithOptions("/", "dist", 0, rweb.StaticOptions{
    Index:        "index.html", // served for a directory, and for "/" itself
    SPAFallback:  "index.html", // served (200) for any path that names no file
    CacheControl: "no-cache",   // revalidate the shell page on each visit (cheap: ETag)
})
// ... with fingerprinted assets on their own route, cached for a year. The more
// specific route wins, and a missing asset there is a real 404.
s.StaticFilesWithOptions("/assets/", "dist/assets", 1, rweb.StaticOptions{
    CacheControl: "public, max-age=31536000, immutable",
})
```

- `CacheControl` is sent on 200, 206 and 304, replacing the `must-revalidate` download
  types otherwise get.
- `Index` must be a plain file name. With `Index` or `SPAFallback` set, the route's prefix
  itself is registered too (`/docs` and `/docs/` serve the top directory's index); a route
  of yours at exactly that path, registered later, replaces it.
- No redirect adds a trailing slash to a directory URL: rweb drops trailing slashes from
  request paths (unless `URLOptions.KeepTrailingSlashes`), so `/docs/guide` and
  `/docs/guide/` look the same to the server. Use root-relative links in index pages.
- `SPAFallback` is a path relative to the directory the route serves. Every miss gets it,
  a missing `logo.png` included; requests refused for safety (`..`, a bad escape, a link
  out of the root under `StaticContainSymlinks`) still 404.
- A root mount is a GET catch-all: its 404s are its own (the not-found hook does not see
  them), and a POST to an unknown path gets 405.
- An invalid `Index` or `SPAFallback` is refused at registration (a message is printed and
  no route is added).

### Embedded Files: StaticFS (v0.4.0+)

`StaticFS` / `StaticFSWithOptions` (on `Server` and `Group`) serve an `fs.FS`, an
`embed.FS` typically, so a binary carries its assets and runs from any directory. Same
prefix, token stripping and `StaticOptions` as `StaticFiles`; the kept tokens name a
directory in the FS.

```go
//go:embed static
var staticFiles embed.FS

sub, _ := fs.Sub(staticFiles, "static")
s.StaticFS("/static/", sub, 1) // GET /static/js/app.js -> static/js/app.js in the binary

// Cached for good under a content hash of the files (computed by the app):
// a new build is a new URL. Relative imports between modules stay under it.
s.StaticFSWithOptions("/static/v-"+hash+"/", sub, 2, rweb.StaticOptions{
    CacheControl: "public, max-age=31536000, immutable",
})
```

- Every file is read into memory **at registration**, once: a snapshot. An `os.DirFS` is
  not re-read when it changes; for a directory being edited, use `StaticFiles`.
- ETag is a content hash (`"<32 hex>"`), not a time. An `embed.FS` has no mod times: no
  `Last-Modified`, and `If-Modified-Since` / `If-Unmodified-Since` are ignored for it.
  304, 412, 206 and 416 work as for `StaticFiles`.
- A gzip copy is made at startup (in parallel) of text, SVG, wasm and uncompressed font
  files when it saves at least a tenth. It is sent when `Accept-Encoding` admits gzip
  (q-values honoured; no header = the file's own bytes) and there is no `Range`, with
  `Content-Encoding: gzip`, its own ETag (`"<hash>-gzip"`) and no `Accept-Ranges`. Every
  response for such a file carries `Vary: Accept-Encoding` (added beside any Vary already
  set).
- Sent from memory (v0.5.1+): a body up to 8 KB rides in the headers' write (one syscall
  / TLS record), a larger one is written straight from the held bytes, and the file
  headers are computed once per file. A middleware reading `Body()` after `Next()` gets
  its own copy as before; changing it never changes the file.
- Body-rewriting middleware must leave a response with a `Content-Encoding` alone; the
  critical CSS middleware does, so a StaticFS page reaches a browser without inlined CSS.
- A nil FS, a directory the kept tokens don't name, or an `SPAFallback` naming no file is
  refused at registration (logged, no route).

## Request Bodies (v0.3.0+: read on demand)

Nothing of a body is read before a handler asks. `Body()` reads it whole on first use;
`BodyReader()` streams it; a multipart form is parsed straight off the connection.

```go
data := ctx.Request().Body()                       // whole body, in memory; nil if it could not be read
if err := ctx.Request().BodyErr(); err != nil {    // malformed, over the cap, timed out, client gone
    return err                                     // the server answers 400/408/413 itself
}

s.Post("/upload/:name", func(ctx rweb.Context) error { // streamed, never held whole
    f, err := os.Create(filepath.Join("uploads", filepath.Base(ctx.Request().Param("name"))))
    if err != nil {
        return err
    }
    defer f.Close()
    _, err = io.Copy(f, ctx.Request().BodyReader())
    return err // a body that could not be read: the server answers 400/408/413 itself
})

api := s.Group("/api", rweb.MaxBody(1<<20))         // per-group cap, 413 over it
```

- `BodyReader()` yields what `Body()` has buffered, then the rest from the connection. With no
  earlier `Body()` it is one-shot: a later `Body()` returns only what was left. Handler
  goroutine only, and not after the handler returns (`rweb.ErrBodyReadAfterHandler`).
- `Body()` grows with the bytes that arrive, not with the declared `Content-Length` or chunk
  size (v0.5.1+): a head naming 100 MB followed by a stall costs 64 KB. Bodies over 64 KB
  are regrown as they double (about 2× their size allocated); stream big uploads with
  `BodyReader()`.
- A body that cannot be read (malformed chunks, over the cap, past `ReadTimeout`, client gone)
  is answered by the server (`400`/`408`/`413`) and the connection closed, replacing whatever
  the handler wrote. No panic: `BodyReader()`'s `Read` and the multipart accessors return the
  error (`rweb.ErrBodyTooLarge` for the cap); `Body()` returns nil and `GetPostValue` /
  `FormValue` return `""`. **Check `ctx.Request().BodyErr()` after those before acting on the
  body** (`if err := ctx.Request().BodyErr(); err != nil { return err }`); the returned error
  is not sent to the error handler. A handler given an empty body that never checks is logged
  as a warning naming its route.
- Middleware around a `Proxy` route, after `ctx.Next()`: a body the proxy streamed upstream
  (over 256 KB) is not readable there. `Body()` is nil; `BodyErr()`, `BodyReader()`'s `Read`
  and the multipart accessors give `rweb.ErrBodyProxied`; form values are `""`. Returning that
  error keeps the upstream's response. A buffered (≤ 256 KB) body reads as usual.
- An unread remainder is drained after the handler when small (≤ 256 KB within 1 s), keeping
  the connection; otherwise the response carries `Connection: close`. `100 Continue` is sent
  only when something reads the body.
- An event stream (`SetSSE`, `SSEHandler`, `hub.Handler`) starts only once the request body is
  finished (v0.5.1+). An unread body gets the same drain; past it the stream is refused (`413`
  larger, `408` slower, `417` when the client waits for `100 Continue`) and the conn closed.
  A POST that streams its answer should read its body in the handler.
- `rweb.MaxBody(n)` (for `s.Use` / `s.Group`) only lowers the cap below `MaxRequestBodySize`.
  A `Content-Length` over `n` is refused before the rest of the chain; a chunked body when it
  passes `n`.
- `Request().Context()` sees a client disconnect only after the body has been read to its end.
- After a multipart form has been parsed from the connection, `Body()` is empty; call `Body()`
  first if both are needed.

## File Uploads

```go
s.Post("/upload", func(ctx rweb.Context) error {
    req := ctx.Request()

    // Get form field
    name := req.FormValue("name")

    // Get uploaded file
    file, header, err := req.GetFormFile("file")
    if err != nil {
        return err
    }
    defer file.Close()

    // Read file content
    data, err := io.ReadAll(file)
    if err != nil {
        return err
    }

    // Save to disk
    return os.WriteFile("uploads/"+header.Filename, data, 0666)
})
```

## Server-Sent Events (SSE)

### Single-Channel SSE

For simple cases where one channel feeds one endpoint:

```go
// Create event channel
eventsChan := make(chan any, 100)

// Option 1: Using SetupSSE
s.Get("/events", func(ctx rweb.Context) error {
    return s.SetupSSE(ctx, eventsChan)
})

// Option 2: Using SSEHandler helper
s.Get("/events2", s.SSEHandler(eventsChan))

// Send events from anywhere
eventsChan <- "event data"
eventsChan <- map[string]string{"type": "update", "data": "value"} // sent as JSON
eventsChan <- rweb.SSEvent{Type: "count", Data: 42}               // named event

// End this stream (flushes, then closes the connection)
eventsChan <- rweb.SSEClose
```

How a payload goes on the wire (bare on the channel or as `SSEvent.Data`):

| Payload | `data:` text |
|---------|--------------|
| `string`, `[]byte` | as is |
| `error`, `fmt.Stringer` | `Error()` / `String()` (a `time.Duration` reads `1.5s`) |
| bool, ints, uints, floats (incl. named types such as `type Level string`) | `strconv` form, e.g. `42`, `2.5`, `true` |
| anything else (structs, maps, slices, nil) | JSON, e.g. `{"a":1}` |

A payload with line breaks (`\n`, `\r\n` or `\r`) is sent as one `data:` line
per line, so the browser's `event.data` gets the whole text back, joined with
`\n`. Line breaks in an event name are removed. A payload JSON cannot encode
(a channel, a func) is logged and skipped.

To end a stream send `rweb.SSEClose`. The bare string `"close"` also ends it
(kept for compatibility); to send the text "close" as data, wrap it:
`rweb.SSEvent{Type: "message", Data: "close"}`. Closing the channel ends every
stream reading from it.

**One channel, one receiver per event.** Every client of an `SSEHandler` /
`SetupSSE` route reads from the same channel, and Go delivers each value to a
single receiver: with two browsers open, each event reaches one of them. Use
it for one client per route; for every event to every client, use `SSEHub`
(below), which gives each client its own channel.

#### Event IDs and reconnect delay

```go
eventsChan <- rweb.SSEvent{Type: "order", Data: order, ID: "1042"}       // id: 1042
eventsChan <- rweb.SSEvent{Type: "tick", Data: n, Retry: 5 * time.Second} // retry: 5000
```

`ID` sets the browser's last event ID; after a dropped connection EventSource
reconnects with it in the `Last-Event-ID` header, so the handler can resume:

```go
s.Get("/orders", func(ctx rweb.Context) error {
    since := ctx.Request().Header(consts.HeaderLastEventID) // "" on first connect
    ch := ordersAfter(ctx.Request().Context(), since)        // your producer
    return ctx.SetSSE(ch, "order")
})
```

`Retry` sets EventSource's reconnect delay (sent in whole ms, rounded up).
Empty / zero fields are not written. CR, LF and NUL are removed from an ID.
`SSEHub.Broadcast` keeps both on the event (they are not put in the JSON).

#### Cross-origin streams (CORS)

A stream sends **no** `Access-Control-Allow-Origin` by default (it was `*`
before N-054), so only the server's own pages can read it. To let other
origins' pages read streams:

```go
s := rweb.NewServerWithOptions(
    rweb.WithSSEAllowedOrigins("https://app.example.com", "admin.example.com:8443"),
)
// or ServerOptions{SSECfg: rweb.SSECfg{AllowedOrigins: []string{"*"}}}
```

Entries follow `WSOptions.AllowedOrigins`: `"*"` (any origin, sent as `*`), a
full origin (exact scheme/host/port, case-insensitive), a bare `host[:port]`
(any scheme) or `"null"`. A listed origin is echoed back with `Vary: Origin`.
With no list, a header the app set itself (middleware, before `SetSSE`) is
kept. `EventSource` with `withCredentials: true` also needs
`Access-Control-Allow-Credentials: true`, which rweb leaves to the app
(middleware), and browsers refuse it alongside `*`.

### SSE Hub (Multi-Client Broadcast)

SSEHub provides a fan-out pattern for broadcasting events to all connected clients.
Each client gets its own buffered channel, and the hub manages registration and
cleanup automatically. The hub is standalone — not tied to a specific server or route.

#### Basic Usage (zero-config)

```go
// Create the hub with sensible defaults (channelSize=8, maxDropped=3)
hub := rweb.NewSSEHub()

// Register the SSE endpoint. hub.Handler() manages per-client lifecycle:
// creates a buffered channel, registers it, and auto-unregisters on disconnect.
s.Get("/logs/stream", hub.Handler(s))

// Broadcast from anywhere — e.g., a log ingestion goroutine.
// Broadcast() JSON-wraps {type, data} and sends as a "message" SSE event,
// so JS clients use a single onmessage handler + JSON.parse(). The payload
// is {"data":...,"type":...} (data first). With no client connected it
// returns at once, encoding nothing (v0.5.1+): broadcasting every change is
// cheap, and an unencodable Data is logged only when someone was listening.
hub.Broadcast(rweb.SSEvent{
    Type: "log",
    Data: "2026-02-21 10:05:32 [INFO] User logged in",
})

// BroadcastAny is a convenience wrapper
hub.BroadcastAny("error", "disk usage at 92%")

// BroadcastRaw sends the SSEvent as-is without JSON wrapping —
// use when JS clients listen with addEventListener on specific event names
hub.BroadcastRaw(rweb.SSEvent{Type: "heartbeat", Data: "ok"})

// Check connected client count (useful for status endpoints)
count := hub.ClientCount()
```

#### SSEHubOptions (Hardened Configuration)

For production environments with frequent disconnections, proxies, or load balancers,
pass `SSEHubOptions` to configure heartbeat keepalives and stale client eviction:

```go
hub := rweb.NewSSEHub(rweb.SSEHubOptions{
    // Per-client channel buffer size. Larger values absorb more burst traffic;
    // smaller values detect slow clients faster. Default: 8
    ChannelSize: 16,

    // Max consecutive dropped messages before auto-evicting a stale client.
    // Prevents disconnected clients from accumulating and wasting broadcast cycles.
    // Default: 3. Set to 0 to disable auto-eviction (original skip-and-move-on behavior).
    MaxDropped: 3,

    // Sends an SSE comment (:keepalive) at this interval to all clients.
    // Prevents proxies, load balancers, and firewalls from killing idle connections
    // (typically 30-60s timeout). Default: 0 (disabled).
    HeartbeatInterval: 30 * time.Second,

    // Called once per removed client — normal disconnect or eviction. Optional.
    // Runs after the hub's lock is released, so it may call hub methods
    // (e.g. hub.ClientCount()). An eviction runs it on the broadcasting goroutine.
    OnDisconnect: func() {
        fmt.Println("Client disconnected")
    },
})

// Close() stops the heartbeat goroutine — call on shutdown.
// Safe to call multiple times, including concurrently.
defer hub.Close()
```

#### Log Stream Example

A real-time log viewer that tails application logs to all connected browsers:

```go
func main() {
    s := rweb.NewServer(
        rweb.WithAddress(":8080"),
        rweb.WithVerbose(),
    )

    logHub := rweb.NewSSEHub(rweb.SSEHubOptions{
        HeartbeatInterval: 30 * time.Second,
    })
    defer logHub.Close()

    // SSE endpoint — clients connect here to receive log events
    s.Get("/logs/stream", logHub.Handler(s))

    // Status endpoint
    s.Get("/logs/viewers", func(ctx rweb.Context) error {
        return ctx.WriteJSON(map[string]any{
            "viewers": logHub.ClientCount(),
        })
    })

    // Simulate log ingestion — in production this would tail a file or consume a queue
    go func() {
        entries := []string{
            "[INFO] Server started on :8080",
            "[INFO] Connected to database",
            "[WARN] Slow query detected (1.2s)",
            "[ERROR] Failed to send email: timeout",
            "[INFO] User alice logged in",
        }

        i := 0
        for range time.NewTicker(2 * time.Second).C {
            logHub.Broadcast(rweb.SSEvent{
                Type: "log",
                Data: fmt.Sprintf("%s %s", time.Now().Format("15:04:05"), entries[i%len(entries)]),
            })
            i++
        }
    }()

    // Run returns nil after a graceful shutdown (Ctrl-C / SIGTERM)
    if err := s.Run(); err != nil {
        log.Fatal(err)
    }
}
```

#### JS Client for SSE Hub

Since `Broadcast()` sends JSON-wrapped data under the standard "message" event type,
JS clients only need `onmessage` — no `addEventListener` required:

```js
const evtSource = new EventSource('/logs/stream');

evtSource.onmessage = function(e) {
    // payload is JSON: {"type": "log", "data": "10:05:32 [INFO] User logged in"}
    const payload = JSON.parse(e.data);
    console.log('[' + payload.type + ']', payload.data);
};

evtSource.onerror = function() {
    console.log('Disconnected — EventSource will auto-reconnect');
};
```

## WebSockets

### Registration

Use `s.WebSocket()` to register a handler that receives an upgraded `*rweb.WSConn`.
The framework handles the HTTP upgrade handshake automatically.
A request to the route that is not a valid handshake never reaches the handler and is
not logged as an error: a plain GET or a HEAD gets `426 Upgrade Required` with
`Upgrade: websocket`, an unsupported `Sec-WebSocket-Version` gets 426 with
`Sec-WebSocket-Version: 13`, and an incomplete handshake gets 400. A
cross-origin handshake gets 403 (see Safety Defaults).

A handshake (and `ctx.IsWebSocketUpgrade()`) is a **GET** whose `Upgrade` lists `websocket`
and whose `Connection` lists `upgrade`, matched as whole tokens over all lines of each
(v0.5.1+): `Connection: keep-alive` + `Connection: Upgrade` counts, `Connection: x-upgrade`
does not, and every `Sec-WebSocket-Extensions` line is read for a deflate offer. A POST with
the handshake headers is an ordinary POST (through `Proxy` too). Every `Cookie` line is read.

An error returned by the handler after the upgrade does not go to the error
handler (its HTML page could not be sent on a WebSocket). It is logged as
`[ERR] websocket "<path>" - error: ...`, unless it only reports the session
ending — `io.EOF`, a closed connection (the read after the peer's close
frame), `ErrWebSocketAlreadyClosed`, a connection reset — so a read loop can
simply `return err`. The connection closes when the handler returns, and
`ws.Done()` closes with it.

```go
s.WebSocket("/ws/echo", func(ws *rweb.WSConn) error {
    defer ws.Close(1000, "Closing")
    fmt.Printf("Client connected from %s\n", ws.RemoteAddr())

    // Send a welcome message
    ws.WriteMessage(rweb.TextMessage, []byte("Welcome"))

    // Read loop — echo messages back to the client
    for {
        msg, err := ws.ReadMessage()
        if err != nil {
            break
        }

        switch msg.Type {
        case rweb.TextMessage:
            ws.WriteMessage(rweb.TextMessage, msg.Data)
        case rweb.BinaryMessage:
            ws.WriteMessage(rweb.BinaryMessage, msg.Data)
        case rweb.CloseMessage:
            return nil
        }
    }
    return nil
})
```

### Compression (permessage-deflate)

`s.WebSocketWithOptions()` is `s.WebSocket()` with route options. With
`Compression: true`, rweb negotiates permessage-deflate (RFC 7692) with any
client that offers it (every browser does); others connect uncompressed.
Text and binary messages are then compressed transparently — the handler code
does not change.

```go
s.WebSocketWithOptions("/ws", rweb.WSOptions{Compression: true}, func(ws *rweb.WSConn) error {
    // ReadMessage / WriteMessage exactly as with s.WebSocket
    return nil
})
```

- Server → client keeps the compressor's 32 KB window between messages
  (context takeover), so a stream of similar messages (JSON with the same keys)
  compresses far better than each message alone. Client → server messages are
  independent (`client_no_context_takeover`).
- `CompressionLevel` sets the `compress/flate` level; 0 means 2. Level 1 is
  not a good choice for small messages in Go: it skips matching (and resets its
  history) for any flush under 128 bytes.
- The message size limit applies to the decompressed size.
- Off by default: `s.WebSocket()` and `ctx.UpgradeWebSocket()` never negotiate it.

### Safety Defaults

These apply to `s.WebSocket()`, `s.WebSocketWithOptions()` and a manual
`ctx.UpgradeWebSocket()` alike; `WSOptions` fields adjust them per route.

- **Same-origin check**: browsers send cookies with a WebSocket handshake from
  any page and apply no CORS, so a handshake whose `Origin` names another host
  than the request's `Host` (compared as host[:port], case-insensitively, any
  scheme) is refused with **403** before upgrading. No `Origin` header
  (curl, Go, mobile clients) is allowed; `Origin: null` is refused. Opt-outs:

  ```go
  rweb.WSOptions{
      // Further origins besides the server's own host: full origin, bare
      // host[:port] (any scheme), or "*" for any origin (no check).
      AllowedOrigins: []string{"https://app.example.com", "admin.example.com:8443"},
      // Or decide yourself; when set, it alone decides (Origin header or not).
      CheckOrigin: func(ctx rweb.Context) bool { return true },
  }
  ```

  Behind a reverse proxy that rewrites `Host` (rweb's own `Proxy` does), the
  origin's host is also matched against the proxy's `X-Forwarded-Host` when
  the proxy is a **trusted peer** (`TrustedProxies`; by default loopback and
  private ranges; v0.3.0+), so the public origin works with no configuration.
  This is safe because a page cannot add headers to a WebSocket handshake.
  Behind a proxy this server does not trust, list the public origin in
  `AllowedOrigins`. A manual `ctx.UpgradeWebSocket()` takes no options, so it
  gets the default check; it returns `rweb.ErrWebSocketOriginNotAllowed` with
  the 403 already set — return nil to send it (see Manual Upgrade).

- **Server pings** (`WSOptions.PingInterval`, default 30 s, negative disables;
  `WSOptions.PongTimeout`, default 10 s): the server pings the peer on the
  interval, and every frame the peer sends (pongs included) extends the read
  deadline to interval + pong timeout. A peer that vanishes without closing
  makes `ReadMessage` fail with a timeout (`os.ErrDeadlineExceeded`) after at
  most 40 s of silence, instead of blocking forever. Clients answer pings
  automatically, so idle-but-alive connections are kept. Only a handler that
  is reading sees pongs; a write-only handler relies on the write timeout.
  A negative `PongTimeout` keeps the pings (for proxies that drop idle
  connections) without the read deadline. No hand-written ping goroutine is
  needed any more. The ping goroutine stops when the handler returns.
- **Read deadlines with pings**: `ws.SetReadDeadline(t)` still works; a read
  fails at whichever comes first, `t` or the ping window. So an app deadline
  can shorten reads but does not switch off dead-peer detection (use
  `PingInterval: -1` for that). The zero time clears the app deadline.
  Frames are read through a 4 KB per-connection buffer, so a deadline bounds
  waiting on the socket: messages that already arrived are still returned
  after it passes, and the first read that must wait fails.
- **Write timeout** (`WSOptions.WriteTimeout`, default 10 s, negative disables):
  each socket write (a message, a `WriteMessages` batch, a ping, a close frame)
  must finish within it, so a peer that stops reading fails the writer instead
  of blocking it forever. `ws.SetWriteDeadline(t)` works as on a `net.Conn`: it
  overrides the per-write timeout while set (reaching a write already blocked,
  and failing writes once `t` is past); the zero time clears it. A write that
  fails after part of a frame went out leaves the stream unusable, and every
  later write returns the same error.
- **Subprotocols** (`WSOptions.Subprotocols []string`): the server selects the
  first protocol the client offers (`Sec-WebSocket-Protocol`, in the client's
  preference order) that the route lists, exact match, and names it in the 101;
  `ws.Subprotocol()` returns it. With no match, or none listed (`s.WebSocket`,
  `ctx.UpgradeWebSocket()`), the response names no subprotocol — an offer is
  never echoed back unchecked.

  ```go
  s.WebSocketWithOptions("/ws", rweb.WSOptions{Subprotocols: []string{"chat.v2", "chat.v1"}},
      func(ws *rweb.WSConn) error {
          switch ws.Subprotocol() { // "chat.v2", "chat.v1" or ""
          // ...
          }
          return nil
      })
  ```
- A ping, pong or close frame longer than 125 bytes, or without FIN, fails the
  connection: `ReadMessage` returns `rweb.ErrWebSocketBadControlFrame`, a close
  frame with code 1002 is sent and the connection is closed (RFC 6455 §5.5).
- Messages must follow the fragmentation sequence and text must be UTF-8
  (v0.3.0+), on the server and in `DialWebSocket` alike. A text or binary frame
  that arrives while a fragmented message is still open, or a continuation
  frame with no message to continue, fails the connection with 1002
  (`rweb.ErrWebSocketBadFragment`; RFC 6455 §5.4). A text message that is not
  valid UTF-8 fails it with 1007 (`rweb.ErrWebSocketInvalidUTF8`; §8.1),
  checked on the whole message after reassembly and inflating, so a multi-byte
  character split across fragments is fine. Binary messages are not checked.
  ```go
  msg, err := ws.ReadMessage()
  if errors.Is(err, rweb.ErrWebSocketInvalidUTF8) {
      // the peer was sent 1007 and the connection is closed; just return
  }
  ```
- Close frames from the peer are checked too (v0.3.0+), server and client
  alike. A close frame with no body (what a browser's `ws.close()` with no
  arguments sends) is answered with a close frame with no body; `OnClose`
  handlers get code 1005 for it, and `ws.Close(1005, "")` (echoing that code
  from a handler) also sends no body, since 1005 itself may not be sent. A
  close frame with a 1-byte body or a code that may not be sent (1005, 1006,
  1015, below 1000, 1004, unassigned 1016–2999, 5000 and up) fails the
  connection with 1002, and one whose reason is not UTF-8 with 1007:
  `ReadMessage` returns `rweb.ErrWebSocketBadClose` and no `OnClose` handler
  runs. Codes 1000–1003, 1007–1014 and 3000–4999 are accepted and echoed.
- Every other protocol error also fails the connection with a close frame
  (v0.3.0+, server and client alike; RFC 6455 §7.1.7): 1002 for RSV bits the
  connection did not negotiate (`rweb.ErrWebSocketBadRSV`), a frame masked
  wrongly for its sender (`rweb.ErrWebSocketBadMask`) or a reserved opcode
  (`rweb.ErrWebSocketInvalidOpcode`); 1009 for a frame, a reassembled message
  or an inflated message over the message limit
  (`rweb.ErrWebSocketPayloadTooLarge`); 1007 for compressed data that does not
  inflate (the error is the `compress/flate` one). The peer gets the code
  instead of a bare TCP close. An I/O error (EOF, reset, a read deadline) sends
  nothing and does not close the connection.
- Control frames this side sends are kept within the rules (v0.3.0+; RFC 6455
  §5.5, §7.4): `ws.Close(code, reason)` always sends a close frame the peer
  accepts. The reason is made valid UTF-8 (bad bytes → U+FFFD) and cut to
  123 bytes at a character boundary, so `ws.Close(1011, err.Error())` with a
  long error is safe; a code that may not be sent (0, 1004, 1005, 1006, 1015,
  1016–2999, 5000 and up) goes out as no code at all, reason dropped (the peer
  reports 1005). `WritePing`, and `WriteMessage`/`WriteMessages` with
  `PingMessage`/`PongMessage`, refuse a payload over 125 bytes with
  `rweb.ErrWebSocketBadControlFrame` before writing anything; the connection
  stays open.
- `WriteMessage`/`WriteMessages` send `TextMessage`, `BinaryMessage`,
  `PingMessage` and `PongMessage` only (v0.3.0+). Any other type returns
  `rweb.ErrWebSocketBadMessageType` with nothing written and the connection
  open: `CloseMessage` (use `ws.Close(code, reason)`, which checks the code
  and reason, stops further writes and waits for the peer's answer; a close
  frame written as a message did none of that), and values that are no
  message type (0 would be a continuation frame, 3–7 and 11–15 reserved
  opcodes, each of which a peer fails with 1002). A closed connection reports
  `rweb.ErrWebSocketAlreadyClosed` first, so an echo loop that writes back
  `msg.Type` gets that for the peer's `CloseMessage`, as before.

### Message Types

```go
rweb.TextMessage   // UTF-8 text data
rweb.BinaryMessage // Binary data
rweb.CloseMessage  // Connection close (read only: ReadMessage reports it; send with ws.Close)
rweb.PingMessage   // Ping control frame
rweb.PongMessage   // Pong control frame
```

### WSConn API Reference

```go
// Reading and writing
msg, err := ws.ReadMessage()              // Returns *WSMessage{Type, Data}
ws.WriteMessage(rweb.TextMessage, data)   // Send a message (one socket write); text, binary,
                                          // ping or pong, else rweb.ErrWebSocketBadMessageType
ws.WriteMessages(rweb.TextMessage, a, b)  // Several messages, one socket write

// Connection lifecycle
ws.Close(1000, "reason")                  // Send close frame, wait (≤ 2 s) for the peer's, disconnect
                                          // (reason cut to 123 bytes, made UTF-8; an unsendable
                                          // code such as 0 or 1006 goes out as no code)
ws.OnClose(func(code int, text string) {  // Register close handler (peer's close frame)
    fmt.Printf("Closed: %d %s\n", code, text)
})

// Ping/Pong keepalive — the server already pings every WSOptions.PingInterval
// (30 s by default); WritePing sends an extra one (≤ 125 bytes, else
// rweb.ErrWebSocketBadControlFrame and nothing sent)
ws.WritePing([]byte("ping"))
ws.SetPongHandler(func(data []byte) error {
    return nil
})
ws.SetPingHandler(func(data []byte) error {
    return nil // Default handler auto-replies with pong
})

// Shutdown signal — closed when the connection is closed from either side,
// or when the WebSocket handler returns.
// Use this to stop goroutines tied to the connection.
<-ws.Done()

// Configuration
ws.SetMaxMessageSize(10 * 1024 * 1024)    // Default: 10MB. A frame's declared length is not
                                          // reserved up front (v0.5.1+): payloads over 64 KB
                                          // grow as they arrive; a fragmented message over
                                          // the limit fails (1009) before it is appended
ws.SetReadDeadline(time.Now().Add(60 * time.Second)) // earlier of this and the ping window wins
ws.SetWriteDeadline(time.Now().Add(10 * time.Second)) // overrides WSOptions.WriteTimeout; zero clears

// Connection info
ws.RemoteAddr()  // Client's network address
ws.LocalAddr()   // Server's network address
ws.Subprotocol() // Subprotocol selected from WSOptions.Subprotocols ("" for none)
```

**Goroutines.** Writes (`WriteMessage`, `WriteMessages`, `WritePing`), `Close`
and the callback setters (`SetPingHandler`, `SetPongHandler`, `OnClose`) are
safe from any goroutine, also while the handler is blocked in `ReadMessage`.
Reading is single-owner: `ReadMessage` calls from two goroutines take turns
(each gets whole messages), and `Close` never reads alongside one. When a hub
calls `ws.Close` while the handler reads, the handler's `ReadMessage` returns
the peer's answering close frame (`CloseMessage`) — or an error if the peer
sends data first or never answers — and `Close` returns once it has, or after
2 s. Writing the close frame is bounded by the same 2 s (v0.5.1+), even with
`WSOptions.WriteTimeout` off or longer, so a peer that stopped reading cannot hold
`Close`, Shutdown's 1001 or the echo of the peer's close. Once the peer's close frame has been read, any further `ReadMessage`
returns `ErrWebSocketAlreadyClosed` at once (v0.3.0+), so a loop that reads on
past a `CloseMessage` ends instead of waiting. `Close` may also be called inside a ping, pong or `OnClose` handler; in an
`OnClose` handler it answers the peer's close frame with its own code (without
it, the peer's code is echoed back automatically).

### Chat Server with Broadcasting

A multi-client chat pattern using a Hub to manage connections:

```go
type Hub struct {
    clients    map[*rweb.WSConn]bool
    broadcast  chan []byte
    register   chan *rweb.WSConn
    unregister chan *rweb.WSConn
    mu         sync.RWMutex
}

func (h *Hub) Run() {
    for {
        select {
        case client := <-h.register:
            h.mu.Lock()
            h.clients[client] = true
            h.mu.Unlock()

        case client := <-h.unregister:
            h.mu.Lock()
            _, ok := h.clients[client]
            delete(h.clients, client)
            h.mu.Unlock()
            // Close outside the lock and off this loop: it waits up to 2 s
            // for the peer's close reply, which a vanished client never
            // sends, and every broadcast would wait with it.
            if ok {
                go client.Close(1000, "Disconnected")
            }

        case message := <-h.broadcast:
            h.mu.RLock()
            for client := range h.clients {
                if err := client.WriteMessage(rweb.TextMessage, message); err != nil {
                    go func(c *rweb.WSConn) { h.unregister <- c }(client)
                }
            }
            h.mu.RUnlock()
        }
    }
}

// Register the chat endpoint
s.WebSocket("/ws/chat", func(ws *rweb.WSConn) error {
    hub.register <- ws
    defer func() { hub.unregister <- ws }()

    // No ping goroutine needed: the server pings every 30 s by default and
    // drops a peer that stops answering (ReadMessage below then fails).
    // For other per-connection goroutines, select on ws.Done() to stop them.

    for {
        msg, err := ws.ReadMessage()
        if err != nil {
            break
        }
        if msg.Type == rweb.TextMessage {
            hub.broadcast <- msg.Data
        }
    }
    return nil
})
```

### Manual Upgrade

For advanced use cases, you can upgrade the connection manually in a regular handler
instead of using `s.WebSocket()`:

```go
s.Get("/ws/custom", func(ctx rweb.Context) error {
    if !ctx.IsWebSocketUpgrade() {
        return ctx.SetStatus(400).WriteString("Expected WebSocket upgrade")
    }

    ws, err := ctx.UpgradeWebSocket()
    if errors.Is(err, rweb.ErrWebSocketOriginNotAllowed) {
        return nil // cross-origin handshake: the 403 is already set
    }
    if err != nil {
        return err
    }
    defer ws.Close(1000, "Done")

    // Use ws.ReadMessage() / ws.WriteMessage() as usual
    return nil
})
```

### WebSocket Client (v0.3.0+)

`rweb.DialWebSocket` connects to any WebSocket server (rweb or not) and returns
the same `*rweb.WSConn` a server handler gets, so everything above applies:

```go
ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
defer cancel()
ws, resp, err := rweb.DialWebSocket(ctx, "wss://example.com/ws", rweb.WSDialOptions{
    Header:       http.Header{"Authorization": {"Bearer " + token}},
    Subprotocols: []string{"chat.v2", "chat.v1"}, // optional, in preference order
    Compression:  true,                           // optional permessage-deflate offer
})
if errors.Is(err, rweb.ErrWebSocketBadHandshake) && resp != nil {
    // The server answered but refused: resp.StatusCode, resp.Body (≤ 64 KB of it)
}
if err != nil {
    return err
}
defer ws.Close(1000, "")

go func() { // one goroutine reads; pings are answered and close frames replied to inside
    for {
        msg, err := ws.ReadMessage()
        if err != nil || msg.Type == rweb.CloseMessage {
            return
        }
        handle(msg)
    }
}()
_ = ws.WriteMessage(rweb.TextMessage, []byte("hello")) // writes from any goroutine
```

- **URL**: `ws://`, `wss://` (also `http://`, `https://`); IPv6 literals work
  (`ws://[::1]:8080/ws`); `wss://user:pass@host/` sends Basic auth unless
  `Header` has an `Authorization`.
- **ctx bounds the dial and handshake only**, as `net.Dialer.DialContext` does;
  `HandshakeTimeout` (default 30 s, negative = ctx only) bounds them too. A
  timeout or cancel gives an error wrapping `context.DeadlineExceeded` /
  `context.Canceled`. After that the connection lives until `Close`, a close
  frame or an I/O error. **Call `ws.Close` when done, also after a read error**:
  it stops the ping goroutine and closes the socket.
- **Keepalive defaults match the server's** (`WriteTimeout` 10 s, `PingInterval`
  30 s, `PongTimeout` 10 s; negative disables): the client pings, and a server
  that sends nothing at all (not even a pong) for 40 s fails `ReadMessage` with
  a timeout instead of hanging. Pongs are processed inside `ReadMessage`, so
  keep a reader running.
- **`Header`** adds request headers (`Origin`, `Cookie`, `User-Agent`, …); `Host`
  may name a virtual host. The handshake's own headers (`Upgrade`, `Connection`,
  `Sec-WebSocket-*`) and `Content-Length`/`Transfer-Encoding` are refused, as is
  any name that is not a token or a value with a control byte (CR/LF injection);
  nothing is dialed then.
- **`TLSConfig`** for `wss://` (cloned; `ServerName` defaults to the URL host;
  `h2` is dropped from `NextProtos`). **`NetDialContext`** replaces the TCP dial
  (a SOCKS or CONNECT tunnel; no `HTTP_PROXY` support otherwise).
- **The 101 is checked** (RFC 6455 §4.1): status, `Upgrade`/`Connection` tokens,
  `Sec-WebSocket-Accept` for the key sent, a subprotocol that was offered, and
  for compression only parameters this client can honour. Anything else fails
  with `ErrWebSocketBadHandshake`. The response head is capped at 1 MB.
- **Frames the server sends straight after its 101** (a greeting) are kept, not
  lost with the handshake's read buffer.
- **`Close` means "done now"**: once its close frame is out, messages still in
  flight are dropped until the server's close frame (≤ 2 s wait).

Runnable example: `examples/websocket_client` (talks to `examples/websocket`).

## Reverse Proxy

```go
// Proxy(urlPrefix, targetURL, stripPrefixSegments)

// /api/backend/* -> http://backend:8081/*
err := s.Proxy("/api/backend", "http://backend:8081", 2)
if err != nil {
    log.Fatal(err)
}
```

The upstream call carries the client's request context: a client that disconnects mid-proxy
cancels the upstream request, and the abandoned request is recorded as 502 without calling the
error handler (no `[ERR]` log line).

**The upstream path stays under the target's base path** (v0.5.1+). The router does not
resolve dot segments, so `/api/backend/../admin` reaches the route above. The part of the path
below the prefix has its `.` and `..` segments (also spelled `%2e`) resolved inside that part
(`/api/backend/a/../b` → `/b` upstream). A request whose `..` would climb above the prefix gets
a **400** from the proxy and is never sent: it used to go upstream as `/admin`, outside the
base path the route maps to. Other segments go as the client wrote them (`a%2eb`, `%2F`
untouched). A prefix written with a trailing slash (`"/api/backend/"`) is the same prefix as
without one; `GET /api/backend` used to reach `<target>/api/backend` with it.

From v0.3.0:

- **Redirects are passed through**, not followed: a 3xx from the upstream reaches the client.
  Earlier versions used `http.DefaultClient`, which followed them. A `Location` (or
  `Content-Location`) that is an absolute URL on the target's own scheme and host, under the
  target's base path, is mapped under the route's prefix (`http://backend:8081/login` →
  `/api/backend/login` for the example above), as nginx's `proxy_redirect default` does.
  Other URLs pass through as sent: another host, a path outside the target's base, and any
  relative reference (`/new`), since an upstream configured with a sub-path root URL already
  includes the prefix and a rewrite would double it. Cookie `Path` is not rewritten.
  So an app mounted under a prefix should be told that prefix as its base path (its root
  URL / `BASE_PATH` setting): it also puts root-relative links in its pages, and those
  would miss the prefix whatever the proxy did with `Location`.
- **The response is streamed** (`rweb.Stream`), not read into memory: the client gets bytes as
  the upstream sends them. An upstream `Content-Length` is kept; an unknown length goes chunked
  (unframed, ended by close, to an HTTP/1.0 client). An upstream that ends short closes the
  client's connection, so a truncated body never looks complete. HEAD, 204 and 304 are sent
  without a body. A **request** body up to 256 KB is buffered and sent with a Content-Length;
  a larger one is streamed to the upstream as the client sends it (chunked if the client sent
  it chunked), with the client's `Expect: 100-continue` passed on. An upstream that answers
  before reading the whole upload has its answer relayed and the client's connection closed.
  Streamed requests are not retried on a stale upstream connection (a 502); buffered ones are.
  Middleware around the route cannot read a streamed body after `ctx.Next()`
  (`rweb.ErrBodyProxied`; see Request Bodies).
- **Hop-by-hop headers are dropped both ways**: `Connection` and every header it names,
  `Keep-Alive`, `Proxy-Connection`, `TE`, `Trailer`, `Transfer-Encoding`, `Upgrade`,
  `Proxy-Authenticate`, `Proxy-Authorization`; also the request's `Expect` (rweb already
  answered `100 Continue`). Repeated request headers keep every line (they used to collapse to
  the last one).
- **WebSockets** (v0.3.0+): a handshake keeps its upgrade, and on the upstream's `101` the
  client's connection is tied to the upstream's: frames are copied both ways, unparsed, until
  either side closes (subprotocol, compression, pings and the close handshake are the two
  ends' business). Any other answer (a `403` from the upstream's origin check, say) reaches
  the client as a normal response. The upstream sees the target's `Host`; an rweb upstream
  that trusts the proxy (by default, one on loopback or a private network) admits the public
  origin through the `X-Forwarded-Host` the proxy sets, and one that does not needs it in
  `WSOptions.AllowedOrigins`. `Shutdown` closes a proxied socket at once (no `1001` from the proxy; an
  upstream that shuts down sends its own).
- **`X-Forwarded-*` is set**: `X-Forwarded-For` gets the peer's IP appended (`"client, proxy1,
  peer"`). `X-Forwarded-Proto` and `X-Forwarded-Host` are set to what this server saw,
  replacing values sent by an untrusted peer; a **trusted** peer's values (see
  `TrustedProxies` under Client IP, below; v0.3.0+) are passed on, so a TLS-terminating load
  balancer's `https` reaches the upstream. The upstream's `Host` is still the target's host.
- **Upstream failures**: no response headers within `ProxyResponseHeaderTimeout` → **504**;
  unreachable, refused or a bad response → **502** (was 500). Both still go to the error
  handler, which logs them and keeps the status. The timeout covers only the wait for the
  headers, not a long body.
- **A stalled upstream body** (v0.3.0+): with `ProxyReadTimeout` set, an upstream that sends
  nothing for that long mid-body has its request cancelled and the client's connection closed,
  so the client sees a truncated body. Only the wait on the upstream is timed, so a slow
  client is not cut off. Off by default (a proxied event stream or long poll may rightly go
  quiet); set it above the longest silence an upstream keeps, e.g. an SSE heartbeat interval.
- All `Proxy` routes of a server share one client with its own connection pool (32 idle conns
  per upstream host); `Shutdown` closes its idle connections. `Shutdown` also cuts off a
  proxied body still streaming, since it cancels every request context.

```go
s := rweb.NewServerWithOptions(
    rweb.WithAddress(":8080"),
    // 0 = default 60 s (nginx's proxy_read_timeout); negative = wait as long as the client does
    rweb.WithProxyResponseHeaderTimeout(30*time.Second),
    // off by default; > 0 bounds each wait for the upstream body mid-stream
    rweb.WithProxyReadTimeout(2*time.Minute),
)
```

## Request Information

```go
req := ctx.Request()

req.Method()              // GET, POST, etc.
req.Scheme()              // "http" or "https" (v0.1.31+: from the connection when the target has none; v0.3.0+: a trusted proxy's X-Forwarded-Proto first)
req.Host()                // Host the client asked for, as sent, port included: "example.com", "127.0.0.1:8080"
req.Path()                // /users/123
req.Query()               // Raw query string: "page=2&sort=name"
req.QueryParam("page")    // Single query parameter
req.PathParam("id")       // Route parameter
req.Header("Authorization") // Request header
req.Body()                // Raw request body bytes (read on first call; see Request Bodies)
req.BodyReader()          // The body as an io.Reader, streamed from the connection (v0.3.0+)
req.BodyErr()             // Why the body could not be read, or nil; check after Body()/FormValue (v0.3.0+)
req.FormValue("field")    // Form field value
req.GetPostValue("field") // POST form value
req.Context()             // context.Context, cancelled when the client disconnects (v0.2.0+)
```

`req.Host()` (v0.1.29+) follows RFC 9112: the host from an absolute-form request target if
there is one, otherwise the `Host` header, otherwise `"localhost"`. Before v0.1.29 it ignored
the `Host` header and returned `"localhost"` for every ordinary request — do not rely on it
for virtual hosting or a DNS-rebinding check on older versions; read `req.Header("Host")`.

A scheme and host are taken only from an absolute-form target (`http://host/path`), and only
from the part before `?`. Before v0.3.0 a `://` anywhere in the target counted, so
`GET /redirect?url=http://evil.com/admin` was routed to `/admin` with `Host()` `"evil.com"`.
A target that does not start with `/` and has no scheme (`OPTIONS *`, CONNECT's `host:port`)
is kept whole as `req.Path()`.

From v0.1.31 a request with more than one `Host` header, or a malformed one (whitespace,
`/`, `@`, a non-numeric port, ...), is answered `400` before any handler runs, so the value
is safe to echo. A missing `Host` is still tolerated.

`req.Scheme()` (v0.1.31+) is the scheme of an absolute-form target if there is one, otherwise
`"https"` when the connection is TLS and `"http"` when it is not. Before v0.1.31 it was `""`
for ordinary requests. Since v0.3.0, when the connection's peer is a **trusted proxy**
(`TrustedProxies`, see Client IP below; by default loopback and private ranges) and sends
`X-Forwarded-Proto: https` (or `http`), `Scheme()` is that value. So behind nginx/Caddy
terminating TLS on the same host or in Docker, `Scheme()` is `"https"` with no configuration,
and an `http` → `https` redirect on `Scheme()` no longer loops. Only the rightmost entry of the
header counts (the one the trusted proxy wrote; a client's forged entries sit to its left), and
any value other than `http`/`https` is ignored. From an untrusted peer the header is ignored.
`rweb.NoTrustedProxies()` turns this off. `Forwarded` (RFC 7239) is not read.

`req.Host()` does **not** take `X-Forwarded-Host`, from any peer: many nginx configs set
`Host` but pass a client's own `X-Forwarded-Host` through untouched, so a client could pick the
host an app puts in links (password-reset emails). Read the header yourself if your proxy
always overwrites it.

```go
// DNS-rebinding guard for a loopback-only server: allow-list the exact host:port
s.Use(func(ctx rweb.Context) error {
    if h := ctx.Request().Host(); h != "127.0.0.1:8080" && h != "localhost:8080" {
        return ctx.SetStatus(403).WriteString("unexpected Host")
    }
    return ctx.Next()
})
```

### Client IP and Trusted Proxies (v0.3.0+)

`ctx.ClientIP()` is the client's address. `X-Forwarded-For` and `X-Real-IP` are read **only
when the connection's peer is a trusted proxy**; from anyone else they are ignored and the
answer is the peer's address. Before v0.3.0 the leftmost `X-Forwarded-For` entry was
returned from any peer, so any client could pick its own "IP" (rate limits, audit logs).

`ServerOptions.TrustedProxies []netip.Prefix`:

| Value | Trusted peers |
|-------|---------------|
| `nil` (default) | loopback and private ranges: `127.0.0.0/8`, `::1`, `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `fc00::/7` (nginx/Caddy on the host, Docker, a VPC load balancer) |
| `rweb.NoTrustedProxies()` / `rweb.WithTrustedProxies()` | none: always the peer's address |
| `rweb.TrustAllProxies()` | every peer: leftmost entry, the old behaviour (only when every path in goes through a proxy that overwrites the header) |
| your list | e.g. `append(rweb.DefaultTrustedProxies(), netip.MustParsePrefix("203.0.113.0/24"))` |

```go
s := rweb.NewServerWithOptions(
    rweb.WithTrustedProxies(netip.MustParsePrefix("10.20.0.0/16")), // only the LB subnet
)
```

From a trusted peer, `X-Forwarded-For` is walked **right to left** (across all its header
lines), skipping trusted addresses; the first untrusted one is the client. So with a trusted
nginx at `10.0.0.5` and a trusted LB as the peer, `X-Forwarded-For: 1.2.3.4, 203.0.113.7,
10.0.0.5` gives `203.0.113.7`; `1.2.3.4` (forged by the client before nginx appended) is never
used. All trusted → the leftmost entry. An entry that is not an IP (`unknown`) stops the walk at
the last valid one. No answer from the header → `X-Real-IP` (if an IP) → the peer. Addresses
from headers come back canonical (`[2001:db8::1]:4711` → `2001:db8::1`, `::ffff:1.2.3.4` →
`1.2.3.4`). A synthetic `s.Request()` has no peer and reads the headers, unless no proxy is
trusted. The same list decides whether a `Proxy` route passes on `X-Forwarded-Proto`/`-Host`,
whether `req.Scheme()` takes a peer's `X-Forwarded-Proto`, and whether the WebSocket origin check
admits an origin through a peer's `X-Forwarded-Host` (see Request Information, and the
WebSockets Safety Defaults).

### Request Context (v0.2.0+)

`ctx.Request().Context()` is the request's `context.Context` (net/http's `Request.Context()`
counterpart). It is cancelled when the client closes the connection while the handler runs, when
the server shuts down (`Shutdown`, which `Run` calls on SIGINT/SIGTERM and which then waits
for handlers up to its deadline), and
always once the request is finished. Pass it to outbound calls, queries and worker pools:

```go
s.Post("/batch", func(ctx rweb.Context) error {
    results := runner.Run(ctx.Request().Context(), jobs) // stops if the tab closes
    return ctx.WriteJSON(results)
})

// SSE: the context lives for the whole stream, so a producer can stop when its client leaves
s.Get("/events", func(ctx rweb.Context) error {
    rc := ctx.Request().Context()
    ch := make(chan any)
    go func() {
        defer close(ch)
        for {
            select {
            case <-rc.Done():
                return
            case ch <- nextEvent():
            }
        }
    }()
    return ctx.SetSSE(ch, "update")
})
```

- Created on first call: a handler that never asks pays nothing. Asking starts a 1-byte
  background read on the connection (the way net/http detects a client leaving).
- Obtain it inside the handler; unlike the rweb `Context`, the returned `context.Context` may be
  kept and used from other goroutines.
- Disconnects are not watched (only the end of the request cancels) after `UpgradeWebSocket`
  or `GetConn()` (the connection's reads are theirs now; a WebSocket peer leaving shows up as a
  `ReadMessage` error), for a pipelined request (the next one is already queued), and for a
  synthetic `s.Request(...)`.
- A client that half-closes counts as gone, as with net/http. One that vanishes without closing
  (sleeping laptop) is not noticed until TCP gives up.
- Before v0.2.0 rweb had no request context; handlers had to use `context.Background()`, and
  slow work ran to completion after the client left.

## Handler Signature

All handlers follow this signature:

```go
func(ctx rweb.Context) error
```

Return `nil` for success, or an error which rweb will handle appropriately.

## Testing Endpoints

```bash
# Basic GET
curl http://localhost:8080/

# With headers
curl -H "Authorization: Bearer token" http://localhost:8080/api/users

# POST with form data
curl -X POST -d "name=John" http://localhost:8080/users

# File upload
curl -X POST -F "file=@document.pdf" http://localhost:8080/upload

# JSON body
curl -X POST -H "Content-Type: application/json" -d '{"name":"John"}' http://localhost:8080/users
```
