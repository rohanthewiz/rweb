# R-01 (N-089): a declared length is never reserved before its bytes arrive

Session id: `b4ce1588-bcc1-4d7b-b304-1a793670f2d4`

Date: 2026-12-17 · Branch: `master` · Start `284150f` (R-04's wrap) → end:
one commit (fix + tests + benchmark + docs + plan status + next-list + this
doc)
Run: continuing N-089 (`ai_docs/plans/neon-relia-perf.md`) after
`2026-1217-0120-r04-proxy-path-traversal`, same session. R-01 was started
before that wrap, kept in `git stash` while R-04 was committed, and popped
back. It completes Phase 1 of the plan (R-03, R-04, R-01).

## Done

### The problem, reproduced first

Every length a peer declares was reserved in full before any of its bytes
arrived. New `declared_length_test.go` measures `runtime.MemStats.TotalAlloc`
around the read (the plan's review ruled out `AllocsPerRun`, which counts
allocations, not bytes):

| case | old | new |
| --- | --- | --- |
| `Content-Length: 104857600`, then hang-up | 100 MB | 64 KB |
| same, one byte sent | 100 MB | 64 KB |
| chunk-size `5000000` (80 MB) + one byte | 80 MB | 64 KB |
| same as the first, `MaxRequestBodySize: -1` | 1 MB (the old flat step) | 64 KB |
| WebSocket frame header naming 10 MB − 1, 16 bytes | 10 MB | 70 KB |
| over-limit continuation (64 KB fragments, 100 KB limit) | 365 KB | 201 KB |
| `Response().Body()` of a 5-byte stream claiming 64 MB | 64 MB | ~1 KB |

### The fix

- **New `declared_length.go`** (diagram at the top):
  - `declaredReserveMax` = 64 KB, the most reserved up front.
  - `declaredGrowStep(have, left)` = `min(left, max(64 KB, have))`, the
    plan's rule: a buffer stays within about twice what has arrived.
  - `growExact(b, n)` allocates the step exactly (`make` + `copy`).
    `slices.Grow`, asked for twice the capacity, lands near 2.4×, because
    append steps up by 1.25 until the length fits.
  - `readFullGrow(r, dst, n)` reads exactly n bytes, growing that way. It
    keeps what arrived on an error, and maps a bare `io.EOF` after some
    bytes to `io.ErrUnexpectedEOF`, as `io.ReadFull` reports them.
- **`bufferBodyUpTo`** (`request_body.go`): the cap and no-cap branches are
  one rule now. It grows only when the free room is under `bodyMinRead`
  (512); otherwise it reads into the room there is, so the pooled buffer is
  used first and partial reads do not regrow it. Two changes beyond the
  plan, both found by the trickled-body cost test:
  - **A chunked body doubles** (`need = max(chunk, have)`). Its declared size
    is one chunk, and growing chunk by chunk (also the old behaviour) moved
    only by append's 1.25 steps: a trickled 2 MB body in 8 KB chunks cost
    11 MB of allocations.
  - **Between chunks it reads the next size line first.** That is the new
    `prepareRun`, split out of `readBodyRaw` (start the body, then
    `nextChunk`) and called by both. The room then fits the chunk that does
    come; before, a full buffer was doubled just to read the terminating
    `0` chunk (1.8 MB → 4.4 MB in the trace).
  - The `bodyGrowStep` comment ("with a cap, the declared length is within
    it and is reserved at once") is replaced by the reason it no longer
    holds (ground rule 6); `bodyMinRead`'s comment is updated.
- **`readFrame`** (`websocket.go`): payloads up to 64 KB are still one exact
  `make`; larger ones go through `readFullGrow`.
- **`ReadMessage`**: a continuation's size is checked before the append. The
  append used to come first, growing the buffer toward twice the limit only
  to find the message too large.
- **`materializeBody`** (`Response.go`): `readFullGrow` onto the response
  body (`slices` import dropped).

### How it was tuned (trace)

A temporary growth trace on the chunked trickle showed the two wastes
above: caps of 512 → 8192 → 18432 → 49152 → … → 1826816 → 4464640 for a
2 MB body. That is the 2.44× append steps, plus the last grow made only to
read the terminator. After `growExact`, `prepareRun` and chunked doubling,
both framings cost about 2× (4.13 MB sized, 4.19 MB chunked) and come out
the same with `-race`. Before those, `-race` (different read sizes) gave
10.6 MB and failed the cost test.

### Tests (`declared_length_test.go`)

- The reproductions above, including the no-cap case (bounds 512 KB for
  bodies, 256 KB for frames and materialize).
- `TestBodyBufferedWholeAcrossGrowthSizes`: 11 sizes across the boundaries
  (0, 1, 511, 512, 64 KB ± 1, 3×64 KB + 7, 1 MB + 3, 300 KB, 5), sized and
  chunked, in one write and trickled in 3001-byte writes, all on one
  keep-alive connection so the pooled buffer's leftover room is exercised;
  SHA-256 compared.
- `TestTrickledBodyGrowthCost`: 2 MB trickled, sized and in 8 KB chunks;
  allocations ≤ 3× the body.
- `TestLargeFramePayloadsReadWhole`: 64 KB ± 1, 2×64 KB + 5, 1 MB + 3,
  masked, plus one byte per socket read (`oneByteConn`).
- `TestOverLimitContinuationIsNotAppended`: least of five runs; 1009 close
  code checked.
- `TestMaterializedStreamSizeIsNotReservedUpFront`, `TestReadFullGrow`
  (incl. a source ending exactly on a growth step, and a `dst` with room
  beyond n, so the next frame's bytes are not taken).
- Ten deliberate breaks, each caught: reserving the declared length, `make`
  up front for frames, append before the check, materializing by the stated
  size, append's growth instead of `growExact`, chunked not doubling, no
  size-line read before sizing, `readFullGrow` reading past n, growing
  whenever free < want, and no `ErrUnexpectedEOF` mapping. The last two
  `readFullGrow` breaks needed the step-edge and roomy-`dst` cases, added
  after the first round missed them.

### Benchmarks

New `BenchmarkKeepAliveUpload` in `bench_test.go` (plain TCP; the handler
reads with `Body()`): 4 KB, 64 KB, 1 MB sized, 1 MB chunked in 16 KB chunks.
The new benchmark was copied into a worktree at `284150f` to build the old
binary; six interleaved runs, medians:

| benchmark | ns/op | cpu-ns/op | B/op | allocs |
| --- | --- | --- | --- | --- |
| Upload 4 KB | −0.3 % | −0.2 % | 64 → 64 | 4 → 4 |
| Upload 64 KB | +0.3 % | +0.2 % | 65 → 64 | 4 → 4 |
| Upload 1 MB | **+100 %** (106 → 212 µs) | **+60 %** | 1.06 → 2.04 MB | 5 → 9 |
| Upload 1 MB chunked | −36 % | −44 % | 5.2 → 2.1 MB | 87 → 77 |
| WSEcho text16 / text1K / binary64K / text16x64 | −0.6 / +0.3 / +0.4 / +0.6 % | n/a | same | same |

The 1 MB sized cost is the trade the plan accepted (memory follows arrived
bytes). On loopback the extra ~1 MB of allocation and copy is most of the
time; on a real link the megabyte itself takes milliseconds.

### Decisions made on the way (flagged to the user)

- **Kept the plan's 2× rule** for the 1 MB regression rather than
  quadrupling (3 allocations instead of 5, but up to ~4× the arrived bytes)
  or a larger first reservation (256 KB per stalled connection). Either
  would trade away the memory bound the plan chose. The docs point large
  uploads to `BodyReader()`, which never buffers.
- **`growExact` zeroes the whole new array** before copying, which append's
  growth would skip for the copied part. Chosen for exact sizes; the
  zeroing is memory-speed.
- **Chunked doubling and `prepareRun` go beyond the plan's fix**; without
  them chunked bodies stayed at 3.6–5.5× and the cost test was
  timing-dependent.

### Docs

- README, SKILL.md (Request Bodies: `Body()` grows with the bytes that
  arrive, v0.5.1+, about 2× for bodies over 64 KB, use `BodyReader()` for
  large uploads; WebSocket `SetMaxMessageSize` note).
- CLAUDE.md: a new `declared_length.go` entry, plus a WebSocket note
  (payloads > 64 KB via `readFullGrow`; continuation checked before append).
- `bench_test.go` header: the Upload variants.
- Plan: R-01 status, with numbers and what was not taken.

### Checks

`gofmt -l .` empty; `go vet ./...` and `GOOS=windows go vet ./...` pass;
`staticcheck ./...` clean; `go test -race ./...` passes (root 29.6 s,
`core/rtr`, `middleware/critical`, `middleware/stylus`).

### Looked at, not raised

- The proxy's `bufferBodyUpTo(256 KB)` path keeps working: the size-line
  read happens only while below the limit, and a lease's
  `proxyRequestBody` reads through `readBodyRaw`, which now calls the same
  `prepareRun`.
- A multipart form parsed off the connection, `BodyReader` and the drain
  read through caller-sized buffers and never sized by a declared length.

## Next

Closed: None. Declined: None. Raised: None.
Deferred: None. Promoted: None. Moved: None.
Updated: N-089 (R-01 done; Phase 1 complete). Full list:
`ai_docs/todo/next-list.md`.
