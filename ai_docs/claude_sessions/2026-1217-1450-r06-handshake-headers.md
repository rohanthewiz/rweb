# R-06 (N-089): WebSocket handshake is a GET; list headers read over every line

Session id: `4cf922d6-7c46-4130-ac0c-6c33eaeec981`

Date: 2026-12-17 · Branch: `master` · Start `dd81bf7` (R-07) → end: one
commit (fix + tests + docs + plan status + next-list + this doc)
Run: continuing "pls complete the plan" (`ai_docs/plans/neon-relia-perf.md`)
in the same session as R-05, R-02 and R-07. R-06 is the first item of
Phase 3, wrapped on its own as the user asked.

## Done

### Reproduced first

New `upgrade_headers_test.go`, run against `dd81bf7`:

| request | before | now |
| --- | --- | --- |
| POST, PUT or OPTIONS with handshake headers | `IsWebSocketUpgrade()` true | false |
| POST with handshake headers through `Proxy` | upstream got `Upgrade: websocket` (and the body was buffered whole) | an ordinary POST |
| `Connection: keep-alive` / `Connection: Upgrade` (two lines) | 400 | 101 |
| `Upgrade: h2c` / `Upgrade: websocket` (two lines) | 426 | 101 |
| `Connection: x-upgrade` or `Connection: upgraded` | 101 | 400 |
| deflate offered on the second `Sec-WebSocket-Extensions` line | not negotiated | negotiated |
| `Cookie: a=1` / `cookie: b=2; c=3` | b and c missing | all three |

### The fix

- **`IsWebSocketUpgrade` requires GET.** The plan asked for this first. It
  covers the old HEAD exclusion; its comment was rewritten.
- **New `headerHasToken(headers, name, token)`** (http.go) applies
  `hasToken` to every line of a header without joining them, since a token
  never spans two lines. It is used for `Upgrade` and `Connection` in
  `IsWebSocketUpgrade` and `performHandshake`, and for `Upgrade` in
  `rejectWebSocketRequest`.
- **`performHandshake`** tries each `Sec-WebSocket-Extensions` line in
  order; the first acceptable offer wins.
- **`parseCookies`** adds every `Cookie` line to the `http.Header` that
  net/http parses. The header is made only when a line exists, so a request
  without cookies still allocates nothing. P-03 (a faster parser) has not
  landed, so the plan's fallback applies.

### Decisions made on the way

- **`rejectWebSocketRequest` changed too** (not in the plan's list). It
  picks 400 (incomplete handshake) or 426 (no `Upgrade: websocket`) from
  the first `Upgrade` line, so it would have told a client whose handshake
  is now recognised, apart from a missing `Connection` token, to upgrade.
  The test checks both statuses.
- **Keep-alive needed nothing:** `serveConn` already scans every
  `Connection` line with `hasToken`.
- **The WebSocket client's checks were left alone:** they read the 101
  through `http.Header`.

### Breaks

All 7 deliberate breaks were caught:

- the HEAD-only exclusion
- the first line only
- a substring match
- the first extensions line only
- `rejectWebSocketRequest` reading the first line
- the first cookie line only
- `performHandshake`'s own `Connection` check reverted

The last one I took for a redundant check behind `IsWebSocketUpgrade`. A
two-line `Connection` gets past the first check and fails the second, so the
test does see it.

### Docs

- README: a paragraph after the `WSOptions` table (v0.5.1+).
- SKILL.md: under WebSockets › Registration.
- CLAUDE.md: the WebSockets bullet. Never read a list header with
  `Header(name)` or by substring.
- The plan's R-06 status.

### Checks

`gofmt -l .` is empty. `go vet ./...` and `GOOS=windows go vet ./...` pass.
`staticcheck ./...` (2026.2.2, from the scratchpad) is clean.
`go test -race ./...` passes.

## Next

Closed: None. Declined: None. Raised: None.
Deferred: None. Promoted: None. Moved: None.
Updated: N-089 (R-06 done). Full list: `ai_docs/todo/next-list.md`.
