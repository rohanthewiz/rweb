# P-01 (N-089): StaticFS sent from memory, headers once per file, cached Date

Session id: `4cf922d6-7c46-4130-ac0c-6c33eaeec981`

Date: 2026-12-17 · Branch: `master` · Start `b86ee00` (R-08) → end: one
commit (code + tests + benchmark + docs + plan status + next-list + this doc)
Run: continuing "pls complete the plan" (`ai_docs/plans/neon-relia-perf.md`).
First item of Phase 4, wrapped on its own as the user asked.

## Done

### What changed

- **Cached Date value** (http.go): `dateLine` gains `value`, formatted with
  the line once a second. `currentDate(now)` is the old body of
  `appendDateLine`, which now inlines around it. The new
  `cachedDateValue(now)` serves `fileHeaders.set` and `serveBody`'s 304,
  which used to call `time.Now().UTC().Format` on every response.
- **File headers once per file** (send.go): `setFileHeaders` is now
  `newFileHeaders(name, modTime)` → `fileHeaders{contentType, lastModified,
  download, disposition, xFilename}` plus `(*fileHeaders).set(ctx)`. Its
  comments moved along with the code. StaticFS stores them in `fsFile.hdr`
  at load. `servedName` is always the base name of the served file's own
  path (Index and SPA fallback included), so headers computed per file are
  the same ones.
- **One hash per file** (static_fs.go): `variantETag(etag, "-gzip")` gives
  the same string as `contentETag(body, "-gzip")`.
- **In-memory body** (file_serve.go):
  - `fileBody.data` and `fileBody.hdr` are new. A range is a slice of
    `data`.
  - `sendFileBytes`: when `len(body)+len(b) <= coalesceBodyMax`, it drops a
    pending stream and appends a **copy** to the pooled `res.body`. It never
    aliases: `Clean` truncates and reuses that buffer, and middleware may
    rewrite it in place.
  - Above the cap, `setBodyStream(&memoryStream{b})`.
- **`memoryStream`** goes beyond the plan. `writeBodyStream` writes it in
  one Write straight from the slice. Under a write timeout,
  `deadlineWriter.Write` already slices by `writeSlice`.
  - Found from the benchmark: the 53 KB JS cost 33,000 B/op before and
    after the first cut.
  - Cause: a `bytes.Reader` through `Stream` → `io.CopyN` → its
    `LimitedReader` hides `WriterTo`, and `TCPConn.ReadFrom` has no file to
    sendfile. So `io.Copy` allocated a buffer of up to 32 KB per response,
    and sent 32 KB Writes.

### Tests

All failed before unless noted.

- `TestStaticFSSmallFileOneWrite` (write_coalesce_test.go), run with and
  without `WriteTimeout`.
  - Small bodies: gzip, identity and range went from 2 Writes to 1.
  - HEAD and 304: one Write, unchanged (guards).
  - The 80 KB file: `[head 32768 32768 16384]` → `[head 81920]`.
  - HEAD of the 80 KB file: a guard.
- `TestStaticFSBodyNotShared` (guard): middleware scribbles over the body,
  for a small and a large file. Its data is counted lines, so a reader that
  dropped or repeated a piece would show.
- `TestSendFileBytesReplacesPendingStream`.
- `TestCachedDateValue` (response_head_test.go): value, 0 allocations, the
  same entry as the line, parses as an HTTP date.

### Benchmark

New `BenchmarkKeepAliveStaticFS` (static_fs_bench_test.go):
- CSS 7.5 KB, gzip 1.3 KB; JS 53 KB, gzip 3 KB;
- gzip, identity and 304, plain and TLS;
- `readFirstResponse` in bench_test.go accepts a 304.

Medians of 8 interleaved rounds against `old.test` (built at `b86ee00`
with the same benchmark code), load average 8–15:

| case | plain ns / cpu | TLS ns / cpu | B/op | allocs |
| --- | --- | --- | --- | --- |
| css-gzip | −17.5 % / −9.5 % | −7.5 % / −8.1 % | 1592 → 120 | 15 → 8 |
| css | −19.3 % / −15.8 % | −15.5 % / −13.4 % | 8432 → 96 | 13 → 7 |
| js-gzip | −15.9 % / −9.7 % | −9.8 % / −14.1 % | 3376 → 104 | 15 → 8 |
| js 53 KB | −16.9 % / −28.0 % | −7.0 % / −18.7 % | 33000 → 104 | 13 → 8 |
| css-304 | −4.4 % / −5.5 % | +0.4 % / −1.0 % | 240 → 160 | 10 → 8 |

- Hello, Browser and Chunked (plain and TLS) are within ±3 %, with the
  same allocations.
- A first 6-round run under a load average of 30–137 was discarded: the TLS
  rows swung ±14 % both ways. The load came from opendirectoryd, a Jamf
  installer, endpoint security and WindowServer. They aren't mine, and I
  left them alone.

### Breaks

14 deliberate breaks:
- alias instead of copy;
- the range start ignored;
- no in-memory path;
- the gzip tag without its suffix;
- the date value as the whole line;
- no charset;
- no Last-Modified;
- the download headers dropped;
- the pending stream not dropped;
- no `memoryStream` case;
- `Read` not advancing;
- the large body through `bytes.Reader`;
- a short `memoryStream` write;
- (the large-path breaks, run separately).

All are caught once `TestSendFileBytesReplacesPendingStream` was added
after the pending-stream break slipped through.

### Docs and checks

- **Docs:**
  - README and SKILL: StaticFS "sent from memory".
  - CLAUDE.md: the StaticFS bullet, the file-serving core and the response
    head.
  - The plan's P-01 status and N-089.
- **Checks:** `gofmt -l .` empty. `go vet ./...` and `GOOS=windows go vet
  ./...` pass. staticcheck 2026.2.2 is clean. `go test -race ./...` passes.

## Next

Closed: None. Declined: None. Raised: None.
Deferred: None. Promoted: None. Moved: None.
Updated: N-089 (P-01 done; Phase 4 now P-04, P-05). Full list:
`ai_docs/todo/next-list.md`.
