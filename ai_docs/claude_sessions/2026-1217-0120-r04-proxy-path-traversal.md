# R-04 (N-089): Proxy path traversal out of the target's base path, and the trailing-slash prefix

Session id: `b4ce1588-bcc1-4d7b-b304-1a793670f2d4`

Date: 2026-12-17 · Branch: `master` · Start `1e9ee81` → end: one commit (fix +
tests + docs + plan status + next-list + this doc)
Run: `/sl`, then the user asked to continue N-089 (the rest of
`ai_docs/plans/neon-relia-perf.md`); R-04 is the first open item of Phase 1.
Mid-run the user asked for a `/sess-wrap` after each item, so this doc covers
R-04 alone. R-01 (declared lengths) was already under way. Its work is kept
in `git stash` ("R-01 in progress (declared lengths)") to be finished and
wrapped next.

## Done

### The bugs, reproduced first

The router matches the raw request path and resolves no dot segments, so
`GET /api/../secret` reaches the `/api` proxy route. The handler then built
the upstream path with `path.Join("/", strippedPrefix, tURL.Path,
pathWoPrefix)`, and `path.Join` resolves `..` across the whole result. Over
the wire, against an upstream that echoes its raw request target:

| route | request | went upstream as |
| --- | --- | --- |
| `Proxy("/api", up+"/v1", 1)` | `/api/../secret` | `/secret` |
| same | `/api/..` | `/` |
| `Proxy("/keep", up+"/v1", 0)` | `/keep/../secret` | `/keep/secret` (base `/keep/v1`) |
| `Proxy("/", up+"/v1", 0)` | `/../secret` | `/secret` |
| `Group("/g").Proxy("/api/", up+"/v1", 2)` | `/g/api/../secret` | `/secret` |
| `Proxy("/api/", up+"/v1", 1)` | `/api` | `/v1/api` (prefix searched as `"api/"`) |
| `Proxy("docs/", up+"/d", 0)` | `/docs` | `/docs/d/docs` |

`%2e%2e` went upstream undecoded (`/v1/%2e%2e/secret`), which an upstream
that decodes before resolving turns into `/secret`.

### Tests (`proxy_path_test.go`, `proxy_path_internal_test.go`)

- `pathRecordingUpstream`: an httptest server with a plain handler (no
  ServeMux, so nothing cleans the path) that answers with `r.RequestURI` and
  records every target. Helpers `wantProxied`, `wantRefused`, `wantSeen`
  (the assert library takes no message, so these use `t.Errorf`).
- `TestProxyResolvesDotSegmentsInsideTheRoute`: 18 targets. In-route `..`
  and `.` (also `%2e`, `%2E.`, `.%2e`) are resolved. `...`, `..a`, `a..`,
  `a%2eb`, `a%2Fb` and `%2e%2e%2fb` go upstream byte for byte. A query with
  `../` is untouched. Escapes in kept segments survive (`b%20c`).
- `TestProxyRefusesDotSegmentsAboveThePrefix`: 12 climbs (`..`, `a/../..`,
  `./..`, encoded forms, `//..`, and a 0-tokens-removed route) get 400, and
  the upstream sees nothing.
- `TestProxyAtRootRefusesClimbAboveTargetBase`,
  `TestProxyPrefixWithTrailingSlash`,
  `TestGroupProxyRefusesClimbAboveThePrefix`.
- Internal: `TestDotSegment` (24 segments), `TestProxyRestPath` (16 cases
  incl. the guard fallback for a path the router would not send).
- Every wire test failed on the old code (the table above is their output).

### The fix

- **Prefix** (`Server.proxy`): `strings.Trim(path.Clean("/"+pathPrefix), "/")`,
  the same form the two routes are registered under, so `"/api/"`, `"api"`
  and `"/api"` are one prefix (only a leading slash used to be removed).
- **Path**: new `proxyRestPath(p, pathPrefix)` in `proxy.go`. It cuts the
  prefix anchored at the start and on a segment boundary (it used to be an
  unanchored `strings.Index`), then walks the segments counting depth below
  the prefix. A `..` at depth 0 returns false, and the handler answers
  **400** with nothing sent (Debug line `rweb: proxy path climbs above its
  prefix`). With no dot segment it returns the rest as is: one scan, no
  allocation, and `path.Join` cleans it as before (merging `//`, dropping a
  trailing slash). With dot segments, a second pass resolves them itself,
  keeping other segments' raw bytes, since `path.Join` does not know `%2e`.
