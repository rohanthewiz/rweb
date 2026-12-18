# N-090: body accessors while Proxy streams the upload upstream

Session id: `bb6d6bc8-e15c-40bf-845d-4c297eff5dae`

Date: 2026-12-17 · Branch: `master` · Start `3f6f94d` → this doc's commit
Request: after `/clear`, the Next list's only Open item, N-090 (pasted):
"Body accessors during an unfinished proxy lease … Unverified, found by
reading during N-088: write the `-race` test first … Likely fix: those
accessors treat a held lease as a body they cannot have (nil / an error)
until `endBodyLease`." Then `/sw`.

## Background

Proxy streams a request body over 256 KB to its upstream (N-057): the
Transport reads it off the client's connection on its own goroutine through
`proxyRequestBody` (proxy.go), and may keep reading after `client.Do`
returns, while the upstream's answer is relayed (an upstream that answers
early, or full duplex). For that window `request.lazy.lease` is set and the
body's reading state (`lazyBody`, the `bufio.Reader`, the conn's reads)
belongs to that goroutine; the server takes it back only after the chain
(`settleBody` when the upload finished, `endBodyLease` after the response
when not). Middleware code after `ctx.Next()` around a Proxy route runs inside
that window. Before this session only `limitBody` (`MaxBody`) checked the
lease.

## Premise check (test first)

New `proxy_lease_test.go`, with only the `ErrBodyProxied` sentinel added so
it compiled. A middleware calls every accessor after `ctx.Next()`
(`lookAtBody`: `Body`, `BodyErr`, a fresh `BodyReader().Read`, `GetPostValue`,
`FormValue`, `GetFormFile`) over the early-403 upload of
`TestProxyUpstreamAnswersBeforeUploadEnds` (20 MB declared, 300 KB sent,
then silence). Run on the old code with `-race`:

- unfinished lease (urlencoded and multipart): `Body()` read the client's
  conn alongside the Transport's parked Read and **hung**; the client's
  response read timed out at 2 s; **13 data races** (`lazyBody` fields, the
  `bufio.Reader`, `failBody` writing `lazy.err` on both goroutines once the
  conn closed);
- `GetConn()` in the middleware: same hang and race (`bufferBody`);
- finished lease (upstream reads the whole upload first): `Body()` returned
  an empty non-nil slice, `BodyErr()` nil, `BodyReader().Read` `0, EOF`,
  i.e. "no body", and its ordering against the Transport's last writes
  depended on timing.

Premise confirmed, and worse than the item read it (a hang, not just a race).

## Design (decisions made on best judgement)

Taken the item's likely fix, with an error on the error-returning side.
Written up as a section "A body Proxy is streaming upstream" near the top of
`request_body.go` (diagram plus table):

| accessor (lease held) | answer |
|---|---|
| `Body` | nil |
| `BodyErr`, `BodyReader().Read` | `ErrBodyProxied` |
| `ParseMultipartForm`, `GetFormFile(s)` | `ErrBodyProxied` |
| `GetPostValue`, `PostArgs`, `FormValue` | `""` / no args |
| `GetConn` | the conn, body left as it is |

