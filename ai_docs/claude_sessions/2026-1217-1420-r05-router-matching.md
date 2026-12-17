# R-05 (N-089): radix router matching — empty segments, fallbacks, stale params, shadowed :params

Session id: `4cf922d6-7c46-4130-ac0c-6c33eaeec981`

Date: 2026-12-17 · Branch: `master` · Start `70fb744` (R-01's wrap) → end:
one commit (fix + tests + benchmarks + docs + plan status + next-list + this
doc)
Run: `/sl`, then "pls complete the plan" (`ai_docs/plans/neon-relia-perf.md`).
R-05 is the first item of Phase 2. A `/sess-wrap` follows each plan item, as
the user asked on 2026-12-17.

## Done

### Reproduced first

Every case in the plan reproduced against `rtr.Tree`, with the outputs the
plan's review lists. One more turned up while checking them: **a static child
shadows a `:param` beside it**. The walk never came back from a static branch
that failed partway, so:

| routes | path | old | new |
| --- | --- | --- | --- |
| `/static/*path`, `/:page` | `/stats`, `/s` | 404 | `/:page` |
| `/users/:id`, `/users/new/:step` | `/users/nemo`, `/users/new` | 404 | `/users/:id` |
| `/users/:id`, `/users/:id/posts` | `/users//admin` | `/users/:id`, id `/admin` | 404 |
| `/*path`, `/users/:id/profile` | `/users/42` | 404 | `/*path` |
| same | `/users/42/x` | `/*path` + stale `id=42` | `/*path` only |
| `/*path`, `/abc`, `/abd` | `/ab` | 404 (junction) | `/*path` |
| `/users/:id/files/*path`, `/users/:id/files/:fid/meta` | `/users/7/files/a/b` | stale `fid=a` | `id=7 path=a/b` |

In rweb this hits any app with `StaticFiles("/static/", …)` (registered as
`/static/*path`) beside a `/:slug` page route. Static routes go to the hash
router, so the shadowing needs two radix routes, and that is one of the
commonest pairs.

### The fix (core/rtr)

- **Precedence** is a depth-first search: static, then `:param`, then
  `*wildcard`, position by position. That was already the order wherever the
  old walk did not fail partway.
- **Two stages** (the "Matching" comment in Tree.go, with diagrams):
  - `walk` is the old single-pass loop, with no call in it. It notes whether
    it passed a branch point (a static child beside a `:param`). Without
    one, the deepest saved wildcard is already the right fallback.
  - `search` runs only when a walk that passed a branch point finds nothing.
    It is the same loop, recursive at branch points.
  - `LookupAppend` reads walk's result.
- **`treeNode.hasData`**, set by the new `setData` at every place data was
  stored. A junction from a split is not a route, nor is a `:param` that only
  leads on; both fall back. A flag rather than a zero test: `T` is generic,
  and a route's data may be the zero value.
- **A `:param` is not entered on a `/`**, so it never takes an empty segment.
- **Params:** the walk appends to a slice. The count is noted when a
  wildcard is saved, and a fallback cuts back to it, so params captured
  before the wildcard are kept. A miss cuts back to the caller's length.
  - New `Tree.LookupAppend` / `RadixRouter.LookupAppend`.
  - `LookupNoAlloc` keeps its signature. It fills an 8-param stack buffer
    (verified not to escape; more params spill to the heap), then calls back.
  - `Lookup` = `LookupAppend(path, nil)`.
- **`checkRouteBytes`** (called by `Tree.Add`) panics on a route byte 0x00 or
  0xFF, the plan's (3).

### rweb side

- `Server.lookupRadix`: `LookupAppend` into the pooled `request.params`, then
  `request.decodeParams(from)`. It is used by dispatch and by
  `lookupGetForHead`. `addParameter` became `decodeParam`, keeping its doc;
  it had no caller left, and staticcheck would have flagged it.
  `decodeParams` tests for `%` inline, so a plain value costs no call and no
  write.
- `allowedMethods(path, scratch)`: the nine 405 probes use the request's
  (empty) params slice with `LookupAppend`, instead of `LookupNoAlloc` with
  `discardParam` (removed).

### Decisions made on the way (flagged to the user)

- **Fixed the shadowed `:param` as part of R-05.** It is the plan's (2) for
  a `:param` instead of a `*wildcard`. Behaviour change: such requests now
  reach the more specific route. Before, they got a 404, or a shallower
  wildcard such as an SPA catch-all.
- **0x00 and 0xFF, not ≥ 0xF5.** Those are the exact bytes that break the
  `uint8` index. With them refused, every bound and every child index fits.
  ≥ 0xF5 would have been a policy (not UTF-8) that missed NUL.
- **The two-stage layout came from measuring.** In order:
  1. Search alone, with the call in the loop: the compiler stored six
     carried values to the stack on every node (static 8.6 → 12 ns).
  2. The walk's state as arguments: ~5 ns more on two params.
  3. The branch logic in a separate function: mutual recursion made the
     `LookupNoAlloc` buffer escape to the heap, which the allocation test
     caught.
  4. Folding it back in: the stores returned.
  5. A status result instead of the tail call: no gain, and it stopped
     inlining.
- **Accepted cost:** `LookupNoAlloc` (public, unused by rweb's hot path) is
  4–10 ns slower. rweb's dispatch is within ~4 ns.

### Benchmarks

The machine was loaded by other apps throughout (load average 30–78:
DisplayLink, opendirectoryd, WindowServer), so the keep-alive benchmarks
swung ±50 % and could not resolve this. A synthetic `s.Request` benchmark is
dominated by context set-up (7 KB, 14 allocations). Hence a new
`BenchmarkDispatchRadix` (`route_dispatch_bench_test.go`): the dispatch
handler alone on one reused context. It was copied into a worktree at
`70fb744` for the old binary. Twelve interleaved runs, medians:

| case | old | new |
| --- | --- | --- |
| 1 param | 26.1 | 29.7 ns (minimums 25.5 → 28.9) |
| 3 params | 50.2 | 49.3 ns |
| wildcard | 22.8 | 26.6 ns |
| 404 (incl. 405 probe) | 145 | 148 ns |

0 allocations on both sides. Router level (old vs new, 8 interleaved runs):

| `LookupNoAlloc`, GitHub routes | old | new |
| --- | --- | --- |
| static | 8.7 | 14.8 ns |
| 1 param | 15.8 | 22.5 ns |
| 2 params | 28.9 | 39.2 ns |

New benchmarks, new side only:

- `BenchmarkGitHubAppend`: 12.0 / 18.3 / 33.4 ns.
- `BenchmarkBranchFallback` (lookups that need `search`): 25–29 ns.

### Tests

- `core/rtr/lookup_match_test.go`:
  - The plan's cases, plus the shadowed `:param`, two-level branch points,
    and a wildcard under the static child against a `:param` beside it.
  - A trailing slash on a node made by a split (added after a deliberate
    break slipped past).
  - The route-byte panic (0xFE, 0x01 fine; a request 0xFF safe), and more
    than 8 params through `LookupNoAlloc`.
  - No allocations for either lookup.
  - **`TestLookupMatchesReference`**: 3000 random route sets, each against
    `refLookup`, a matcher written from the precedence rule alone. Every case
    goes through `Lookup`, `LookupNoAlloc`, and `LookupAppend` onto a slice
    holding a caller entry. Its first version had the ranks wrong (byte
    order put `'p'` before `'s'`) and failed until fixed.
- `route_match_test.go` (rweb):
  - Page route beside `StaticFilesAbs`.
  - Empty segment.
  - A wildcard handler and the 404/405 hooks see no stale `id`.
  - Decoded params on fallback.
  - Three of the four fail on `70fb744`; the fourth guards `decodeParams`
    (caught with the call removed, along with four existing decode tests).
- **24 deliberate breaks** (11 on the first layout, 15 on the final one,
  `walk` and `search` separately). Every break that changes a result was
  caught. Not caught: "always search", which changes only the cost, and one
  break that turned out to be a no-op.

### Docs

- README (Route Parameters).
- SKILL.md: "Which route matches (v0.5.1+)", with the StaticFiles + `/:page`
  and SPA examples.
- CLAUDE.md (Key Pattern 5).
- `core/rtr/README.md` (`LookupAppend`, a Matching section, a note that its
  benchmark figures predate this).
- The plan's R-05 status.

### Checks

- `gofmt -l .` is empty.
- `go vet ./...` and `GOOS=windows go vet ./...` pass.
- `staticcheck ./...` is clean (2026.2.2): `~/bin/staticcheck` is gone and
  `~/go/bin/staticcheck` predates go1.26, so it was installed into the
  scratchpad.
- `go test -race ./...` passes.

## Next

Closed: None. Declined: None. Raised: None.
Deferred: None. Promoted: None. Moved: None.
Updated: N-089 (R-05 done). Full list: `ai_docs/todo/next-list.md`.
