# P-04 (N-089): chunk sizes formatted with no allocation

Session id: `4cf922d6-7c46-4130-ac0c-6c33eaeec981`

Date: 2026-12-17 · Branch: `master` · Start `0eeb0a5` (P-01) → end: one commit
Run: continuing "pls complete the plan" (`ai_docs/plans/neon-relia-perf.md`),
Phase 4, item 2, wrapped on its own as the user asked.

## Done

- **Fix:** `writeChunkedBody`'s `writeChunk` (Server.go) formats the chunk
  size with `strconv.AppendInt(hexBuf[:0], n, 16)` into a
  `var hexBuf [16]byte` on the stack, and then copies it in front of the
  CRLF.
  - `strconv.FormatInt(n, 16)` allocated a string per chunk: its
    no-allocation path is for base 10 only.
  - A comment explains this and points at how Content-Length is written
    (N-070).
- **Test:** `TestChunkedBodyAllocations` (stream_body_test.go) sends a body
  of 3×32 KB + 96 bytes (four chunks) through `writeChunkedBody`.
  - It decodes the bytes with `httputil.NewChunkedReader`.
  - It uses `testing.AllocsPerRun` and wants 0. Before the fix it measured
    4.
- **Breaks:** both caught.
  - `FormatInt` → 4 allocations.
  - Base-10 sizes → malformed chunked encoding in the stream tests.
- **Benchmark:** the plan exempts this item from the 5% rule and asks only
  for no regression. Medians of 8 interleaved rounds against `0eeb0a5`:
  - Chunked: −2.6 % ns / −0.8 % CPU, 6 → 5 allocs.
  - ChunkedTLS: −1.3 % / −0.8 %, 8 → 7.
- **Docs:** CLAUDE.md (response head bullet), the plan's P-04 status, N-089.
  No app-visible change, so README and SKILL are untouched.
- **Checks:** gofmt, `go vet ./...`, `GOOS=windows go vet ./...`,
  staticcheck and `go test -race ./...` are all clean.

## Next

Closed: None. Declined: None. Raised: None.
Deferred: None. Promoted: None. Moved: None.
Updated: N-089 (P-04 done; Phase 4 now P-05). Full list:
`ai_docs/todo/next-list.md`.
