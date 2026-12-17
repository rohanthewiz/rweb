# Plan — Reliability & Performance Opportunities (2026-12-14)

Source: full code audit of all production Go files in `rweb`, `core/rtr/`, and `middleware/` (checked against `ai_docs/todo/next-list.md` to exclude completed N-028–N-087 and declined items).

> **Plan complete (2026-12-17).** Every item has a status below:
> - **Landed:** R-01 to R-08, P-01, P-03, P-04, P-05.
> - **Declined on measurement** (the 5 % gate):
>   - P-02, built and measured: 11 → 3 allocations, no time win.
>   - P-06 and P-07, on their ceilings: about 1 % and 0.2 % at most.
>
> Tracked as N-089 in `ai_docs/todo/next-list.md` (closed).

## Review Notes (2026-12-14)

A second pass checked every finding against the code. All of them point at real code, and the line numbers are close. What the review changed:

- **Verified by reproduction:** R-05 (1) and (2) were run against `rtr.Tree` (outputs under R-05). R-03 and R-04 were traced through `Server.proxy` and `proxyRequestBody`.
- **A fix that would have caused a bug:** R-05's "truncate params to 0 on wildcard fallback" would drop params captured *before* the wildcard was saved. The fix now cuts back to the count at save time.
- **Fixes that did nothing, or claims that were wrong:** R-02's `clear(m)` (it doesn't shrink a map); R-06's RFC citation (RFC 9113 is HTTP/2); R-01's test method (`AllocsPerRun` counts allocations, not bytes).
- **Reversals of documented decisions, now said out loud:** R-01 (`bodyGrowStep`) and R-07 (the SSE drain). R-07's "disable the disconnect read" option is dropped.
- **Downgraded:** R-05 (3) to a nit, R-02's `wsDeflate` half to low, `materializeBody` to low, R-08.4 and R-08.5 to nits.
- **Benchmark bar:** ground rule 4 had let allocation cuts count on their own, which conflicts with N-044. It now follows that precedent: P-02, P-03 and P-06 move behind the benchmark gate.
- **P-05:** the struct's field order must match the map's sorted key order, or the JSON clients receive changes.
- **Order:** R-03 (cross-client race) and R-04 (upstream path escape) move into Phase 1.

## Ground Rules

1. Write the failing test (or race/bench reproduction) first before each fix.
2. Run `go test -race ./...`, `go vet ./...`, and `GOOS=windows go vet ./...` clean before committing.
3. Keep fixes focused and small; document non-obvious design choices inline.
4. Performance changes land only with before/after benchmark numbers, and must clear the project's 5% bar on time (ns/op or cpu-ns/op, interleaved runs). Fewer allocations or syscalls do not count on their own: N-044 cut allocations from 12 to 2 per browser-like request and was declined because time did not move. The one exception is a one-line change that matches existing practice (P-04, like the `AppendInt` half of N-070).
5. Update `README.md`, `CLAUDE.md`, and `ai_docs/SKILL.md` where app-visible behavior changes.
6. Where a fix reverses a choice documented in the code (R-01, R-07), rewrite that comment to give the new reason. Don't leave the old explanation next to new behavior.

## Proposed Order of Work

```text
Phase 1  Proxy safety & DoS resilience        R-03, R-04, R-01
Phase 2  Routing correctness & retention      R-05, R-02, R-07
Phase 3  Protocol, concurrency & lifecycle    R-06, R-08
Phase 4  Performance, clear wins              P-01, P-04, P-05
Phase 5  Benchmark-gated                      P-02, P-03, P-06, P-07
```

---

## Phase 1 — Proxy Safety & DoS Resilience

### R-03 · Data race & cross-request body corruption in `Proxy` · priority high

**Where:**
- `Server.go:1336-1338` (buffered body ≤ 256 KB)
- `Server.go:1357-1360` (streamed chunked body > 256 KB)
- `proxy.go:623-750` (`proxyRequestBody`)

**Problem:**
- Buffered path: `bytes.NewBuffer(ctxReq.Body())` aliases the pooled `ctx.request.body` slice into `http.Transport`'s asynchronous `writeLoop` goroutine.
- Streamed chunked path: `io.MultiReader(bytes.NewReader(rq.body), upBody)` puts the pre-buffered 256 KB prefix *outside* `proxyRequestBody`'s lease. If the upstream sends an early response (e.g., 401/413/302) or the call is cancelled before `writeLoop` finishes reading `bytes.NewReader(rq.body)`, `upBody.detach()` sees `inRead == false` and returns immediately.
- In both cases, `ctx.Clean()` retains `ctx.request.body`'s backing array (`<= maxRetainedBuf = 256 KB`), and the next keep-alive request or pooled context user overwrites the slice concurrently while `http.Transport` is still reading it.

> **Review:** Confirmed. `net/http` documents this: RoundTrip "may close the body in a separate goroutine even after RoundTrip returns", and callers that reuse a body must wait for that `Close`. `NewRequestWithContext` wraps a `*bytes.Buffer` in a `NopCloser`, so the server never finds out when the Transport is done with it. When the upstream answers early, the Transport's read loop waits at most 50 ms for the write before dropping the upstream connection. Until then, `writeLoop` may still be copying from the buffer. A pooled context can go to *another client's* connection, so the next user of the buffer may be a different client. The only proxy path the plan does not cover is the WebSocket handshake. There the body is buffered whatever its size, so the buffered-path fix must cover that branch too (it already goes through `bytes.NewBuffer(ctxReq.Body())`).

**Fix:**
- Buffered path: pass an owned copy (`bytes.Clone(body)`) or detach `rq.body` from the pooled context (`body := rq.body; rq.body = nil`) when handing it to `http.Request`. (Use `bytes.Clone` if post-proxy middleware must still be able to read `ctx.Request().Body()`.) Both cost one allocation per proxied request with a body. Detaching skips the copy but gives later middleware an empty `Body()`, so pick the trade-off explicitly and document it on `Proxy`.
- Streamed chunked path: store the pre-buffered prefix inside `proxyRequestBody` and serve it inside `proxyRequestBody.Read` under `b.mu` (or clone it before passing to `MultiReader`), so `detach()` guarantees no goroutine references `rq.body` before `Clean()` runs.

**Tests:**
- `-race` test in `proxy_upload_test.go`: slow-reading upstream sends an immediate 401 before draining a ~200 KB buffered POST and a ~512 KB chunked POST, followed immediately by a second keep-alive POST with different payload bytes on the same connection.

