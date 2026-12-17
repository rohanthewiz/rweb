# Session overview: the neon-relia-perf plan, Phases 2–5 (N-089)

Session id: `4cf922d6-7c46-4130-ac0c-6c33eaeec981`

Date: 2026-12-17 · Branch: `master` · Start `d73c84c~1` → end `ae0abb9`
(12 commits), plus this doc's commit
Request: `/sl`, then "pls complete the @ai_docs/plans/neon-relia-perf.md".
The standing instruction (N-089) was a `/sess-wrap` after each plan item.
This doc is the session's overview, written at the user's `/sw`. Each item
has its own doc with full detail, numbers and break lists, all listed
below.

## Done

Phase 1 (R-03, R-04, R-01) was done before this session. This session
worked Phases 2–5 in the plan's order, one commit and one session doc per
item:

| Item | Outcome | Commit | Session doc |
| --- | --- | --- | --- |
| R-05 | Depth-first route matching (`walk` then `search`), no stale params, no empty `:param`. Also fixed a `:param` shadowed by a static sibling (missed by the audit) | `d73c84c` | `2026-1217-1420-r05-router-matching` |
| R-02 | `Clean` caps `Args`, maps (> 256 entries dropped) and params (a zeroing loop, not `clear`). The `wsDeflate` window and buffer are bounded | `1b58c48` | `2026-1217-1438-r02-pooled-retention` |
| R-07 | An event stream's unread body gets the bounded drain (≤ 256 KB / 1 s). Past that: 413/408, and 417 when 100 Continue is owed | `dd81bf7` | `2026-1217-1445-r07-sse-body-drain` |
| R-06 | A WebSocket handshake is a GET. List headers are matched as tokens over every line (`headerHasToken`). Every `Cookie` line is read | `31466b9` | `2026-1217-1450-r06-handshake-headers` |
| R-08 | Cookie template copied; WebSocket write deadlines ordered, and close-frame writes bounded at 2 s; the redirector stops at once on a signal; `writeResponse`/`sendSSE` tidy-ups; stylus `If-None-Match` lists | `b86ee00` | `2026-1217-1504-r08-concurrency-shutdown-polish` |
| P-01 | StaticFS bodies sent from memory: ≤ 8 KB in the head's write, larger ones via `memoryStream`. Headers computed once per file; `cachedDateValue`. −7 % to −19 % on StaticFS GETs | `0eeb0a5` | `2026-1217-1650-p01-staticfs-from-memory` |
| P-04 | Chunk sizes formatted with no allocation | `73b631d` | `2026-1217-1653-p04-chunk-size-alloc` |
| P-05 | `SSEHub.Broadcast`: empty-hub fast path (891 → 14 ns) and a struct payload with byte-identical JSON | `1155f16` | `2026-1217-1702-p05-ssehub-broadcast` |
| P-02 | **Declined** after building it: allocations 11 → 3, time −0.2 %. Code reverted, `BenchmarkGroupMiddleware` kept | `18ac21c` | `2026-1217-1705-p02-group-chain-declined` |
| P-03 | A port of net/http's `readCookies`. 16 cookies: −8.0 % ns, −15.1 % CPU over 20 pooled rounds. Held to net/http by a corpus and `FuzzCookieParse` | `afcbb3b` | `2026-1217-1718-p03-request-cookie-parser` |
| P-06 | **Declined** on its ceiling, not built: the mask key is ≤ 1 % of a client message. `BenchmarkWSEchoClient` and `BenchmarkWSMaskKey` kept | `05daeb6` | `2026-1217-1720-p06-ws-mask-declined` |
| P-07 | **Declined** on its ceiling, not built: ≈ 0.2 % of CPU per browser request (profile). The plan is marked complete | `ae0abb9` | `2026-1217-1722-p07-plan-complete` |

### How the work was done

- **Tests first.** Each fix started with a test that failed on the old
  code. Then came deliberate breaks of the fix, each of which a test had to
  catch, and a test was added where one slipped. Before every commit:
  gofmt, `go vet ./...`, `GOOS=windows go vet ./...`, staticcheck and
  `go test -race ./...`.
- **Performance.**
  - Separate old and new test binaries were run in turns and compared by
    median, on ns/op and cpu-ns/op.
  - Keep-alive benchmarks are the yardstick, because N-044 showed that
    cutting allocations does not move a round trip.
  - For gated items, the ceiling was measured first (the most any change
    could save). P-06 and P-07 were declined on that ceiling without being
    built.
  - For P-03, the passing rule was fixed before measuring, and the
    decision used the pooled rounds rather than the better run.

### Deviations from the plan

All are recorded in the plan's statuses.

- **R-02:** params zeroed by a loop, because `clear` cost 30 ns per Clean.
  No cap on params (the widest route bounds them).
- **R-07:** 417 without draining when 100 Continue is owed. The rule
  applies to every method. `TestSSEAfterUnreadBody` was rewritten.
- **R-06:** `rejectWebSocketRequest` changed too. Stylus got a local
  matcher.
- **R-08:** `handleClose`'s echo is bounded too.
- **P-01:** `memoryStream` goes beyond the plan. It removes a copy buffer of
  up to 32 KB per response for StaticFS files over 8 KB.
- **P-05:** with an empty hub, an unencodable `Data` is no longer logged.
- **P-03:** `DeleteCookie` was simplified (same result), `newCookieFromStd`
  was removed, and `GODEBUG=httpcookiemaxnum` is not read.

### Measurement conditions

- The load average was 30–78 during the R-05 benchmarks. A P-01 run at up
  to 137 was discarded. Later runs were at 6–16.
- The load came from opendirectoryd, a Jamf installer, endpoint security
  and WindowServer, and later from other projects' test binaries
  (`core.test`, `pgwire.test`, `element.test`). None were mine, and all
  were left alone.
- R-05's router-level costs:
  - one-param dispatch 26.1 → 29.7 ns;
  - wildcard 22.8 → 26.6 ns;
  - three params about even;
  - a 404 +2 %;
  - `LookupNoAlloc` 4–10 ns slower.

### Environment and housekeeping

- `~/bin/staticcheck`, which N-079 recorded, was missing. The one on PATH
  predates Go 1.26. A fresh 2026.2.2 build in the session scratchpad was
  used throughout.
- A test binary orphaned by a break script's timeout during R-08 was
  stopped by its PID. It was one I had started.
- The scratch worktree `wt-old` (detached at `d73c84c`, used to build old
  benchmark binaries) was removed with `git worktree remove --force`. Its
  only change was a scratch benchmark of mine.
- Working tree clean, and everything pushed (`ae0abb9`) before this doc.

## Next

Closed: N-089 (in `2026-1217-1722-p07-plan-complete`; the plan is
complete, all items landed or declined on measurement). Declined: None.
Raised: None. Deferred: None. Promoted: None. Moved: None.
Updated: N-089 (after each item, before it closed).
Full list: `ai_docs/todo/next-list.md`.