- `dotSegment(seg)`: 1 for `.`, 2 for `..`, with any dot spelled
  `%2e`/`%2E`; 0 otherwise (`""`, `...`, `..a`).
- Diagram in `proxyRestPath`'s comment (old join vs. the walk, with
  examples), a path line in proxy.go's request diagram, a bullet on `Proxy`'s
  doc comment.

### Decisions made on the way (flagged to the user)

- **Refuse with 400 rather than clamp** (`/api/../admin` → `/v1/admin`). The
  request names a resource outside the route: nginx normalizes before it
  picks a location, so it would hand `/admin` to another location. rweb does
  not route a request a second time. Browsers and curl resolve dot segments
  before sending, so only crafted requests are affected. 400 rather than 404:
  the target is malformed for this route; nothing about the upstream is
  revealed either way.
- **`%2e` counts as `.`**, against the plan's review note ("`%2e%2e` reaches
  the upstream undecoded, as with nginx"). RFC 3986 §2.3/§6.2.2.2 makes them
  equivalent. nginx does resolve them when `proxy_pass` has a URI part,
  because it maps the normalized URI. Only whole dot segments are recognized,
  so `a%2eb` is not rewritten (an upstream may compare or sign raw paths).
- **`%2F` left alone**: it is data, not a separator (RFC 3986 §2.2), and real
  APIs carry it in IDs (GitLab's `group%2Fproject`). An upstream that decodes
  it into `/` before resolving dot segments is outside RFC 3986 and has to
  guard that itself. Written into the comment.
- Docs mark the change `v0.5.1+`, assuming the next release is a patch.

### Deliberate breaks

Each was caught by the new tests: no `%2e` (13 failures), clamping instead
of refusing (19), the old `TrimPrefix` (6), no resolve pass (5), an empty
segment counted as a level (16), and no early exit for `...` in `dotSegment`.
The last was not caught by the wire tests, since the caller treats 3 like 0,
but `TestDotSegment` now pins it.

### Docs

- README (proxy example comment), SKILL.md (Reverse Proxy: "The upstream
  path stays under the target's base path", v0.5.1+), CLAUDE.md (Reverse
  Proxy: prefix normalization, `proxyRestPath`, never `path.Join` a client
  path onto the base without it).
- Plan `neon-relia-perf.md`: R-04 status note.

### Checks

`gofmt -l .` empty, `go vet ./...` and `GOOS=windows go vet ./...` pass,
`staticcheck ./...` clean, and `go test -race ./...` passes (root 25.6 s,
`core/rtr`, `middleware/critical`, `middleware/stylus`), rerun with the R-01
files stashed so R-04 was tested alone. `examples/proxy_server` builds and
vets (it registers no `Proxy` route).

### Looked at, not raised

- With `KeepTrailingSlashes` on, `path.Join` drops a trailing slash the
  client sent (`/api/x/` → `<base>/x`). Not changed here: it predates R-04
  and is a separate behaviour. Worth an item if an app with that option
  proxies to an upstream that tells `/dir/` from `/dir`.
- `prefixTokensToRemove` larger than the prefix's token count removes
  nothing (the whole prefix is kept). Odd, but documented behaviour nobody
  has hit.

### R-01, in progress (stashed)

Started before the user's wrap request: new `declared_length.go`
(`declaredReserveMax` = 64 KB, `declaredGrowStep`, `readFullGrow`), used by
`bufferBodyUpTo` (growth with the bytes that arrive; chunked bodies double),
`readFrame` (payloads > 64 KB grow), `ReadMessage` (over-limit continuation
checked before the append) and `materializeBody`. Tests in
`declared_length_test.go` (TotalAlloc deltas). Before the fix: 100 MB / 80 MB
/ 10 MB / 64 MB allocated for lengths that never arrived. After: ~64 KB. A
trickled chunked 2 MB body now costs 6.5 MB instead of 11.4 MB. Left to do:
the full suite, deliberate breaks, `BenchmarkWSEcho`/body benchmarks, docs,
plan status, then its own wrap.

## Next

Closed: None. Declined: None. Raised: None.
Deferred: None. Promoted: None. Moved: None.
Updated: N-089 (R-04 done). Full list: `ai_docs/todo/next-list.md`.