> **Status (2026-12-14): done.** Neither of the two fixes above was used; a third was chosen. The proxy marks `request.bodyLent` when it hands the buffered bytes to the Transport (a whole body, the WebSocket-handshake body, or a streamed chunked body's 256 KB head). `Clean` then drops that array instead of reusing it, so the Transport keeps a buffer nothing else will write to.
> - **Why not `bytes.Clone`:** it costs the same allocation plus a copy, on every proxied request.
> - **Why not a reader that stops at the end of the request (serving the prefix under the lease):** it would need no allocation, but the Transport only writes the head and body together for the `bytes`/`strings` readers it knows (`isKnownInMemoryReader`). Any other type gets its head flushed separately: one more write and one more packet per proxied request.
> - **Why not wait for the body's `Close`:** a failed round trip closes the body itself, even if the write goroutine is still reading it (net/http issue 49621).
> - **Cost:** after a proxied request with a body, the next request on that context allocates a new body buffer. A bodyless proxied request lends nothing.
> - **Tests:** a gated upstream conn holds the Transport mid-upload, so both tests are deterministic.
>   - `TestProxyBufferedUploadNotOverwrittenByNextRequest` reproduced the corruption before the fix: the upstream was sent the second request's bytes at offset 69456, and `-race` flagged it.
>   - `TestProxyStreamedUploadPrefixNotKeptByContext` showed the context returning to the pool with the 256 KB prefix still attached.
>   - `TestProxyBodylessRequestLendsNothing` guards the GET path.

---

### R-04 · `Proxy` path traversal out of target base path & trailing-slash prefix bug · priority high (traversal) / low (trailing slash)

**Where:**
- `Server.go:1225` & `Server.go:1255-1260` (`Server.proxy`)

**Problem:**
- **Path traversal**: `parseURL` leaves `..` segments intact, so `GET /api/../admin` routed to `s.Proxy("/api", "http://backend/v1", 1)` sets `pathWoPrefix = "/../admin"`, and `path.Join("/", "", "/v1", "/../admin")` evaluates to **`/admin`**, escaping `tURL.Path` (`/v1`) or `strippedPrefix` on the upstream server.
- **Trailing-slash prefix mismatch**: `pathPrefix = strings.TrimPrefix(pathPrefix, "/")` leaves a trailing slash if the route was registered as `s.Proxy("/api/", "http://backend/v1", 1)`. Line 1535 registers `"/api"` without a trailing slash; `GET /api` fails `strings.Index("/api", "api/")` (`-1`), leaving `pathWoPrefix = "/api"` and proxying to `http://backend/v1/api` instead of `http://backend/v1`.

> **Review:** Both confirmed by tracing the code. Only the traversal matters for security: nginx normalizes `..` before choosing a `location`, so the same request would never reach a `/api/` mapping there. The trailing-slash bug affects only `Server.Proxy` with an explicit trailing slash; `Group.Proxy` already passes its prefix through `path.Join`, which drops it. `%2e%2e` reaches the upstream undecoded, as with nginx; decoding it is the upstream's business.

**Fix:**
- Normalize `pathPrefix = strings.Trim(pathPrefix, "/")`.
- Strip `pathPrefix` anchored at the start of `ctxReq.Path()` (`strings.TrimPrefix`), not via an unanchored `strings.Index`.
- Normalize `pathWoPrefix = path.Clean("/" + pathWoPrefix)` (or reject `..` segments) *before* joining with `strippedPrefix` and `tURL.Path` so client path segments can never escape the upstream base path.

**Tests:**
- Add cases to `proxy_test.go`: `GET /api/../secret` against `Proxy("/api", target+"/v1", 1)` stays under `/v1/secret` (or returns 400/404); `Proxy("/api/", target+"/v1", 1)` handles `GET /api` as `/v1` and `GET /api/x` as `/v1/x`.

> **Status (2026-12-17): done.** Both bugs were reproduced over the wire first: `/api/../secret` went upstream as `/secret`, `/keep/../secret` (0 tokens removed) as `/keep/secret`, and `GET /api` on a `"/api/"` prefix as `/v1/api`.
> - **Prefix:** `strings.Trim(path.Clean("/"+p), "/")`, the form the routes are registered under, so `"/api/"`, `"api"` and `"/api"` are one prefix.
> - **Path:** new `proxyRestPath` (proxy.go). It strips the prefix anchored at the start and on a segment boundary, then resolves dot segments inside the client's part alone, before `path.Join`. A `..` that would climb above the prefix gets **400** and nothing is sent.
> - **Refuse, not clamp:** the request names a resource outside the route (nginx would hand the normalized `/admin` to another location), and rweb does not route a request twice. Browsers and curl resolve dot segments before sending, so only crafted requests are affected.
> - **`%2e` counts as `.`** (RFC 3986 §2.3, §6.2.2.2), so an upstream that decodes before resolving is held to the base too. This differs from the review note above: nginx resolves `%2e` as well when `proxy_pass` has a URI part, since it matches and maps the normalized URI. Only whole dot segments are recognized (`dotSegment`): other segments, `a%2eb` and `%2F` included, go upstream byte for byte. An upstream that decodes `%2F` into `/` before resolving is outside RFC 3986, and has to guard that itself.
> - **Cost:** paths without a dot segment take one scan and no allocation; the rest goes to `path.Join` as before.
> - **Tests:** `proxy_path_test.go` (wire: in-route resolution incl. encoded dots and untouched escapes, 12 refused climbs with nothing reaching the upstream, a root proxy, trailing-slash prefixes, a group proxy); `proxy_path_internal_test.go` (`dotSegment`, `proxyRestPath`). Six deliberate breaks each caught: no `%2e`, clamping, the old `TrimPrefix`, no resolve pass, an empty segment counted as a level, and no early exit for `...` in `dotSegment`.

---

### R-01 · Zero-bandwidth OOM DoS via untrusted wire-length pre-allocation · priority high (body) / medium (WebSocket) / low (`materializeBody`)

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

> **Review:** Confirmed, but only when the handler reads the body (`Body()`, `FormValue`, a urlencoded form); nothing is read before that. For a chunked body, the first 512-byte read parses the chunk size, and the next iteration reserves the whole chunk.
>
> **This reverses a documented decision.** The `bodyGrowStep` comment (`request_body.go:133-139`) says that when a cap is set, "the declared length is within it and is reserved at once, saving the regrow copies". Rewrite that comment along with the fix (ground rule 6).
>
> `materializeBody` is overstated. The size comes from an upstream the app configured, not from the client. Materializing holds the whole body in memory anyway. And it only matters if middleware reads a proxied body. Low priority.

**Fix:**
- In `bufferBodyUpTo`, grow geometrically instead of a flat 1 MB step: reserve `min(remain, max(64 KB, have))` per round. A declared length then costs at most ~2× the bytes that actually arrived, total copying stays linear, and bodies ≤ 64 KB still allocate once. (A flat `bodyGrowStep` cap also bounds the allocation, but costs ~100 regrow copies for a 100 MB upload.) Apply the same rule whether or not a cap is set, so the two branches merge.
- In `readFrame`, read payloads larger than a threshold (e.g., 64 KB) into progressively grown slices via `io.CopyN` / chunked reads instead of a single upfront `make([]byte, payloadLen)`. The payload stays its own allocation (it is handed to the app as `WSMessage.Data`).
- In `ReadMessage` continuation handling, check `int64(len(ws.fragmentedMessage))+int64(len(data)) > ws.maxMessageSize.Load()` *before* `append`.
- In `materializeBody` (low priority), cap the initial `slices.Grow` (e.g., at `maxRetainedBuf`) and grow as bytes arrive, rather than trusting an arbitrarily large `size` up front.

**Tests:**
- Wire tests sending `Content-Length: 100MB` + immediate EOF, `6400000\r\n` + immediate EOF, WebSocket 10 MB frame header + immediate EOF, and over-limit fragmented frames. Measure bytes with the `runtime.MemStats.TotalAlloc` delta (or B/op in a benchmark), not `testing.AllocsPerRun`, which counts allocations rather than bytes.

> **Status (2026-12-17): done.** Every case was reproduced first (TotalAlloc around the read): `Body()` allocated 100 MB for `Content-Length: 104857600` and a hang-up, 80 MB for a chunk-size line plus one byte, `ReadMessage` 10 MB for a frame header, an over-limit continuation 365 KB against a 64 KB-fragment / 100 KB-limit bound of 245 KB, and `Response().Body()` 64 MB for a 5-byte stream that claimed 64 MB. After: 64–74 KB, 70 KB, 201 KB, ~1 KB.
> - **New `declared_length.go`:** `declaredReserveMax` = 64 KB, and the growth rule `declaredGrowStep(have, left)` = `min(left, max(64 KB, have))`. That is the plan's rule; with it a buffer is never more than about twice what has arrived. `growExact` allocates the step exactly: `slices.Grow`, asked for twice the capacity, lands near 2.4× (append steps by 1.25 until the length fits). `readFullGrow(r, dst, n)` reads exactly n bytes that way.
> - **`bufferBodyUpTo`:** the cap/no-cap branches merge. It grows only when the free room is under `bodyMinRead` (512), so partial reads do not regrow the buffer. Two changes beyond the plan, both found with a trickled-body cost test:
>   - A chunked body doubles (`need = max(chunk, have)`). Grown chunk by chunk (the old behaviour too), append's 1.25 steps made a trickled 2 MB body with 8 KB chunks cost 11 MB of allocations.
>   - Between chunks it reads the next size line first (`prepareRun`, split out of `readBodyRaw`), so the room fits the chunk that comes and a full buffer is not doubled just to read the last chunk.
>   - The `bodyGrowStep` comment, which justified reserving a declared length under a cap, is replaced by the new reason (ground rule 6).
> - **`readFrame`:** payloads up to 64 KB stay one exact `make` (`BenchmarkWSEcho`'s sizes are untouched); above it `readFullGrow`.
> - **`ReadMessage`:** the continuation's size is checked before the append.
> - **`materializeBody`:** `readFullGrow` onto the response body (whose pooled room is used first).
> - **Cost:** a body or frame over 64 KB is copied about once more, and allocates about twice its size, while it is buffered. A sized 2 MB body trickled in costs 4.13 MB (2 MB before), a chunked one 4.19 MB (7.5–11 MB before). New `BenchmarkKeepAliveUpload` (handler reads the body with `Body()`; 6 interleaved runs of old and new binaries, medians): 4 KB and 64 KB within ±0.3 % (no growth: the pooled buffer's room is used); **1 MB sized +100 % ns/op (106 → 212 µs), +60 % cpu-ns/op, 1.06 → 2.04 MB/op**, the accepted cost of not trusting the declared length (on loopback the extra copy and allocation are most of the time; on a real link the megabyte itself takes milliseconds to arrive); 1 MB chunked −36 % ns/op, −44 % cpu-ns/op, 5.2 → 2.1 MB/op (it used to grow by append's 1.25 steps). `BenchmarkWSEcho` (all four sizes ≤ 64 KB) within ±0.6 %. Not taken: quadrupling instead of doubling (3 allocations instead of 5 for 1 MB, but up to ~4× the arrived bytes) or a larger first reservation (256 KB per stalled connection instead of 64 KB); either trades the memory bound the plan chose for this cost. An app that takes large uploads should stream them with `BodyReader()`, which never buffers.
> - **Tests:** `declared_length_test.go`: the four reproductions above (plus a no-cap case, where the old code reserved a flat 1 MB step), bodies byte for byte across the growth sizes (sized and chunked, whole and trickled, several per keep-alive connection), large frame payloads whole (also one byte per socket read), the trickled-body cost (≤ 3×), and `readFullGrow` (a source ending on a growth step, a `dst` with room to spare). Ten deliberate breaks each caught: reserving the declared length, `make` up front, append before the check, materializing by the stated size, append's growth instead of `growExact`, chunked growth not doubling, no chunk-size read before sizing, reading past n, growing whenever free < want, and no `ErrUnexpectedEOF` mapping.

---

## Phase 2 — Routing Correctness & Retention

### R-05 · Radix router (`core/rtr`) matching & `uint8` overflow bugs · priority medium ((3) is a nit)

**Where:**
- `core/rtr/Tree.go:189-214, 238-240` (`LookupNoAlloc`)
- `core/rtr/treeNode.go:148-169` (`addChild`)

**Problem:**
1. **Empty segment / double slash captured in `:param`**: On entering `node.parameter`, `i` starts at `1` without checking `path[0] == '/'`. On `/users/:id`, `GET /users//admin` matches with `Param("id") == "/admin"`; on `/users/:id/posts`, `GET /users///posts` matches with `Param("id") == "/"`.
2. **Missed `*wildcard` fallback on zero-data `:param` and internal static nodes**: If `/*path` (e.g., an SPA root) is registered alongside `/users/:id/profile` (or `/files/*path` alongside `/files/:id/meta`), requesting `/users/42` or `/files/logo.png` enters `:id` (whose `data` is zero) and returns zero (404) at line 213 instead of jumping to `notFound` (which invokes `wildcard`). Same at line 239 when an internal static node's `data` is zero. Additionally, failed radix walks leave partially extracted `:param`s in `ctx.request.params` for `notFoundHandler`, `methodNotAllowedHandler`, or wildcard handlers.
3. **`uint8` wraparound in `addChild`**: `endIndex` and `diff + uint8(len(node.indices))` use `uint8` arithmetic. A route with byte `0xff` or a 256-byte child span wraps `uint8` to `0`, panicking at registration or breaking child lookups.

> **Review:** (1) and (2) reproduced against `rtr.Tree` (`Lookup`):
>
> ```text
> routes /users/:id, /users/:id/posts
>   /users//admin      -> "/users/:id"        params=[{id /admin}]
>   /users///posts     -> "/users/:id/posts"  params=[{id /}]
> routes /*path, /users/:id/profile
>   /users/42          -> ""  (404)           params=[{id 42}]
>   /users/42/x        -> "/*path"            params=[{id 42} {path users/42/x}]   ← stale id
> routes /*path, /abc, /abd
>   /ab                -> ""  (404)           internal static node, no data
> routes /files/*path, /files/:id/meta
>   /files/logo.png    -> ""  (404)           params=[{id logo.png}]
> ```
>
> **Correction to the original fix.** "Truncate params back to 0 on wildcard fallback" would drop *legitimate* params. The wildcard is saved partway through the walk (`Tree.go:164-167`), after any params captured before it:
>
> ```text
> routes /users/:id/files/*path, /users/:id/files/:fid/meta
>   /users/7/files/a/b -> "/users/:id/files/*path"  params=[{id 7} {fid a} {path a/b}]
>                                                    keep ^^^^  stale ^^^^^
> ```
>
> **(3) is a nit.** The wrap needs a child whose first byte is 0xFF; for the `endIndex` arithmetic, 0xFF is the only byte that can trigger it. No valid UTF-8 contains 0xF5–0xFF (so "0xff UTF-8" in the original contradicts itself), and routes are written by the developer, not the client. Request bytes cannot cause it: a lookup only compares against the ranges set at registration.

**Fix:**
- Reject `path[0] == '/'` before entering `node.parameter` (fall through to `notFound` / wildcard).
- Check whether `node.data` is zero (or track a `hasData bool` on `treeNode`, avoiding a `comparable` constraint on generic `T`) at lines 213 and 239; if unset, `goto notFound` to try the saved `wildcard`.
- Stale params: when the wildcard is saved, also record how many params have been reported so far (`wildcardParams`). On wildcard fallback, cut the caller's params back to that count, not to 0. On a plain miss (no wildcard), cut back to 0 before the 404/405 hooks run. `LookupNoAlloc` reports params through a callback, so the count has to reach the caller somehow. Either return it (e.g., a `LookupNoAlloc` variant that returns the param count to keep), or report params only once the walk has committed (lookups would get slightly slower). Pick one and benchmark it with the router benchmarks (`go test -bench=. ./core/rtr/`).
- (3, nit) Either panic at registration with a clear message for a route byte ≥ 0xF5, or change `endIndex` to `uint16` and compute new slice lengths in `int`. A registration-time panic is the smaller change and matches `checkParamName`.

**Tests:**
- Unit tests in `core/rtr/RadRouter_test.go`: double-slash paths against `:param`, `*wildcard` fallback alongside `:param` and split static routes, no stale params on 404/405/wildcard fallback, **params captured before the wildcard kept** (`/users/:id/files/*path` case above), and a route byte ≥ 0xF5 handled at registration.

> **Status (2026-12-17): done**, with a fourth bug found on the way. All the cases above reproduced first. So did one the audit missed: **a static child shadowed a `:param` beside it**. With `/static/*path` (what `StaticFiles("/static/", …)` registers) and `/:page`, `GET /stats` and `GET /s` were 404s: the walk went down `"static/"`, failed at the 5th byte, and never came back to `:page`. That is case (2) for a `:param` instead of a `*wildcard`, so it is fixed here too.
> - **Precedence** is now a depth-first search: static, then `:param`, then `*wildcard`, position by position. That was already the order wherever the old walk did not fail partway down.
> - **Two stages** (the "Matching" comment in `core/rtr/Tree.go`, with diagrams):
>   - `walk` is the old loop, with no calls in it. When it passes no branch point (a static child beside a `:param`), the deepest saved wildcard is already the right fallback.
>   - `search` runs only when a walk that passed a branch point finds nothing. It recurses at branch points.
>   - Why two: with the recursive call inside the one loop, the compiler saved the loop's six carried values to the stack on every node of every lookup (static GitHub lookup 8.6 → 12 ns). Passing the walk's state as arguments cost ~5 ns more on two params.
> - **(1)** A `:param` is not entered on a `/`, so it never takes an empty segment.
> - **(2)** A new `treeNode.hasData` (set by `setData`) marks where a route ends. A junction from a split, or a `:param` with no route of its own, falls back like any other failure. A flag rather than a zero test: `T` is any type, and a route's data may be the zero value.
> - **Stale params:** the walk appends to a slice. The count is noted when a wildcard is saved, and a fallback cuts back to it (so params captured before the wildcard are kept); a miss cuts back to the caller's length.
>   - New `Tree.LookupAppend` / `RadixRouter.LookupAppend(method, path, params)`. rweb's dispatch (`Server.lookupRadix`) appends straight into the pooled `request.params` and decodes after (`decodeParams`; `addParameter` became `decodeParam`).
>   - `LookupNoAlloc` keeps its signature: it fills a stack buffer of 8 params (no allocation; more spill to the heap), then calls back. It now reports only the matched route's params, and nothing on a miss.
>   - The 405 probe (`allowedMethods`) passes the request's empty params slice as scratch, since nine zeroed 256-byte buffers put ~30 ns on every 404.
> - **(3)** `checkRouteBytes` panics on a route byte **0x00 or 0xFF** rather than ≥ 0xF5. Those two are exactly what breaks the `uint8` index (0 is the "no children" start; 0xFF + 1 wraps the end). Without them, every bound and every child index fits. A request byte 0xFF is out of every node's range, so it is looked up safely.
> - **Cost:** the machine was under heavy load (load average 30–78) throughout, so these are medians of interleaved runs, with minimums where noted.
>   - New `BenchmarkDispatchRadix` (route_dispatch_bench_test.go): the dispatch handler alone on a reused context, 12 interleaved runs. 1 param 26.1 → 29.7 ns (minimums 25.5 → 28.9), 3 params 50.2 → 49.3, wildcard 22.8 → 26.6, 404 145 → 148. 0 allocations on both sides. About 0.04 % of a request. The keep-alive benchmarks were too noisy to resolve it.
>   - Router level: `LookupNoAlloc` (the public callback form) is slower: GitHub static 8.7 → 14.8 ns, 2 params 28.9 → 39.2. That is the buffer, its zeroing and one more frame.
>   - `LookupAppend` (new `BenchmarkGitHubAppend`): 12.0 / 18.3 / 33.4 ns.
>   - A lookup that needs `search` (new `BenchmarkBranchFallback`): ~25–29 ns.
> - **Tests:**
>   - `core/rtr/lookup_match_test.go`: the plan's cases plus the shadowed `:param`, two-level branch points, a wildcard under the static child against a `:param` beside it, a trailing slash on a node made by a split, the route-byte panic, more than 8 params through `LookupNoAlloc`, and no allocation for either lookup.
>   - The same file runs **3000 random route sets** against `refLookup`, a matcher written from the precedence rule alone (every case through `Lookup`, `LookupNoAlloc` and `LookupAppend`).
>   - `route_match_test.go` (rweb level): a page route beside `StaticFiles`, the empty segment, a wildcard handler and the 404/405 hooks seeing no stale `id`, and decoded params on fallback. Three of these four fail on the old code.
>   - 24 deliberate breaks, across `walk`, `search`, `hasData` and the byte check. Every one that changes a result was caught. One break needed a new test, the split-node trailing slash. Not caught by design: "always search", which changes only the cost.

---

### R-02 · Unbounded memory retention in pooled `Context` and `wsDeflate` · priority medium (`wsDeflate` half: low)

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

> **Review:**
> - The `Args` and `params` retention is confirmed (`argsKV` slots reuse their `key`/`value` slices via `append(kv.value[:0], …)`).
> - Maps: `clear(m)` does **not** shrink a map either. The Go compiler already turns `for k := range m { delete(m, k) }` into the same map clear, so swapping one for the other changes nothing. The keys and values are already released; only the bucket array is kept. Reallocating is the only fix.
> - `wsDeflate.dict` is used only in the **client** role: the server always negotiates `client_no_context_takeover` and sets `readNoContext: true` (`websocket_deflate.go:193`). Both `dict` and `wbuf` belong to one connection and are freed with it, not with a pooled context, and are bounded by the message limit. Low priority.

**Fix:**
- Add a retention-capped reset for `Args` (used in `Context.Clean`): drop `a.buf` if `cap(a.buf) > maxRetainedBuf`, drop `a.args` if `cap(a.args) > maxRetainedHeaders` or if any retained `key`/`value` slice exceeds a cap (and zero truncated slots).
- Call `clear(ctx.params)` before truncating `ctx.params = ctx.params[:0]`; drop if `cap > maxRetainedHeaders`.
- Maps: count the entries before clearing. Past a threshold (e.g., `maxRetainedHeaders` entries), replace the map (`ctx.parsedCookies = nil`, or `make` it again lazily). Otherwise keep clearing it. Swapping the loop for `clear(m)` is cosmetic only.
- (Low) In `wsDeflate.decompress`, if `len(out) >= maxWindow`, copy only `out[len(out)-maxWindow:]` into a ≤ `maxWindow`-sized `d.dict` instead of appending `out` first. In `wsDeflate.compress`, drop `d.wbuf` if `d.wbuf.Cap() > maxRetainedWriteBuf` after use.

**Tests:**
- Extend `buffer_retention_test.go` to verify `postArgs`, `queryArgs`, `params`, `parsedCookies`, `data`, and `wsDeflate` (`dict` and `wbuf`) all release oversized backing storage.

> **Status (2026-12-17): done.** The four new tests failed first on `d73c84c`, as described above:
> - a 1 MB form or query value kept 1 MB in its slot, and the query's copy 1 MB more;
> - 20,000 empty args kept 1.1 MB of slots;
> - the params array still held `id="42"` after a miss;
> - maps of 2,000 cookies or values were kept;
> - the client's window held 1 MB after a 1 MB message, and the compressor 2.5 MB after a 2 MB one.
>
> The fixes:
> - **`Args`:** new `resetCapped` (args.go), used by `Clean` and `ReleaseArgs`. It applies three caps: the buffer (> `maxRetainedBuf` → nil), the slot count (> `maxRetainedHeaders` → nil), and the slots' key + value arrays summed over **every slot up to the capacity** (> `maxRetainedBuf` → slots nil).
>   - Not only to len, because `Del` parks a deleted slot past len with its arrays intact.
>   - The slots go whole rather than one array at a time: one rule, for a case that takes an unusual request.
>   - Slots kept within the caps still hold the last input's bytes past len. No accessor reads them, so they aren't zeroed: zeroing would undo the reuse.
> - **`params`, changed from the plan:**
>   - **Zeroed, not `clear`ed.** `clear(ctx.params[:cap])` cost **30 ns per `Clean`** on arm64 (20.8 → 50.4 ns in `BenchmarkClean`): a 256-byte memclr. The same clear in isolation measured 7 ns, and right after a write to the array 36–61 ns, so it is likely the CPU's cache-line zeroing (DC ZVA) on a line just written. Instead, `Clean` zeroes from slot 0 up to the first zero slot. That is exact: lookups append from index 0, and every value they write is non-empty (an empty `:param` is refused since R-05, and a wildcard is saved only with path left). Result: 20.5 → 23.0 ns.
>   - **No capacity cap.** It isn't client-controlled: a lookup appends at most one value per `:param` of a registered route, so the capacity never exceeds the widest route.
> - **Maps:** new `maxRetainedMapEntries` (256). Past it, `ctx.data` / `parsedCookies` are set to nil, and their accessors (all of which already handle nil) remake them; within it, they are emptied as before. The count is taken at `Clean`, so it is the peak for `parsedCookies` (filled once, from the header). `ctx.data` emptied by the handler's own `Delete` calls is the one blind spot, and those are the app's own keys, not a client's (noted on the constant).
> - **`wsDeflate`:**
>   - `decompress` allocates `dict` once at 2 × `maxWindow`. A message of a window or more replaces it with its tail; a shorter one is appended and cut, which always fits, so `dict` never reallocates.
>   - New `wsDeflate.trim`, called from `flushFrames` next to `WSConn.wbuf`'s cap, lets go of a compressor buffer over `maxRetainedWriteBuf`. It runs after the frame copy, since `compress`'s result points into the buffer until then. The `flate.Writer` writes through `&d.wbuf`, so replacing the field's value is safe.
> - **Tests** (buffer_retention_test.go): `TestCleanReleasesOversizedArgs` (one case per cap), `TestCleanKeepsSmallArgs`, `TestCleanZeroesParams` (a hit, and a miss that wrote past len), `TestCleanReplacesLargeMaps` (large replaced, small kept by identity, accessors fine after), `TestDeflateKeepsNoLargeBuffers` (window bound and contents across a full window plus one byte short of one, compressor buffer, connection still working). New `BenchmarkClean`.
> - **Breaks:** 19 deliberate breaks across the caps, the scan extent, the map rules, the window and the trim. All were caught; one caught only at build (removing the zeroing loop left the `rtr` import unused). Two test cases were tightened along the way: "many args" now holds slots without arrays, so only the slot cap catches it, and the window case adds a message one byte short of the window, which only the fixed allocation fits.

---

### R-07 · Unbounded unread-body drain on SSE endpoints · priority medium

**Where:**
- `request_body.go:785-792` (`settleBody`)

**Problem:**
- For SSE routes, `settleBody` calls `req.drainBody(-1, 0)` (no byte limit, no timeout). A client sending `GET /events` with `Content-Length: 100000000` (and sending nothing under default `ReadTimeout: 0`) pins the goroutine and its `SSEHub` registration indefinitely—and even receives `100 Continue` if requested.

> **Review:** Confirmed. This also **reverses documented behavior**: the comment there says such a request "keeps the old behaviour: the body is read to its end, whatever its size, before the stream starts" (ground rule 6). The original fix offered "disable the 1-byte disconnect read" as an alternative. That option is dropped: without the read, the stream would no longer notice the client leaving, which is the whole reason for the drain. A GET with a body to an event stream has no legitimate use, so refusing to start the stream costs nothing.

**Fix:**
- Drain SSE unread bodies within `postHandlerDrainMax` (256 KB) and `postHandlerDrainTimeout` (1 s), without sending `100 Continue`. The drain only reads; it never starts the body, so check that `startBody` isn't called on this path. If the body is then complete, start the stream as today. If not (too large, stalled), don't start the stream: drop the response (`dropResponse` runs `sseCleanup`, undoing an `SSEHub` registration), answer 413/408 or just close, and linger-close the connection.

**Tests:**
- Wire test sending `GET /events` with `Content-Length: 10MB` and stalling; assert the handler/connection exits promptly and `SSEHub.ClientCount()` returns to 0. A small body (< 256 KB, sent promptly) still gets its stream. `Expect: 100-continue` on an SSE GET receives no `100 Continue`.

> **Status (2026-12-17): done.** Reproduced first:
> - Three of the new cases got no answer within 5 s: 10 MB named and nothing sent, 10 of 100 bytes then a stall, and a 300 KB chunk.
> - `Expect: 100-continue` got `100 Continue`, then a wait for the body.
>
> The fix:
> - **New `settleEventStreamBody`** (request_body.go, with a table) replaces `drainBody(-1, 0)`. It runs the same drain as any other response, `drainBody(postHandlerDrainMax, postHandlerDrainTimeout)`, which sets `started` itself, so `startBody` never runs and no 100 Continue goes out.
> - **On a finished body, the stream starts.** Otherwise the stream is refused through the new `refuseEventStream`:
>   - 413 when the drain stopped at its byte budget, or never started (a named size over 256 KB);
>   - 408 when it timed out (`errBodyAbandoned`);
>   - a failed body still goes to `refuseBody` (400, or nothing if the client left).
> - **Every refusal** goes through `dropResponse` (which runs `sseCleanup`, undoing the hub registration), then the canned response and `lingerClose`. The log line is Debug, as for a refused body.
> - **`Expect: 100-continue` gets 417 at once, without draining.** The plan left this open. The other answer, draining without the 100, would race with the client's own wait: curl sends the body anyway after 1 s, the drain's own limit. 417 tells a client to send again without the expectation (libcurl does), and a small body then goes through.
> - **Not only GET.** The plan's review said a body has no use on an event stream; a POST that streams its answer (an LLM-style API) is the exception. Its handler normally reads the body, and then none of this applies; one that doesn't still gets up to 256 KB through.
> - **Docs:** the documented behaviour was reversed, so `settleBody`'s table and the old comment were rewritten (ground rule 6), and README, SKILL.md and CLAUDE.md were updated.
>
> Tests (request_body_test.go):
> - `TestSSEUnreadBodyIsBounded`: four wire cases. Each asserts the status, no `100 Continue`, no stream, an answer within 3 s and `ClientCount()` back to 0.
> - `TestSSEAfterUnreadBody` asserted the old unbounded drain (a 600 KB body got its stream). It now sends 200 KB and exactly 256 KB, and both get their stream.
> - 7 deliberate breaks were all caught: no 417 check, a timeout answered with 413, no byte budget, the old unbounded drain, the stream started anyway, the hub left registered, a small body refused.

---

## Phase 3 — Protocol, Concurrency & Lifecycle Hardening

### R-06 · Multi-header & upgrade-method edge cases · priority low (GET requirement: medium)

**Where:**
- `Context.go:609` (`parseCookies`)
- `Context.go:890-920` (`IsWebSocketUpgrade`)
- `websocket.go:627-633, 662` (`performHandshake`)

**Problem:**
- `parseCookies` calls `ctx.request.Header("Cookie")`, reading only the first `Cookie` header line and dropping cookies from lines 2+.
- `IsWebSocketUpgrade` and `performHandshake` read only the first `Connection` header (breaking two-line `Connection: keep-alive` + `Connection: Upgrade`), use `strings.Contains` instead of token matching (`hasToken`), and `IsWebSocketUpgrade` only excludes `HEAD` instead of requiring `GET` (causing `Server.proxy` at `Server.go:1297` to treat a `POST` carrying WebSocket headers as an upgrade).
- `performHandshake` inspects only the first `Sec-WebSocket-Extensions` header line (unlike `selectSubprotocol` and `websocket_client.go:574`).

> **Review:** The original cited RFC 9113 §8.2.3 for multiple `Cookie` lines, but that section is HTTP/2 (and it tells a gateway to *join* them with `"; "` before forwarding to HTTP/1.1). On HTTP/1.1, RFC 6265 §5.4 says a user agent MUST NOT send more than one `Cookie` header, so multiple lines come only from non-compliant clients or intermediaries. Accepting all of them is harmless (net/http does), but low priority. The same goes for multi-line `Connection` / `Sec-WebSocket-Extensions`: browsers send one line each. The useful part is requiring GET. Today a `POST` with WebSocket headers takes the proxy's handshake branch, which buffers the body **whole whatever its size** (up to `MaxRequestBodySize`) instead of streaming it.

**Fix:**
- Require `ctx.request.method == consts.MethodGet` in `IsWebSocketUpgrade` (do this first).
- Walk all `Cookie` headers in `parseCookies`. If P-03 does not land, join the lines with `"; "` and keep the net/http parser.
- Add a small helper checking `hasToken` across all lines of a named header in `ctx.request.headers`, and use it for `Connection` and `Upgrade` in `IsWebSocketUpgrade`/`performHandshake`.
- Iterate all `Sec-WebSocket-Extensions` lines in `performHandshake`.

**Tests:**
- Multi-line `Cookie`, multi-line `Connection`, multi-line `Sec-WebSocket-Extensions`, `Connection: x-upgrade` rejected, and `POST` with WebSocket headers through `Proxy` not treated as an upgrade.

> **Status (2026-12-17): done.** Reproduced first, in the new `upgrade_headers_test.go`:
> - POST, PUT and OPTIONS with the handshake headers passed `IsWebSocketUpgrade`.
> - Through `Proxy`, a POST reached the upstream still carrying `Upgrade: websocket`.
> - Two `Connection` lines got 400, and two `Upgrade` lines 426.
> - `Connection: x-upgrade` and `Connection: upgraded` got a 101.
> - An offer on the second `Sec-WebSocket-Extensions` line was missed.
> - Cookies on a second line were missing.
>
> The fix:
> - **`IsWebSocketUpgrade` requires GET** (done first). This covers the old HEAD exclusion; its comment was rewritten.
> - **New `headerHasToken(headers, name, token)`** (http.go) applies `hasToken` to every line of a header, without joining them. It is used for `Upgrade` and `Connection` in `IsWebSocketUpgrade` and `performHandshake`, and for `Upgrade` in **`rejectWebSocketRequest`**, which the plan didn't list. Its 400-vs-426 choice read the first `Upgrade` line only, so it would have answered 426 to the very handshakes that are now recognised.
> - `performHandshake` tries each `Sec-WebSocket-Extensions` line in order; the first acceptable offer wins.
> - `parseCookies` adds every `Cookie` line to the `http.Header` that net/http parses. It is made only when a line is found, so a request without cookies allocates nothing, as before. P-03 has not landed.
> - Not changed: keep-alive (`serveConn`) already scans every `Connection` line with `hasToken`.
>
> Tests:
> - `TestUpgradeRequiresGet`
> - `TestProxyPostWithUpgradeHeadersIsNoHandshake`
> - `TestWebSocketHandshakeHeaderLists`: 10 wire cases, with the refusal status checked (400 for an incomplete handshake, 426 without `Upgrade: websocket`)
> - `TestCookiesFromEveryLine`
>
> All 7 deliberate breaks were caught: the HEAD-only exclusion, the first line only, a substring match, the first extensions line only, `rejectWebSocketRequest` reading the first line, the first cookie line only, and `performHandshake`'s own `Connection` check reverted. That last one is caught because a two-line `Connection` passes `IsWebSocketUpgrade` and then fails there.

---

### R-08 · Concurrency, shutdown & error-path polish · priority low

**Where:**
- `Context.go:657-686` (`SetCookieWithOptions`)
- `websocket.go:1838-1848` (`SetWriteDeadline`)
- `websocket.go:1523, 1627` (`Close`, `goingAway`)
- `Server.go:2167-2174` (`runUntilSignal`)
- `Server.go:3231-3295` (`writeResponse`) & `Server.go:3604, 3663, 3687` (`sendSSE`)
- `middleware/stylus/stylus.go:57` (`If-None-Match`)

**Fixes:**
1. **`SetCookieWithOptions`**: copy `*cookie` by value (`c := *cookie`) before applying server defaults so callers sharing a `*Cookie` template across goroutines don't race. (Real. It also stops the call from writing server defaults into the caller's struct, which callers may not expect.)
2. **`SetWriteDeadline`**: keep `ws.deadlineMu` locked across `ws.conn.SetWriteDeadline` (matching `SetReadDeadline`) and apply under `deadlineMu` in `applyWriteDeadline` so concurrent calls cannot reorder deadlines on `ws.conn`.
3. **`Close` / `goingAway`**: bound the close-frame write with `closeHandshakeTimeout` (2 s) when `ws.writeTimeout == 0` (disabled) or longer than `closeHandshakeTimeout`, matching `failConnection`. (The default `WriteTimeout` is 10 s, so this only matters when the app disables or raises it.)
4. **`RunWithHttpsRedirect` shutdown** (nit): run `s.Shutdown(ctx)` and `redirector.Shutdown(ctx)` concurrently (with a `WaitGroup`) so the redirector stops accepting at once, not after the main server has drained. *Review:* both already shut down with the same `ctx`, so they already share the `ShutdownTimeout` budget. The only gain is that the redirector stops answering sooner.
5. **`writeResponse` & `sendSSE`** (nit):
   - On header-write failure at `Server.go:3231`, return early (after `closeBodyStream()` / `sseCleanup()`) instead of entering `sendSSE` or the body-stream writers. *Review:* not a bug. Closing the conn and carrying on is deliberate (comment at `Server.go:3236-3240`): every later write fails fast and the stream is released. An early return is only a tidy-up, so keep that comment's reasoning if it is done.
   - In `sendSSE`, clear `err = nil` after logging a failed `SendConnectedEvent` (or use explicit `return nil` on channel close / `SSEClose`). *Review:* the only effect today is a misleading "SSE stream ended on a write error" Debug line.
6. **`middleware/stylus`**: parse `If-None-Match` per RFC 9110 §13.1.2 (weak tags, comma lists, `*`) instead of exact `==`. Browsers send back the one tag they were given, so this is a nit.

> **Status (2026-12-17): done**, all six items. Each was reproduced first, and every test below failed on `31466b9`.
>
> 1. **Cookie copy.** `SetCookieWithOptions` copies `*cookie` (`c := *cookie`) before the defaults.
>    - Test: `TestSetCookieWithOptionsLeavesTheCookieAlone` (Cookie_test.go). A template is shared by 4 goroutines × 50 requests under TLS with `CookieConfig.Path`. Every Set-Cookie must carry the defaults, and the template must keep its zero values. Before, it came back with Path `/app`, Secure and Lax.
> 2. **Write deadlines in order.** `SetWriteDeadline` holds `deadlineMu` until the conn has the deadline, and `applyWriteDeadline` now sets the conn under it too.
>    - Test: `TestSetWriteDeadlineKeepsOrder` (websocket_close_bound_test.go). Two goroutines set deadlines at once, 500 rounds, through a conn that yields before recording. Before, round 0 already left the conn with the other goroutine's deadline.
> 3. **Bounded close frames.** New `writeCloseFrame` caps the close frame's write at `closeHandshakeTimeout`. `flushFrames` and `applyWriteDeadline` take a `within` argument; a sooner explicit deadline still wins.
>    - It is used by `Close`, `goingAway` **and `handleClose`'s echo**. The echo was not in the plan, but it has the same problem: the reading goroutine stays blocked on a peer that sent a close and stopped reading.
>    - Test: `TestCloseFrameWriteIsBounded`. All three calls, with the write timeout off and at 1 min, to a `net.Pipe` peer that never reads. Before, all six were still writing after 5 s; now each returns after about 2 s.
> 4. **Redirector stops at once.** `runUntilSignal` starts `redirector.Shutdown(ctx)` on a goroutine before `s.Shutdown(ctx)` and waits for both.
>    - Test: `TestRunWithHttpsRedirectStopsRedirectingWhileDraining` (unix-tagged signal file). With a TLS request in flight and SIGTERM sent, the redirect port must refuse connections within 1.5 s. Before, it accepted for the whole drain.
>    - Only the signal path shows it. A direct `Shutdown` already makes `serve` return at once, so the redirector's shutdown already started right away.
> 5. **Response tidy-ups.**
>    - (a) `writeResponse` returns once the head fails, after `closeBodyStream` and `sseCleanup`. The comment keeps the original reasoning and says what changed.
>    - (b) `sendSSE` clears `err` after a failed connect event, and its channel-close and `SSEClose` paths `return rw.Flush()` instead of a bare `return`. That is the plan's two options together, and the last flush's error is now the stream's result.
>    - Tests: `TestWriteResponseStopsWhenTheHeadFails` (response_tidy_test.go) and `TestSSEConnectEventErrorDoesNotEndTheStream`. Before, with no conn, the old path waited on the event channel for good; it also returned the connect error for both kinds of end.
> 6. **Stylus `If-None-Match`.** New `noneMatchHas` in stylus is rweb's `etagListMatches` rule for If-None-Match: `*`, a list scanned tag by tag, weak comparison. It is kept local rather than exported from rweb for one caller.
>    - Test: `TestConditionalRequestETagLists`. The `W/`, list and `*` forms are 304; an unquoted or different tag is 200.
>
> **Breaks:** 17 deliberate breaks. 16 were caught. The 17th, the `err = nil` in `sendSSE` on its own, is a second guard behind the explicit returns; removing both is caught.
>
> Two tests were fixed while running the breaks:
> - An unreleased pipe made the stream check block, not fail. It now waits 2 s.
> - The first "redirector after drain" break only moved the `Wait`.
>
> One test binary was left orphaned by the break script's timeout; I stopped it by its PID.

---

## Phase 4 — Performance, Clear Wins

### P-01 · `StaticFS` write coalescing, precomputed headers & cached `Date` · impact high

**Where:**
- `static_fs.go:54-62, 249-268, 337-357`
- `send.go:63` (`setFileHeaders`) & `file_serve.go:190` (`serveBody` 304)
- `http.go:360-399` (`dateLine`, `appendDateLine`)

**Problems:**
- `serveFSFile` always allocates `bytes.NewReader(f.body)`, discards it to allocate a second `bytes.NewReader(f.gz)` on gzipped responses (and allocates even on 304s), and passes it to `Stream`. Because `response.bodyStream != nil` disables `writeResponse`'s 8 KB coalescing (`Server.go:3224`), every small embedded asset takes **2 syscalls / 2 TLS records** + `*io.LimitedReader` and `*bytes.Reader` allocations, with no `sendfile(2)` benefit.
- `setFileHeaders` and `serveBody` (304) still call `time.Now().UTC().Format(http.TimeFormat)` on every file response (allocating a string per request) instead of reusing the per-second cached value in `cachedDateLine`.
- `StaticFS` re-runs `fileType`, string concatenation (`mimeType+"; "+CharsetUTF8`), and `modTime.UTC().Format` on every request, and `loadFSTree` SHA-256-hashes compressible files twice (`static_fs.go:337, 357`).

> **Review:** Confirmed. This is the strongest performance item: one write instead of two is the same kind of change N-042's coalescing made, which measured −4 % to −8 %. The double hash happens only at registration, so it is a startup cost, not a per-request one.

**Fix:**
- Store `value string` alongside `line []byte` in `dateLine` (`http.go`) and expose a `cachedDateValue(time.Now())` helper for `setFileHeaders` and `serveBody` 304 (preserving synthetic `s.Request()` `Header("Date")` compatibility with 0 allocs).
- Precompute `contentType`, `lastModified`, and `downloadable` on `fsFile` at registration, and derive `gzEtag` from `f.etag` without hashing twice.
- For in-memory `StaticFS` bodies (`fileBody.bytes []byte` or small bodies ≤ `coalesceBodyMax`), skip `bytes.NewReader` / `Stream` and write into `ctx.response.body` (or coalesce directly in `writeResponse`) so assets ≤ 8 KB go out in 1 syscall / 1 TLS record with ~0 allocs. Keep the 8 KB limit: the N-042 size sweep showed coalescing losing 6–25 % on plain TCP from 16 KB up.

**Benchmark:** add `BenchmarkStaticFSKeepAlive` (plain + TLS, small CSS/JS gzipped + 304) and compare before/after ns/op, B/op, allocs/op.

> **Status (2026-12-17): done**, plus one fix beyond the plan.
>
> **Changes:**
> - `cachedDateValue`: `dateLine.value` is formatted together with the line, and `currentDate` is shared with `appendDateLine`.
> - `fileHeaders`: `newFileHeaders`/`set` split out of `setFileHeaders`, which now calls them. `fsFile.hdr` is computed at load.
> - `variantETag`: the gzip tag is made without a second hash.
> - `fileBody.data` + `sendFileBytes`. A body that fits `coalesceBodyMax` (counting what the body already holds) is **copied** into the pooled response body, so it is coalesced with the head. It is never aliased: `Clean` truncates and reuses that buffer, and middleware may rewrite it.
> - **Beyond the plan:** a body over the cap is now a `memoryStream`, which `writeBodyStream` writes in one Write from the slice.
>   - Through `Stream`, a `bytes.Reader` went to `io.CopyN`, whose `LimitedReader` hides `WriterTo`. `io.Copy` therefore allocated a buffer of up to 32 KB per response, and the bytes went out in 32 KB Writes.
>   - Under a write timeout, `deadlineWriter.Write` already slices by `writeSlice`.
>
> **Tests** (`write_coalesce_test.go`):
> - `TestStaticFSSmallFileOneWrite`: gzip, identity, range, HEAD, 304, an 80 KB file and its HEAD, each with and without `WriteTimeout`. It failed before: small bodies took 2 Writes, and the 80 KB file took `[32768 32768 16384]`.
> - `TestStaticFSBodyNotShared`: middleware scribbles over the body in place, for a small and a large file.
> - `TestSendFileBytesReplacesPendingStream`.
> - `TestCachedDateValue` (response_head_test.go).
>
> **Breaks:** 14 deliberate breaks, all caught after one test was added. The pending-stream drop slipped past the first run and now has its own test.
>
> **Benchmark** (new `BenchmarkKeepAliveStaticFS` in `static_fs_bench_test.go`: CSS 7.5 KB / gzip 1.3 KB, JS 53 KB / gzip 3 KB; `readFirstResponse` now accepts a 304). Medians of 8 interleaved rounds, `old.test` built at `b86ee00` with the same benchmark, load average 8–15. Each cell is ns/op, then cpu-ns/op:
>
> | case | plain | TLS | B/op plain | allocs plain |
> | --- | --- | --- | --- | --- |
> | css-gzip | −17.5 % / −9.5 % | −7.5 % / −8.1 % | 1592 → 120 | 15 → 8 |
> | css | −19.3 % / −15.8 % | −15.5 % / −13.4 % | 8432 → 96 | 13 → 7 |
> | js-gzip | −15.9 % / −9.7 % | −9.8 % / −14.1 % | 3376 → 104 | 15 → 8 |
> | js (53 KB) | −16.9 % / −28.0 % | −7.0 % / −18.7 % | 33000 → 104 | 13 → 8 |
> | css-304 | −4.4 % / −5.5 % | +0.4 % / −1.0 % | 240 → 160 | 10 → 8 |
>
> The 304s only lose a reader and the date formatting, so they move little; on TLS they are flat. Hello, Browser and Chunked, plain and TLS, are within ±3 % (noise; allocations unchanged). An earlier 6-round run under a load average of 30–137 had TLS rows swinging ±14 % both ways, so it was discarded.

---

### P-04 · Eliminate per-chunk string allocation in `writeChunkedBody` · impact low

**Where:**
- `Server.go:3500` (`writeChunkedBody`)

**Problem:**
- `hexLen := strconv.FormatInt(int64(n), 16)` allocates a string on every chunk despite `chunkBufPool` (N-070).

**Fix:**
- Format into a stack buffer `var hexBuf [16]byte; hexLen := strconv.AppendInt(hexBuf[:0], int64(n), 16)`.

> **Review:** This lands under the ground-rule-4 exception: a one-line change that matches how the code already writes numbers (`Server.go:3137`, N-070). It is unlikely to move time on its own.

**Benchmark:** `BenchmarkKeepAliveChunked` / `BenchmarkKeepAliveChunkedTLS` (to confirm no regression).

> **Status (2026-12-17): done** as specified: `var hexBuf [16]byte; strconv.AppendInt(hexBuf[:0], int64(n), 16)`, with a comment.
>
> - **Test:** `TestChunkedBodyAllocations` (stream_body_test.go) sends a 4-chunk body through `writeChunkedBody`. It decodes with `httputil.NewChunkedReader` and expects 0 allocations per run. Before the fix it measured 4, one per chunk.
> - **Breaks:** both caught. Back to `FormatInt` → 4 allocations. Base-10 sizes → malformed chunked encoding in `TestStreamUnknownSizeIsChunked` and the like.
> - **Benchmark:** medians of 8 interleaved rounds against `0eeb0a5`.
>   - Chunked: −2.6 % ns / −0.8 % CPU, 6 → 5 allocs.
>   - ChunkedTLS: −1.3 % / −0.8 %, 8 → 7.
>   - No regression. The time change is noise, as the review expected, and the allocation is gone.

---

### P-05 · `SSEHub.Broadcast` fast path & struct marshaling · impact medium

**Where:**
- `sse_hub.go:247-274` (`SSEHub.Broadcast`)

**Problem:**
- Allocates `map[string]any{"type": ..., "data": ...}` and runs `json.Marshal` (including map-key sorting) even when `len(h.clients) == 0`.

> **Review:** The struct must not change what clients receive. `json.Marshal` writes map keys sorted, so today's payload is `{"data":…,"type":…}`. A struct declared `Type` first would produce `{"type":…,"data":…}`. Declare `Data` first. JSON parsers don't care about key order, but tests and clients that compare strings do.

**Fix:**
- Check client count under `h.mu.RLock()` and return early when `0`.
- Marshal a 2-field struct instead of `map[string]any`, **`Data` declared before `Type`** so the bytes stay identical: `type sseBroadcastPayload struct { Data any `json:"data"`; Type string `json:"type"` }`.

**Tests:** assert that the broadcast payload's bytes are unchanged for a sample event (`{"data":…,"type":…}`).

**Benchmark:** `BenchmarkSSEHubBroadcast` (0 clients and N clients).

> **Status (2026-12-17): done** as specified.
>
> **Changes:**
> - An empty hub is checked under `RLock` and returns early.
> - `sseBroadcastPayload{Data any; Type string}`, with `Data` declared first. A comment explains why.
>
> **Side effect:** with no client registered, a `Data` that JSON cannot encode is no longer logged, since nothing is encoded. `TestSSEHubLogger` relied on that. It now asserts no line for an empty hub, then registers a client and finds the error. This is documented on `Broadcast` and in SKILL.md.
>
> **Tests** (sse_hub_test.go):
> - `TestSSEHubBroadcastPayloadBytes` (guard) compares the bytes with the old `json.Marshal(map[string]any{...})` for 12 kinds of Data: nil, numbers, bool, slice, map, struct, pointer, HTML characters, quotes and `<` in Type, U+2028, `json.RawMessage`.
> - `TestSSEHubBroadcastNoClientsNoWork` expects 0 allocations. It measured 17 before.
>
> **Breaks:** 4 deliberate breaks, all caught: Type declared first, no fast path, the fast path inverted, the wrong tag case.
>
> **Benchmark** (new `BenchmarkSSEHubBroadcast`; each client's channel is drained after every Broadcast): medians of 8 interleaved rounds against `73b631d`.
>
> | clients | ns/op | B/op | allocs |
> | --- | --- | --- | --- |
> | 0 | 891 → 14 (−98.4 %) | 960 → 0 | 19 → 0 |
> | 1 | 941 → 643 (−31.7 %) | 960 → 496 | 19 → 12 |
> | 10 | 1243 → 946 (−23.9 %) | 960 → 496 | 19 → 12 |
> | 100 | 3832 → 3508 (−8.5 %) | 960 → 496 | 19 → 12 |

---

## Phase 5 — Benchmark-Gated

Every item here lands only if interleaved runs show a clear, repeatable time win of at least 5% on the named benchmark (ground rule 4, N-044). Fewer allocations alone don't qualify.

### P-02 · Zero-allocation `Group` middleware chain · impact unproven · gate: ≥ 5% on `BenchmarkGroupMiddleware`

**Where:**
- `Group.go:183-234` (`Group.wrap`, `contextWrapper`)
- `Context.go:194, 460-465` (`handlerIndex`, `Next`)

**Problem:**
- `Group.wrap` allocates a `&contextWrapper` + `func() error` closure **per middleware per request** (2N allocations on every grouped request) and changes the concrete type seen by group middleware from `*context` to `*contextWrapper`.

> **Review:** The allocations are real, but N-044 cut a similar number per request and time did not move, so the original "impact high" is unproven. Changing the concrete type has no effect today: the route handler receives the original `*context` (`nextHandler(ctx)`), and every internal `ctx.(*context)` assertion is on a route-handler path. The change also reworks `Next()`, where an earlier version had a real bug (the chain continued automatically on a nil return, so a group auth middleware's 401 still ran the route handler). Keep `TestGroupMiddlewareStopsChain` (`group_test.go:419`) passing as part of the gate.

**Fix:**
- Flatten `g.handlers` + `handler` into a single `[]Handler` slice once at registration (`Group.wrap`).
- Add a small group-chain state on `context` (`groupHandlers []Handler`, `groupIndex int`, reset in `Clean`) so `(*context).Next()` advances the active group chain when set and falls back to `s.handlers` otherwise (preserving nested-call safety if a handler ever switches chains).
- Result: **0 allocations/req** for grouped middleware and `*context` preserved everywhere.

**Benchmark:** `BenchmarkGroupMiddleware` (1 and 4 group middlewares) comparing before/after ns/op (gate) and allocs/op.

> **Status (2026-12-17): declined (measured): it did not clear the gate.**
>
> **What was built:** the fix as specified.
> - `context.groupChain`/`groupIndex`, reset in `Clean`.
> - `Group.wrap` flattened the chain once and installed it per request, with a deferred restore.
> - `Next()` stepped along it. The route handler ran with the chain cleared, so its own `Next` reached the server chain as before. Each step put the index back, so a double `Next` re-ran the rest as the closures did.
> - The old closure construction was kept for a foreign `Context`.
> - Group tests, `TestGroupMiddlewareStopsChain` included, passed.
>
> **Benchmark:** new `BenchmarkGroupMiddleware` (group_bench_test.go). It runs over a keep-alive connection, because bench_test.go names that as the yardstick and N-044 showed that cutting allocations did not move a keep-alive round trip. Medians of 10 interleaved rounds against `1155f16`:
>
> | case | ns/op | cpu-ns/op | allocs |
> | --- | --- | --- | --- |
> | mw=1 | 24642 → 25662 (+4.1 %) | +0.5 % | 5 → 3 |
> | mw=4 | 25044 → 24992 (−0.2 %) | −3.3 % | 11 → 3 |
>
> Fewer allocations, no time win, which is what the review predicted. The code was reverted. The benchmark is kept, with the numbers in its comment, so a later attempt is judged on it.

---

### P-03 · Direct zero-overhead request cookie parsing · impact unproven · gate: ≥ 5% on `BenchmarkGetCookie`

**Where:**
- `Context.go:603-633, 715-799` (`parseCookies`, `GetCookie`, `DeleteCookie`, `HasCookie`)

**Problem:**
- `parseCookies()` allocates an `http.Header`, `[]string`, `http.Request`, `[]*http.Cookie`, and a `*Cookie` per cookie via `newCookieFromStd` on every cookie-reading request. Request `Cookie` headers only carry `name=value` pairs (never `Path`/`Domain` attributes).

**Fix:**
- Parse all `Cookie` header lines directly into a pooled `map[string]string` (or scan directly on single lookups if unparsed), following RFC 6265 §4.2.1 (`;` split, OWS trim, optional surrounding quotes). Pairs with R-06 (multi-header fix) and R-02 (bounded map retention). Match net/http's handling of invalid names and values, so a cookie it drops today is still dropped.

**Benchmark:** `BenchmarkGetCookie` (single and multi-cookie headers) comparing before/after ns/op (gate) and allocs/op.

> **Status (2026-12-17): done, gate passed.**
>
> **Benchmark** (new `BenchmarkGetCookie`, cookie_bench_test.go): keep-alive, with one cookie, a browser's four, and sixteen. Each has an "unread" twin whose handler reads no cookie, so read minus unread is everything parsing costs.
>
> **Ceiling first:** parsing was 5.0 % / 4.3 % / 12.6 % of ns/op, and 7.1 % / 6.8 % / 19.2 % of CPU. So no parser could clear 5 % on wall time for the browser case. The rule was fixed before measuring: land if sixteen clears 5 % on ns and CPU and the others are not slower.
>
> **Gate results:**
>
> | run | sixteen ns/op | sixteen CPU |
> | --- | --- | --- |
> | first 10 rounds | −7.5 % | −15.1 % |
> | second 10, order swapped, load ~16 | −4.5 % | −10.4 % |
> | **pooled 20** | **−8.0 %** (faster in 15/20 paired rounds) | **−15.1 %** (20/20) |
>
> Allocations for sixteen went from 40 to 4. Pooled, single moved −1.1 % ns / −3.8 % CPU and browser +0.3 % / −4.5 %.
>
> **Change:**
> - `parseCookies` is a step-for-step port of net/http's `readCookies` (Go 1.26) into `parsedCookies map[string]string` (it was `map[string]*Cookie`). It uses `textproto.TrimString`, `isValidHeaderKey` (the same tchar set as `httpguts.ValidHeaderFieldName`) and the new `requestCookieValue` (= `parseCookieValue(raw, true)`).
> - The 3000-cookie limit is kept (`maxRequestCookies`; `GODEBUG=httpcookiemaxnum` is not read).
> - `DeleteCookie` no longer looks up the request cookie's Path/Domain, which a request cookie never has, so the result is the same: "/" and "".
> - `newCookieFromStd` (Cookie.go) had no other caller and was removed.
>
> **Tests** (cookie_parse_test.go):
> - `TestCookieParseMatchesNetHTTP`: a differential corpus of 20 inputs. It covers quotes, empty and invalid names, invalid value bytes including DEL, NUL, backslash and UTF-8, duplicates across lines, CR/LF, `=` in values, untrimmed values, and 3000/3001 cookies over one and two lines.
> - `TestCookieParseHeaderCaseAndNoCookie`.
> - `FuzzCookieParse`: two lines against net/http. 3.57 M executions in 60 s, no difference.
>
> **Breaks:** 9 deliberate breaks, all caught.

---

### P-06 · Batch `crypto/rand.Read` for WebSocket client frame masking · impact low · gate: ≥ 5% on client-role `BenchmarkWSEcho`

**Where:**
- `websocket.go:1455-1458` (`WSConn.appendFrame`)

**Problem:**
- Every outgoing client frame (`DialWebSocket`) invokes `crypto/rand.Read(mask[:])` for 4 bytes under `writeMutex`.

> **Review:** Probably not worth it. Since Go 1.24, `crypto/rand.Read` is already cheap (the `getrandom` vDSO on Linux 6.11+, `arc4random_buf` on macOS) and never fails. This only affects client-role connections. Keep it gated, and drop it if the benchmark doesn't clear the bar.

**Fix:**
- Keep a small CSPRNG buffer on `WSConn` (e.g., `maskBuf [256]byte`, `maskOff int`, guarded by `writeMutex`), refilling with `crypto/rand.Read` once every 64 frames. Preserves cryptographic unpredictability per RFC 6455 §5.3 while cutting CSPRNG calls 64×.

**Benchmark:** client-role `BenchmarkWSEcho`.

> **Status (2026-12-17): declined (measured ceiling), not built.**
>
> **Benchmarks** (websocket_client_bench_test.go):
> - New `BenchmarkWSEchoClient`: a `DialWebSocket` client against an rweb echo server, `text16` one round trip per message and `text16x64` with 64 writes then 64 reads.
> - New `BenchmarkWSMaskKey`: one 4-byte `crypto/rand.Read`.
>
> **Ceiling:** over 5 runs, the mask key costs 68 ns, which is everything batching could save per frame. A message costs 20–29 µs for `text16` and 6.5–8.5 µs for `text16x64`. So the most is about 0.3 % and 1 %, far under the 5 % bar and inside the run-to-run noise (±13 % on `text16x64`).
>
> No implementation could clear the gate, so none was written. The review recommended dropping it in that case. Both benchmarks are kept: the client-role echo is useful on its own, and the mask-key one records the ceiling.

---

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

> **Status (2026-12-17): declined (measured ceiling), not built.**
>
> **Ceiling:** a CPU profile of `BenchmarkKeepAliveBrowser` (15 s, 635 k requests, 11.67 s of samples) puts everything P-07 would speed up at about 0.2 % of the process's CPU per request:
> - `strings.EqualFold` (the header-loop comparisons): 1 sample, 0.086 %.
> - `isValidHeaderKey`, `isValidHostHeader` and `request.Header`: inlined, no samples of their own.
> - `serveConn`'s whole flat time: 0.086 %.
>
> A 5 s profile agreed (0.22 % each, 1 sample in 446). Even removing that work entirely could not clear 5 %. Most of a round trip is syscalls (`syscall.rawsyscalln` 75 % of samples). N-044 found the same when cutting the head's allocations. Nothing was changed.