1. **Same answer whether or not the lease is finished.** `finished()` takes
   the lease's mutex, so it would be safe to consult, but the answer would
   then depend on a race between the upstream and the middleware, and the
   most a finished lease could give is what is left in memory (a chunked
   body's first 256 KB, nothing of a sized one), never the body. The check
   is `bodyLeased()` = `lazy.lease != nil`; that field is written only on
   the handler goroutine (set in Proxy, cleared by `endBodyLease`), so
   reading it is not itself a race.
2. **`BodyErr` returns new exported `ErrBodyProxied`, not nil.** `Body()`
   and the form accessors have no error result; nil beside a nil `Body()`
   reads as "no body" (an audit middleware would record an empty upload).
   To keep `BodyErr`'s documented promise ("returning it is enough … not
   sent to the error handler"), `handleRequest` has a new case: an error
   that `errors.Is` `ErrBodyProxied`, with a lease held, skips the error
   handler and the upstream's response is sent (Debug line under `Debug`).
   Otherwise the documented Body-then-BodyErr pattern after `ctx.Next()`
   would turn an upload that went through into a 500.
3. **`GetConn` does not end the lease.** Its common use after a Proxy is the
   peer's address; ending the lease (`detach`) would cut a full-duplex upload
   off for that. It skips its usual buffering (`bufferBodyUpTo` refuses under
   a lease) and returns the conn; reading from it would meet the upload's
   bytes. Considered and rejected: ending the lease (destructive for the
   address use), returning nil (callers don't nil-check).
4. **`UpgradeWebSocket` needs nothing.** First drafted as "fails with
   `ErrBodyProxied`", then checked: `upgradeWebSocket` tests
   `IsWebSocketUpgrade()` before the handshake, and Proxy always buffers a
   handshake whole, so a leased request is never one; it fails first with
   `ErrWebSocketNotUpgraded`. Table row, a code comment and the CLAUDE.md
   line corrected.

## Changes

- `request_body.go`: the section above; `ErrBodyProxied`; `bodyLeased()`;
  checks in `Body` (before `bufferBody`, so `lazy.unseen` is not written
  under a lease), `BodyErr`, `bodyHandle.Read` (after the stale-handle
  check, ahead of the replay of `request.body`), `bufferBodyUpTo` (returns
  `false, ErrBodyProxied`; Proxy's own calls come before it sets the lease);
  doc comments on `Body`, `BodyErr`, `BodyReader`, `lazyBody.lease`.
- `Request.go`: `ParseMultipartForm` returns `ErrBodyProxied` before making a
  reader (exact error rather than `mime/multipart`'s wrapping; not cached);
  `FormValue` no longer reads `bodyFailed()` under a lease; the `ItfRequest`
  comment on `BodyErr` names the new error. A `parsePostArgs` guard was
  written and then dropped: `Body()` already returns nil there, so it only
  skipped caching an empty parse, which nothing can observe (no handler code
  runs after the lease ends).
- `Server.go`: the `handleRequest` case for a returned `ErrBodyProxied`.
- `Context.go`: `GetConn` doc (no code change).

## Tests (`proxy_lease_test.go`)

- `TestProxyLeaseUnfinishedBodyAccessors` (urlencoded, multipart): early 403,
  client stops at 300 KB; accessors answer at once with nil/`ErrBodyProxied`/"";
  the client gets the 403 and a close.
- `TestProxyLeaseFullDuplexUpload`: upstream with `EnableFullDuplex` sends
  200 headers at once, then hashes the 2 MB upload (sent in 64 KB pieces
  3 ms apart); the middleware holds (a `hold` channel on `leaseProxy`) until
  the upstream has read it all, so the Transport's `finishBody` write lands
  before the chain ends. Needed for the race to be visible at all: without
  the hold, `settleBody`'s `lease.finished()` (mutex) ran microseconds after
  the middleware and ordered every later Transport write after its reads.
- `TestProxyLeaseFinishedBodyAccessors`: hashing upstream reads 1 MB before
  answering; same answers; connection kept; a 5-byte body on the same conn
  is buffered and the middleware reads `"hello"`, `BodyErr` nil.
- `TestProxyLeaseErrBodyProxiedKeepsUpstreamAnswer`: middleware returns
  `BodyErr()`'s error; the upstream's 200 with the hash arrives and the
  error handler is never called.
- `TestProxyLeaseGetConnLeavesUpload`: `GetConn().RemoteAddr()` in the
  middleware is the client's address; 403 and close arrive.

Mutation checks (guard disabled, `-race`):

| removed | result |
|---|---|
| `BodyErr` guard | Unfinished + Finished fail |
| `bodyHandle.Read` guard | Unfinished + Finished fail |
| `bufferBodyUpTo` guard | GetConn test fails (hang) |
| `handleRequest` case | ErrBodyProxied test fails |
| `FormValue` guard | FullDuplex fails as a race, 3/3 (not caught before the hold was added) |
| `Body` guard | not caught: `bufferBodyUpTo`'s guard gives the same nil; kept to avoid the `unseen` write |
| `ParseMultipartForm` guard | not caught: `ReadForm` passes `ErrBodyProxied` through with `%w`; kept for the exact error |

Verification: lease and proxy-upload tests ×10 under `-race` pass;
`go test -race ./...` passes (root 38 s); `go vet ./...` and
`GOOS=windows go vet ./...` clean; staticcheck 2026.2.2 (installed into the
scratchpad: `~/bin/staticcheck` is gone and `~/go/bin/staticcheck` was built
with go1.24, which fails on go1.26's std) clean; gofmt clean.

## Docs

README (Request Bodies: a bullet on middleware around a `Proxy` route),
`ai_docs/SKILL.md` (Request Bodies bullet; Reverse Proxy pointer),
CLAUDE.md (request_body.go entry: the lease rule, and "a new accessor that
reads `lazy` needs the same check"; Reverse Proxy: accessors check
`bodyLeased()` first).

Behaviour change: middleware that read the body after `ctx.Next()` on a
streamed (> 256 KB) proxied upload now gets nil and `ErrBodyProxied` where
it got an empty body and nil (or hung, for an unfinished upload).

## Next

Closed: N-090. Declined: None. Raised: None. Deferred: None.
Promoted: None. Moved: None. Updated: None.
Full list: `ai_docs/todo/next-list.md`.
