# R-08 (N-089): concurrency, shutdown and error-path polish (six items)

Session id: `4cf922d6-7c46-4130-ac0c-6c33eaeec981`

Date: 2026-12-17 · Branch: `master` · Start `31466b9` (R-06) → end: one
commit (fixes + tests + docs + plan status + next-list + this doc)
Run: continuing "pls complete the plan" (`ai_docs/plans/neon-relia-perf.md`)
in the same session as R-05, R-02, R-07 and R-06. R-08 is the last item of
Phase 3, wrapped on its own as the user asked.

## Done

Every item was reproduced first; each new test failed on `31466b9`.

| # | what | before | fix | test |
| --- | --- | --- | --- | --- |
| 1 | `SetCookieWithOptions` | wrote the server's defaults into the caller's `*Cookie` (a race for a shared template, and a surprise) | `c := *cookie` before the defaults | `TestSetCookieWithOptionsLeavesTheCookieAlone`: 4 × 50 concurrent requests on one template under TLS; the template came back with Path `/app`, Secure, Lax |
| 2 | WebSocket write deadlines | stored under `deadlineMu`, put on the conn after unlocking, so two could land out of order | `SetWriteDeadline` holds the lock until the conn has the deadline; `applyWriteDeadline` sets the conn under it too | `TestSetWriteDeadlineKeepsOrder`: a conn that yields before recording; out of order at round 0 |
| 3 | close-frame writes | `Close`, `goingAway` and `handleClose`'s echo used the connection's own deadline, none with the write timeout off | new `writeCloseFrame`: `flushFrames(closeHandshakeTimeout)`, so `applyWriteDeadline(within)` caps any deadline at 2 s (a sooner explicit one still wins) | `TestCloseFrameWriteIsBounded`: 3 calls × {off, 1 min}, a `net.Pipe` peer that never reads; before, all were still writing after 5 s; now each returns after ~2 s |
| 4 | `RunWithHttpsRedirect` on a signal | the redirector was shut down only after the HTTPS side drained | `runUntilSignal` starts `redirector.Shutdown(ctx)` on a goroutine first, and waits for both | `TestRunWithHttpsRedirectStopsRedirectingWhileDraining` (unix signal file): with a TLS request in flight, the redirect port must refuse within 1.5 s; it accepted throughout |
| 5a | `writeResponse` after a failed head | went on into the body writers or `sendSSE` (with no conn, `sendSSE` waited on its channel for good) | return early after `closeBodyStream` and `sseCleanup`; the comment keeps its reasoning | `TestWriteResponseStopsWhenTheHeadFails` |
| 5b | `sendSSE`'s result | a failed connect event's error came back from a stream ended by its channel or `SSEClose` ("ended on a write error" Debug line) | `err = nil` after logging it, and `return rw.Flush()` on both ends | `TestSSEConnectEventErrorDoesNotEndTheStream` |
| 6 | stylus `If-None-Match` | the whole header compared with the tag | local `noneMatchHas`: `*`, a list scanned tag by tag, weak comparison (rweb's `etagListMatches` rule) | `TestConditionalRequestETagLists` |

### Decisions made on the way

- **`handleClose`'s echo is bounded too** (item 3). The plan listed only
  `Close` and `goingAway`. The echo has the same problem, and on the reading
  goroutine.
- **Stylus keeps a local matcher** instead of rweb exporting one, to avoid
  new public API for one caller.
  - The matcher accepts `"<tag>"x` like core does: the tag matches before
    the trailing garbage is scanned, and the client did send that tag.
  - I first wrote that case to expect 200, and it now uses a different tag.
- **Item 4 only shows on the signal path.** A direct `Shutdown` makes
  `serve` return at once, so the redirector's shutdown already started
  right away. The test is in the unix-tagged signal file, the only place
  allowed to send SIGTERM.
- **`sendSSE` returns the final flush's error** on its own ends, not `nil`.
  A failure to deliver the last events is then reported truthfully.

### Breaks

17 deliberate breaks; 16 were caught. The 17th, `err = nil` removed on its
own, is a second guard behind the explicit returns, and removing both is
caught.

Two of the breaks found test problems:

- **Unreleased pipe.** The test blocked on it instead of failing. The break
  script's timeout killed `go test` and left its test binary (PID 12189,
  started by the script) running, which I stopped by PID. The check now
  waits 2 s, and the re-run used `-timeout=60s`.
- **The first "redirector after drain" break only moved the `Wait`.** Redone
  as the old order, it is caught.

### Docs

- README: the redirector, the `SetCookieWithOptions` note, stylus
  `If-None-Match`.
- SKILL.md: the same three, plus the 2 s close-frame bound.
- CLAUDE.md: graceful shutdown (concurrent), and WebSockets
  (`writeCloseFrame`, deadlines under `deadlineMu`).
- The plan's R-08 status.
- N-089: Phase 3 is marked done.

### Checks

`gofmt -l .` is empty; the new stylus test needed one comment-alignment
fix. `go vet ./...` and `GOOS=windows go vet ./...` pass. `staticcheck ./...`
(2026.2.2, from the scratchpad) is clean. `go test -race ./...` passes.

## Next

Closed: None. Declined: None. Raised: None.
Deferred: None. Promoted: None. Moved: None.
Updated: N-089 (R-08 done; Phase 3 done). Full list:
`ai_docs/todo/next-list.md`.
