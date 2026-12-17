# R-02 (N-089): memory a pooled context or a WebSocket keeps after one large request

Session id: `4cf922d6-7c46-4130-ac0c-6c33eaeec981`

Date: 2026-12-17 · Branch: `master` · Start `d73c84c` (R-05) → end: one
commit (fix + tests + benchmark + docs + plan status + next-list + this doc)
Run: continuing "pls complete the plan" (`ai_docs/plans/neon-relia-perf.md`)
in the same session as R-05; second item of Phase 2, wrapped on its own as
the user asked.

## Done

### Reproduced first

Five tests were added to `buffer_retention_test.go`, and four of them
failed on `d73c84c`, the way the plan describes:

| what | held after `Clean` / after the message |
| --- | --- |
| a 1 MB form value / query value | 1 MB in the slot's array, plus 1 MB of the query's copy in `Args.buf` |
| 20,000 empty args | 1.1 MB of slots (`argsKV` is 56 bytes) |
| a miss on `/users/:id/profile` | `id="42"` past `len(params)` |
| 2,000 cookies, 2,000 `ctx.Set` values | both maps, at that size |
| client role, a 1 MB message (context takeover) | a 1 MB window array |
| a 2 MB incompressible message, compressed | a 2.5 MB compressor buffer |

The fifth, `TestCleanKeepsSmallArgs`, guards the reuse the fix must keep, so
it passes before and after.

### The fixes

- **`Args.resetCapped`** (args.go), used by `Clean` (query and form args) and
  `ReleaseArgs`:
  - It applies three caps: the buffer over `maxRetainedBuf` goes; slots over
    `maxRetainedHeaders` go; and when the slots' key + value arrays, summed
    up to the **capacity**, pass `maxRetainedBuf`, the slots go.
  - It sums up to the capacity because `Del` parks a deleted slot past len,
    arrays and all.
  - A small Args keeps everything, which is what makes a warm form parse
    allocation-free.
  - Kept slots still hold the last input's bytes past len. No accessor reads
    them, and zeroing them would defeat the reuse.
- **Params**: `Clean` zeroes from slot 0 up to the first zero slot. That
  covers what a miss, a fallback or the 405 probe wrote past len. There is
  no capacity cap, because the widest registered route bounds the capacity.
  Both choices differ from the plan; see "Decisions".
- **Maps**: new `maxRetainedMapEntries` (256). Above it, `ctx.data` and
  `parsedCookies` become nil, and their accessors (all nil-safe already)
  remake them. Below it, they are emptied as before. Blind spot, noted on the
  constant: a `ctx.data` the handler emptied itself with `Delete`, which is
  the app's own keys and not a client's.
- **`wsDeflate`**:
  - `dict` is allocated once at 2 × `maxWindow`. A message of a window or
    more replaces it with its tail; a shorter one is appended and cut, so it
    never reallocates.
  - New `trim`, called from `flushFrames` beside `WSConn.wbuf`'s cap, lets
    the compressor's buffer go past `maxRetainedWriteBuf`. It runs after the
    frame copy, and `flate.Writer` writes through `&d.wbuf`, so swapping the
    field's value is safe.

### Decisions made on the way

- **Params zeroed by a loop, not `clear`.**
  - The plan's `clear` (applied to the whole capacity, since slots past len
    are written) took `BenchmarkClean` from 20.8 to 50.4 ns. Reverting one
    part at a time put all 30 ns on that one line.
  - Micro-benchmarks: `clear` of 8 slots costs 7 ns alone, but 36–61 ns
    right after an append into the same array. A loop of stores costs
    ~1.5 ns per slot.
  - So it is likely an arm64 effect (cache-line zeroing, DC ZVA, on lines
    just written). In a real request the params are written longer before
    `Clean`, so the benchmark may overstate the cost there. The loop is
    cheaper either way, and exact.
  - The loop rests on two facts: lookups append from index 0, and every
    value they write is non-empty (R-05 refuses an empty `:param`; a
    wildcard is saved only with path left).
- **No capacity cap on params** (the plan asked for one at 256). A client
  can't grow the array past the widest registered route, so a cap would only
  make an app with such a route allocate on every request.
- **No `clear(m)` swap for the maps.** It is cosmetic (the compiler already
  turns the delete loop into a map clear), and the existing loops stay.
- **A layout effect, noted for later measuring.** The first `BenchmarkClean`
  parsed the query inside the loop. The parser then looked 14 ns slower
  although its code had not changed. `Context.go` sorts before `args.go`,
  so a larger `Clean` moves the parser's hot loop. The benchmark now parses
  once, before the loop.

### Cost

`BenchmarkClean` (new; a context that served one param and three query
args), ten interleaved runs against `d73c84c`, medians: **20.5 → 23.0 ns**,
0 allocations on both sides. The machine was less loaded than for R-05
(load average 11–13).

### Breaks

19 deliberate breaks, all caught by a test (one only at build):

- every cap in `resetCapped`, the scan stopping at len, `Clean` calling the
  plain `Reset`
- the params loop to len only, skipping slot 0, removed (that one fails at
  build: `rtr` unused)
- each map kept, a small map dropped
- the window appending a large message whole, without the up-front
  allocation, with the wrong tail
- `trim` not called, `trim` never dropping

Two test cases were tightened because of what the breaks showed:

- "many args" uses empty-value args, so only the slot cap catches it.
- The window case adds a message one byte short of the window, which only
  the fixed allocation fits.

### Docs

- CLAUDE.md: the Context.go bullet now lists what `Clean` caps and says a
  new pooled field needs the same; the Context Data Storage note covers the
  dropped map.
- The plan's R-02 status.
- No README or SKILL.md change: nothing an app can see changed.

### Checks

`gofmt -l .` is empty. `go vet ./...` and `GOOS=windows go vet ./...` pass.
`staticcheck ./...` (2026.2.2, from the scratchpad) is clean.
`go test -race ./...` passes.

## Next

Closed: None. Declined: None. Raised: None.
Deferred: None. Promoted: None. Moved: None.
Updated: N-089 (R-02 done). Full list: `ai_docs/todo/next-list.md`.
