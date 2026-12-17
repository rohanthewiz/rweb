# P-02 (N-089): flattened group middleware chain, declined on the gate

Session id: `4cf922d6-7c46-4130-ac0c-6c33eaeec981`

Date: 2026-12-17 · Branch: `master` · Start `1155f16` (P-05) → end: one
commit (benchmark + plan status + next-list + this doc; no code change)
Run: continuing "pls complete the plan" (`ai_docs/plans/neon-relia-perf.md`).
This is the first Phase 5 (benchmark-gated) item, wrapped on its own as the
user asked.

## Done

- **Benchmark first:** `BenchmarkGroupMiddleware` (group_bench_test.go) has
  `mw=1` and `mw=4` group middlewares that each just call `Next`. It runs
  over a keep-alive connection (`benchKeepAlive`), the project's yardstick.
  N-044 is why: cutting allocations did not move a keep-alive round trip,
  and a synthetic benchmark would have shown a win that clients never see.
- **Built the fix as specified:**
  - `context.groupChain`/`groupIndex`, reset in `Clean`.
  - `Group.wrap` flattened the chain once and installed it per request,
    with a deferred restore so a recovered panic leaves nothing behind.
  - `Next()` stepped along the group chain. The route handler ran with it
    cleared, so its own `Next` reached the server chain as before. The
    index was put back after each step, so a double `Next` re-ran the
    rest, like the closures.
  - The old closure construction (`wrapEach`) was kept for a foreign
    `Context`.
  - Group tests passed, `TestGroupMiddlewareStopsChain` included.
- **The gate:** medians of 10 interleaved rounds, load average 6–9.
  - `mw=1`: 24642 → 25662 ns (+4.1 %), CPU +0.5 %, 5 → 3 allocations.
  - `mw=4`: 25044 → 24992 ns (−0.2 %), CPU −3.3 %, 11 → 3 allocations.
  - Fewer allocations, no time win. The plan requires ≥ 5 % on time, and
    the review predicted this.
- **Declined.** The code was reverted (`git checkout -- Context.go
  Group.go`). The benchmark is kept, with the numbers in its comment, so a
  later attempt is judged on it.
- **Docs:** the plan's P-02 status, N-089. Nothing visible to an app
  changed, so README, SKILL and CLAUDE.md are untouched.
- **Checks:** `go vet` is clean after the revert. Before committing:
  gofmt, vet, Windows vet, staticcheck, and `go test -race ./...` on the
  tree with the new benchmark.

## Next

Closed: None. Raised: None.
Declined: P-02 (plan item; measured, did not clear the 5 % gate).
Deferred: None. Promoted: None. Moved: None.
Updated: N-089 (P-02 declined; Phase 5 left: P-03, P-06, P-07). Full list:
`ai_docs/todo/next-list.md`.
