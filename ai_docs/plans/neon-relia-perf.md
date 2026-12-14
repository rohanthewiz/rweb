# Plan — Reliability & Performance Opportunities (2026-12-14)

Source: full code audit of all production Go files in `rweb`, `core/rtr/`, and `middleware/` (checked against `ai_docs/todo/next-list.md` to exclude completed N-028–N-087 and declined items).

## Ground Rules

1. Write the failing test (or race/bench reproduction) first before each fix.
2. Run `go test -race ./...`, `go vet ./...`, and `GOOS=windows go vet ./...` clean before committing.
3. Keep fixes focused and small; document non-obvious design choices inline.
4. Performance changes land only with before/after benchmark numbers (matching the project's 5% bar for CPU micro-optimizations; allocation/syscall reductions measured directly).
5. Update `README.md`, `CLAUDE.md`, and `ai_docs/SKILL.md` where app-visible behavior changes.

## Proposed Order of Work

```text
Phase 1  Memory safety & DoS resilience       R-01, R-02, R-07
Phase 2  Proxy & routing correctness          R-03, R-04, R-05
Phase 3  Protocol, concurrency & lifecycle    R-06, R-08
Phase 4  Performance (syscalls & allocs)      P-01 … P-06
Phase 5  Benchmark-gated micro-optimizations  P-07
```

---

## Phase 1 — Memory Safety & DoS Resilience

### R-01 · Zero-bandwidth OOM DoS via untrusted wire-length pre-allocation · priority high

**Where:**
- `request_body.go:428-440` (`bufferBodyUpTo`)
- `websocket.go:1271-1280` (`readFrame`)
- `websocket.go:793-801` (`ReadMessage` continuation)
- `Response.go:127-134` (`materializeBody`)

**Problem:**
- `bufferBodyUpTo` sets `want := lb.remain` and only caps `want` to `bodyGrowStep` (1 MB) when `lb.max <= 0` (cap disabled). Under the default 100 MB `MaxRequestBodySize`, `lb.max > 0`, so a 65-byte HTTP header claiming `Content-Length: 104857600` (or a 10-byte chunk size line `6400000\r\n`) followed by immediate EOF—or an idle stall when `ReadTimeout` is off—immediately allocates a **100 MB** slice in `slices.Grow` before a single body byte arrives.
- `WSConn.readFrame` calls `make([]byte, payloadLen)` up to `defaultMaxMessageSize` (10 MB) on a 14-byte frame header before reading payload bytes.
- `WSConn.ReadMessage` appends `data` to `ws.fragmentedMessage` *before* checking `int64(len(ws.fragmentedMessage)) > ws.maxMessageSize.Load()`, allocating up to ~20 MB before rejecting an over-limit fragmented message.
- `response.materializeBody` calls `slices.Grow(res.body, int(size))` trusting `bodyStreamSize` (e.g., an untrusted upstream's `Content-Length` through `Proxy` if middleware reads `res.Body()`) before reading.

**Fix:**
- Always cap per-read pre-allocation in `bufferBodyUpTo` (e.g., cap `want` to `bodyGrowStep` or progressively grow starting at 64 KB as bytes actually arrive). Legitimate ≤ 1 MB bodies still allocate once.
- In `readFrame`, read payloads larger than a threshold (e.g., 64 KB) into progressively grown slices via `io.CopyN` / chunked reads instead of a single upfront `make([]byte, payloadLen)`.
- In `ReadMessage` continuation handling, check `int64(len(ws.fragmentedMessage))+int64(len(data)) > ws.maxMessageSize.Load()` *before* `append`.
- In `materializeBody`, read sized streams above a small threshold progressively (or cap initial growth) rather than trusting an arbitrarily large `size` up front.

**Tests:**
- Wire tests sending `Content-Length: 100MB` + immediate EOF, `6400000\r\n` + immediate EOF, WebSocket 10 MB frame header + immediate EOF, and over-limit fragmented frames; verify low peak allocation (`testing.AllocsPerRun` / `runtime.MemStats`).

---

### R-02 · Unbounded memory retention in pooled `Context` and `wsDeflate` · priority high

**Where:**
- `args.go:58-60` (`Args.Reset`) & `Context.go:323-327` (`Clean`)
- `Context.go:307` (`ctx.params`)
- `Context.go:339-352` (`ctx.data`, `ctx.parsedCookies`)
- `websocket_deflate.go:199, 243-249` (`wsDeflate.compress`, `wsDeflate.decompress`)

**Problem:**
- `Args.Reset()` only slices `a.args = a.args[:0]`. One large `application/x-www-form-urlencoded` POST (up to 100 MB) or 1 MB query string permanently pins `argsKV.key`/`value` backing arrays and `Args.buf` in `contextPool`, bypassing `maxRetainedBuf` (256 KB) and `maxRetainedHeaders` (256).
- `ctx.params = ctx.params[:0]` does not call `clear(ctx.params)` (unlike `headers`), leaving parameter strings reachable past `len` in pooled contexts.
- `delete` on `ctx.data` and `ctx.parsedCookies` never shrinks Go map bucket arrays; a 1 MB `Cookie` header with thousands of cookies or a request populating many `ctx.data` keys permanently bloats pooled maps.
- In `wsDeflate.decompress`, `d.dict = append(d.dict, out...)` followed by copying the trailing 32 KB into `d.dict[:0]` permanently pins a multi-MB backing array if one large compressed message arrives with context takeover. `d.wbuf.Reset()` similarly never drops an oversized buffer (unlike `WSConn.wbuf`'s `maxRetainedWriteBuf`).

**Fix:**
- Add a retention-capped reset for `Args` (used in `Context.Clean`): drop `a.buf` if `cap(a.buf) > maxRetainedBuf`, drop `a.args` if `cap(a.args) > maxRetainedHeaders` or if any retained `key`/`value` slice exceeds a cap (and zero truncated slots).
- Call `clear(ctx.params)` before truncating `ctx.params = ctx.params[:0]`; drop if `cap > maxRetainedHeaders`.
- Replace `for k := range m { delete(m, k) }` with `clear(m)` (or reallocate/nil out when `len(m)` exceeded a threshold before clearing).
- In `wsDeflate.decompress`, if `len(out) >= maxWindow`, copy only `out[len(out)-maxWindow:]` into a ≤ `maxWindow`-sized `d.dict` instead of appending `out` first. In `wsDeflate.compress`, drop `d.wbuf` if `d.wbuf.Cap() > maxRetainedWriteBuf` after use.

**Tests:**
- Extend `buffer_retention_test.go` to verify `postArgs`, `queryArgs`, `params`, `parsedCookies`, `data`, and `wsDeflate` (`dict` and `wbuf`) all release oversized backing storage.

---

### R-07 · Unbounded unread-body drain on SSE endpoints · priority medium

**Where:**
- `request_body.go:785-792` (`settleBody`)

**Problem:**
- For SSE routes, `settleBody` calls `req.drainBody(-1, 0)` (no byte limit, no timeout). A client sending `GET /events` with `Content-Length: 100000000` (and sending nothing under default `ReadTimeout: 0`) pins the goroutine and its `SSEHub` registration indefinitely—and even receives `100 Continue` if requested.

**Fix:**
- Apply `postHandlerDrainMax` (256 KB) and `postHandlerDrainTimeout` (1 s) to SSE unread bodies (and refuse / avoid sending `100 Continue` on unread bodies). If the body exceeds the drain bound or stalls, either answer with 413/408 and run `sseCleanup`, or disable the 1-byte disconnect read on that connection.

**Tests:**
- Wire test sending `GET /events` with `Content-Length: 10MB` and stalling; assert the handler/connection exits promptly and `SSEHub.ClientCount()` returns to 0.

---

## Phase 2 — Proxy & Routing Correctness

### R-03 · Data race & cross-request body corruption in `Proxy` · priority high

**Where:**
- `Server.go:1336-1338` (buffered body ≤ 256 KB)
- `Server.go:1357-1360` (streamed chunked body > 256 KB)
- `proxy.go:623-750` (`proxyRequestBody`)

**Problem:**
- Buffered path: `bytes.NewBuffer(ctxReq.Body())` aliases the pooled `ctx.request.body` slice into `http.Transport`'s asynchronous `writeLoop` goroutine.
- Streamed chunked path: `io.MultiReader(bytes.NewReader(rq.body), upBody)` puts the pre-buffered 256 KB prefix *outside* `proxyRequestBody`'s lease. If the upstream sends an early response (e.g., 401/413/302) or the call is cancelled before `writeLoop` finishes reading `bytes.NewReader(rq.body)`, `upBody.detach()` sees `inRead == false` and returns immediately.
- In both cases, `ctx.Clean()` retains `ctx.request.body`'s backing array (`<= maxRetainedBuf = 256 KB`), and the next keep-alive request or pooled context user overwrites the slice concurrently while `http.Transport` is still reading it.

**Fix:**
- Buffered path: pass an owned copy (`bytes.Clone(body)`) or detach `rq.body` from the pooled context (`body := rq.body; rq.body = nil`) when handing it to `http.Request`. (Use `bytes.Clone` if post-proxy middleware must still be able to read `ctx.Request().Body()`.)
- Streamed chunked path: store the pre-buffered prefix inside `proxyRequestBody` and serve it inside `proxyRequestBody.Read` under `b.mu` (or clone it before passing to `MultiReader`), so `detach()` guarantees no goroutine references `rq.body` before `Clean()` runs.

**Tests:**
- `-race` test in `proxy_upload_test.go`: slow-reading upstream sends an immediate 401 before draining a ~200 KB buffered POST and a ~512 KB chunked POST, followed immediately by a second keep-alive POST with different payload bytes on the same connection.

---

### R-04 · `Proxy` path traversal out of target base path & trailing-slash prefix bug · priority high

**Where:**
- `Server.go:1225` & `Server.go:1255-1260` (`Server.proxy`)

**Problem:**
- **Path traversal**: `parseURL` leaves `..` segments intact, so `GET /api/../admin` routed to `s.Proxy("/api", "http://backend/v1", 1)` sets `pathWoPrefix = "/../admin"`, and `path.Join("/", "", "/v1", "/../admin")` evaluates to **`/admin`**, escaping `tURL.Path` (`/v1`) or `strippedPrefix` on the upstream server.
- **Trailing-slash prefix mismatch**: `pathPrefix = strings.TrimPrefix(pathPrefix, "/")` leaves a trailing slash if the route was registered as `s.Proxy("/api/", "http://backend/v1", 1)`. Line 1535 registers `"/api"` without a trailing slash; `GET /api` fails `strings.Index("/api", "api/")` (`-1`), leaving `pathWoPrefix = "/api"` and proxying to `http://backend/v1/api` instead of `http://backend/v1`.

**Fix:**
- Normalize `pathPrefix = strings.Trim(pathPrefix, "/")`.
- Strip `pathPrefix` anchored at the start of `ctxReq.Path()` (`strings.TrimPrefix`), not via an unanchored `strings.Index`.
- Normalize `pathWoPrefix = path.Clean("/" + pathWoPrefix)` (or reject `..` segments) *before* joining with `strippedPrefix` and `tURL.Path` so client path segments can never escape the upstream base path.

**Tests:**
- Add cases to `proxy_test.go`: `GET /api/../secret` against `Proxy("/api", target+"/v1", 1)` stays under `/v1/secret` (or returns 400/404); `Proxy("/api/", target+"/v1", 1)` handles `GET /api` as `/v1` and `GET /api/x` as `/v1/x`.

---

### R-05 · Radix router (`core/rtr`) matching & `uint8` overflow bugs · priority high

**Where:**
- `core/rtr/Tree.go:189-214, 238-240` (`LookupNoAlloc`)
- `core/rtr/treeNode.go:148-169` (`addChild`)

**Problem:**
1. **Empty segment / double slash captured in `:param`**: On entering `node.parameter`, `i` starts at `1` without checking `path[0] == '/'`. On `/users/:id`, `GET /users//admin` matches with `Param("id") == "/admin"`; on `/users/:id/posts`, `GET /users///posts` matches with `Param("id") == "/"`.
2. **Missed `*wildcard` fallback on zero-data `:param` and internal static nodes**: If `/*path` (e.g., an SPA root) is registered alongside `/users/:id/profile` (or `/files/*path` alongside `/files/:id/meta`), requesting `/users/42` or `/files/logo.png` enters `:id` (whose `data` is zero) and returns zero (404) at line 213 instead of jumping to `notFound` (which invokes `wildcard`). Same at line 239 when an internal static node's `data` is zero. Additionally, failed radix walks leave partially extracted `:param`s in `ctx.request.params` for `notFoundHandler`, `methodNotAllowedHandler`, or wildcard handlers.
3. **`uint8` wraparound in `addChild`**: `endIndex` and `diff + uint8(len(node.indices))` use `uint8` arithmetic. A route with byte `0xff` or a 256-byte child span wraps `uint8` to `0`, panicking at registration or breaking child lookups.

**Fix:**
- Reject `path[0] == '/'` before entering `node.parameter` (fall through to `notFound` / wildcard).
- Check whether `node.data` is zero (or track a `hasData bool` on `treeNode`, avoiding a `comparable` constraint on generic `T`) at lines 213 and 239; if unset, `goto notFound` to try the saved `wildcard`.
- Truncate `ctx.request.params` back to `0` on wildcard fallback or radix miss (before 404/405 hooks run).
- Change `endIndex` to `uint16` and compute new slice lengths in `int` in `addChild`.

**Tests:**
- Unit tests in `core/rtr/RadRouter_test.go`: double-slash paths against `:param`, `*wildcard` fallback alongside `:param` and split static routes, no stale params on 404/405/wildcard fallback, and high-byte / `0xff` UTF-8 routes in `addChild`.

---

## Phase 3 — Protocol, Concurrency & Lifecycle Hardening

### R-06 · Multi-header & upgrade-method edge cases · priority medium

**Where:**
- `Context.go:609` (`parseCookies`)
- `Context.go:890-920` (`IsWebSocketUpgrade`)
- `websocket.go:627-633, 662` (`performHandshake`)

**Problem:**
- `parseCookies` calls `ctx.request.Header("Cookie")`, reading only the first `Cookie` header line and dropping cookies from lines 2+ (RFC 9113 §8.2.3).
- `IsWebSocketUpgrade` and `performHandshake` read only the first `Connection` header (breaking two-line `Connection: keep-alive` + `Connection: Upgrade`), use `strings.Contains` instead of token matching (`hasToken`), and `IsWebSocketUpgrade` only excludes `HEAD` instead of requiring `GET` (causing `Server.proxy` at `Server.go:1297` to treat a `POST` carrying WebSocket headers as an upgrade).
- `performHandshake` inspects only the first `Sec-WebSocket-Extensions` header line (unlike `selectSubprotocol` and `websocket_client.go:574`).

**Fix:**
- Walk all `Cookie` headers in `parseCookies` (pairs cleanly with P-03).
- Require `ctx.request.method == consts.MethodGet` in `IsWebSocketUpgrade`.
- Add a small helper checking `hasToken` across all lines of a named header in `ctx.request.headers`, and use it for `Connection` and `Upgrade` in `IsWebSocketUpgrade`/`performHandshake`.
- Iterate all `Sec-WebSocket-Extensions` lines in `performHandshake`.

**Tests:**
- Multi-line `Cookie`, multi-line `Connection`, multi-line `Sec-WebSocket-Extensions`, `Connection: x-upgrade` rejected, and `POST` with WebSocket headers through `Proxy` not treated as an upgrade.

---

### R-08 · Concurrency, shutdown & error-path polish · priority medium

**Where:**
- `Context.go:657-686` (`SetCookieWithOptions`)
- `websocket.go:1838-1848` (`SetWriteDeadline`)
- `websocket.go:1523, 1627` (`Close`, `goingAway`)
- `Server.go:2167-2174` (`runUntilSignal`)
- `Server.go:3231-3295` (`writeResponse`) & `Server.go:3604, 3663, 3687` (`sendSSE`)
- `middleware/stylus/stylus.go:57` (`If-None-Match`)

**Fixes:**
1. **`SetCookieWithOptions`**: copy `*cookie` by value (`c := *cookie`) before applying server defaults so callers sharing a `*Cookie` template across goroutines don't race.
2. **`SetWriteDeadline`**: keep `ws.deadlineMu` locked across `ws.conn.SetWriteDeadline` (matching `SetReadDeadline`) and apply under `deadlineMu` in `applyWriteDeadline` so concurrent calls cannot reorder deadlines on `ws.conn`.
3. **`Close` / `goingAway`**: bound the close-frame write with `closeHandshakeTimeout` (2 s) when `ws.writeTimeout == 0` (disabled) or longer than `closeHandshakeTimeout`, matching `failConnection`.
4. **`RunWithHttpsRedirect` shutdown**: run `s.Shutdown(ctx)` and `redirector.Shutdown(ctx)` concurrently (with a `WaitGroup`) so both listeners stop immediately and share the `ShutdownTimeout` budget.
5. **`writeResponse` & `sendSSE`**:
   - On header-write failure at `Server.go:3231`, run `closeBodyStream()` / `sseCleanup()` and `return` instead of entering `sendSSE` or body-stream writers on a closed conn.
   - In `sendSSE`, clear `err = nil` after logging a failed `SendConnectedEvent` (or use explicit `return nil` on channel close / `SSEClose`).
6. **`middleware/stylus`**: parse `If-None-Match` per RFC 9110 §13.1.2 (weak tags, comma lists, `*`) instead of exact `==`.

---

## Phase 4 — Performance Wins (Syscalls & Allocations)

### P-01 · `StaticFS` write coalescing, precomputed headers & cached `Date` · impact high

**Where:**
- `static_fs.go:54-62, 249-268, 337-357`
- `send.go:63` (`setFileHeaders`) & `file_serve.go:190` (`serveBody` 304)
- `http.go:360-399` (`dateLine`, `appendDateLine`)

**Problems:**
- `serveFSFile` always allocates `bytes.NewReader(f.body)`, discards it to allocate a second `bytes.NewReader(f.gz)` on gzipped responses (and allocates even on 304s), and passes it to `Stream`. Because `response.bodyStream != nil` disables `writeResponse`'s 8 KB coalescing (`Server.go:3224`), every small embedded asset takes **2 syscalls / 2 TLS records** + `*io.LimitedReader` and `*bytes.Reader` allocations, with no `sendfile(2)` benefit.
- `setFileHeaders` and `serveBody` (304) still call `time.Now().UTC().Format(http.TimeFormat)` on every file response (allocating a string per request) instead of reusing the per-second cached value in `cachedDateLine`.
- `StaticFS` re-runs `fileType`, string concatenation (`mimeType+"; "+CharsetUTF8`), and `modTime.UTC().Format` on every request, and `loadFSTree` SHA-256-hashes compressible files twice (`static_fs.go:337, 357`).

**Fix:**
- Store `value string` alongside `line []byte` in `dateLine` (`http.go`) and expose a `cachedDateValue(time.Now())` helper for `setFileHeaders` and `serveBody` 304 (preserving synthetic `s.Request()` `Header("Date")` compatibility with 0 allocs).
- Precompute `contentType`, `lastModified`, and `downloadable` on `fsFile` at registration, and derive `gzEtag` from `f.etag` without hashing twice.
- For in-memory `StaticFS` bodies (`fileBody.bytes []byte` or small bodies ≤ `coalesceBodyMax`), skip `bytes.NewReader` / `Stream` and write into `ctx.response.body` (or coalesce directly in `writeResponse`) so assets ≤ 8 KB go out in 1 syscall / 1 TLS record with ~0 allocs.

**Benchmark:** add `BenchmarkStaticFSKeepAlive` (plain + TLS, small CSS/JS gzipped + 304) and compare before/after ns/op, B/op, allocs/op.

---

### P-02 · Zero-allocation `Group` middleware chain · impact high

**Where:**
- `Group.go:183-234` (`Group.wrap`, `contextWrapper`)
- `Context.go:194, 460-465` (`handlerIndex`, `Next`)

**Problem:**
- `Group.wrap` allocates a `&contextWrapper` + `func() error` closure **per middleware per request** (2N allocations on every grouped request) and changes the concrete type seen by group middleware from `*context` to `*contextWrapper`.

**Fix:**
- Flatten `g.handlers` + `handler` into a single `[]Handler` slice once at registration (`Group.wrap`).
- Add a small group-chain state on `context` (`groupHandlers []Handler`, `groupIndex int`, reset in `Clean`) so `(*context).Next()` advances the active group chain when set and falls back to `s.handlers` otherwise (preserving nested-call safety if a handler ever switches chains).
- Result: **0 allocations/req** for grouped middleware and `*context` preserved everywhere.

**Benchmark:** `BenchmarkGroupMiddleware` (1 and 4 group middlewares) comparing before/after allocs/op and ns/op.

---

### P-03 · Direct zero-overhead request cookie parsing · impact medium

**Where:**
- `Context.go:603-633, 715-799` (`parseCookies`, `GetCookie`, `DeleteCookie`, `HasCookie`)

**Problem:**
- `parseCookies()` allocates an `http.Header`, `[]string`, `http.Request`, `[]*http.Cookie`, and a `*Cookie` per cookie via `newCookieFromStd` on every cookie-reading request. Request `Cookie` headers only carry `name=value` pairs (never `Path`/`Domain` attributes).

**Fix:**
- Parse all `Cookie` header lines directly into a pooled `map[string]string` (or scan directly on single lookups if unparsed), following RFC 6265 §4.2.1 (`;` split, OWS trim, optional surrounding quotes). Pairs with R-06 (multi-header fix) and R-02 (bounded map retention).

**Benchmark:** `BenchmarkGetCookie` (single and multi-cookie headers) comparing before/after allocs/op and ns/op.

---

### P-04 · Eliminate per-chunk string allocation in `writeChunkedBody` · impact medium

**Where:**
- `Server.go:3500` (`writeChunkedBody`)

**Problem:**
- `hexLen := strconv.FormatInt(int64(n), 16)` allocates a string on every chunk despite `chunkBufPool` (N-070).

**Fix:**
- Format into a stack buffer `var hexBuf [16]byte; hexLen := strconv.AppendInt(hexBuf[:0], int64(n), 16)`.

**Benchmark:** `BenchmarkKeepAliveChunked` / `BenchmarkKeepAliveChunkedTLS`.

---

### P-05 · `SSEHub.Broadcast` fast path & struct marshaling · impact medium

**Where:**
- `sse_hub.go:247-274` (`SSEHub.Broadcast`)

**Problem:**
- Allocates `map[string]any{"type": ..., "data": ...}` and runs `json.Marshal` (including map-key sorting) even when `len(h.clients) == 0`.

**Fix:**
- Check client count under `h.mu.RLock()` and return early when `0`.
- Marshal a 2-field struct `type sseBroadcastPayload struct { Type string `json:"type"`; Data any `json:"data"` }` instead of `map[string]any`.

**Benchmark:** `BenchmarkSSEHubBroadcast` (0 clients and N clients).

---

### P-06 · Batch `crypto/rand.Read` for WebSocket client frame masking · impact low-medium

**Where:**
- `websocket.go:1455-1458` (`WSConn.appendFrame`)

**Problem:**
- Every outgoing client frame (`DialWebSocket`) invokes `crypto/rand.Read(mask[:])` for 4 bytes under `writeMutex`.

**Fix:**
- Keep a small CSPRNG buffer on `WSConn` (e.g., `maskBuf [256]byte`, `maskOff int`, guarded by `writeMutex`), refilling with `crypto/rand.Read` once every 64 frames. Preserves cryptographic unpredictability per RFC 6455 §5.3 while cutting CSPRNG calls 64×.

**Benchmark:** client-role `BenchmarkWSEcho`.

---

## Phase 5 — Benchmark-Gated Micro-Optimizations

### P-07 · Request-head header dispatch & token-table validation · gate: ≥ 5% on `BenchmarkKeepAliveBrowser*`

**Where:**
- `Server.go:2557-2615` (header classification loop)
- `Request.go:298-305` (`request.Header`)
- `http.go:129-143` (`isValidHeaderKey`) & `http.go:315-323` (`isValidHostHeader`)

**Changes to test:**
- Switch on `len(key)` + `headerKeyEqual` in `serveConn`'s header loop (eliminates up to 6 `strings.EqualFold` calls per incoming header for common headers like `Accept-Encoding`, `Accept-Language`, `Authorization`, `Referer`, `Sec-Fetch-*`).
- Use `headerKeyEqual` in `request.Header`.
- Replace `strings.IndexByte` inside the inner byte loops of `isValidHeaderKey` and `isValidHostHeader` with `[256]bool` lookup tables.

**Gate:** Keep only if interleaved runs of `BenchmarkKeepAliveBrowser` / `BenchmarkKeepAliveBrowserTLS` show a clear, repeatable win (consistent with the bar applied in N-044).
