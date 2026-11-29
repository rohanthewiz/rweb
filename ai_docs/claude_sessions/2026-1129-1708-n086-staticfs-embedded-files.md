# N-086: StaticFS — files from an embed.FS, gzipped once, content-hash ETags

Date: 2026-11-29 · Branch: `master` · Start `acebcbd` (v0.3.0) → end `a05137f` (+ this doc), tagged v0.4.0
Run: from a SketchIt session working its N-117 ("the binary runs only from
the repo directory"). Asked where the embedded-file handler should live, the
user chose `StaticFS` in rweb, with a release, over a handler inside SketchIt.

## Done

### Why

Every static route read a directory relative to the working directory (or an
absolute one), so an app that embeds its assets had nothing to serve them
with. SketchIt wanted three things from one route: serve `//go:embed static`,
gzip once at startup (3.3 MB of JavaScript → 0.95 MB), and serve under a
content-hash path as `immutable`.

### Code

- **New `static_fs.go`** (diagram at the top): `StaticFS` /
  `StaticFSWithOptions` on Server and Group (`Group.go`). The `StaticFiles`
  arguments with an `fs.FS` for the directory, and the same `StaticOptions`
  (CacheControl, Index, SPAFallback).
  - `loadFSTree` walks the FS under the route's kept tokens and reads every
    regular file into an `fsFile` at registration: body, ETag
    `"<128 bits of SHA-256, hex>"`, mod time when the FS has one, and a gzip
    copy (`"<hash>-gzip"`) when `compressible` and it saves a tenth or more.
    Compression runs on GOMAXPROCS goroutines (sequentially it is ~60 ms for
    SketchIt's 3.3 MB). A snapshot: never re-read, documented, with
    `StaticFiles` named for a directory being edited.
  - A request picks the copy when `acceptsGzip(Accept-Encoding)` (q-values;
    `gzip;q=0` refuses whatever `*` says; a malformed q is 0; no header =
    identity) and there is no Range on a GET. `Vary: Accept-Encoding` is
    *added*, not set, on every response for a file with a copy, so a CORS
    `Vary: Origin` stays.
  - The SPA fallback is checked at registration (the FS cannot change, so a
    fallback naming no file is refused, logged). Lookups are map lookups in
    the snapshot, so nothing outside the walked tree is reachable; `..`, NUL
    and bad escapes are still refused (404) as in `staticFiles`.
- **`file_serve.go`**: `serveFile` now wraps `serveBody`, which takes a
  `fileBody` (any `io.ReadSeeker`, size, mod time, ETag, Content-Encoding).
  An encoded body is never ranged and gets no `Accept-Ranges` (its
  Content-Length is the encoded size).
- **Fixed on the way**: `checkPreconditions` compared `If-Modified-Since`
  with a zero mod time, which is a 304 for any date. Date conditions are now
  ignored when the mod time is zero (RFC 9110 §13.1.3-4). Reachable before
  only through a disk file with a zero mtime; with embed.FS it is every file.
- **`send.go`**: `fileType` (extension → media type, text, download) split out
  of `setFileHeaders`, unchanged, so `compressible` uses the same table.
- **`middleware/critical`**: a response with a `Content-Encoding` passes
  through untouched. Consequence, documented in both places: a StaticFS page
  reaches a browser (which takes gzip) without inlined critical CSS.

### Decisions

- Gzip is on for StaticFS, not an option: the files are in memory anyway,
  the copy is made once, and a client that doesn't ask for it gets the
  file's own bytes.
- Default gzip level: the best level saved 0.1 % more on SketchIt's
  JavaScript for ~20 % more time, at every start.
- A Range gets the identity body rather than a span of the gzip bytes, so a
  span means the same thing whichever body a client took first.
- The content hash for a versioned path is the app's to compute (SketchIt
  does, over its tree); rweb only serves what it is given under the prefix.

### Tests

`static_fs_test.go`: negotiation and both ETags; 304 per body and not across
them; If-Modified-Since ignored without a mod time; Range → 206 of the file's
own bytes from a client taking gzip; PNG and a 2-byte file get no copy and no
Vary; a middleware's Vary kept; `acceptsGzip` table; Index, SPAFallback, a
strip-0 mount, refusals; registration refusals (nil FS, empty prefix, bad
Index/SPAFallback, fallback naming no file, missing directory); Group
middleware; a real `embed.FS` (README.md); an `os.DirFS` snapshot with
Last-Modified and IMS; tcp and tls keep-alive with gzip, identity and HEAD
lengths; `serveBody` never ranging an encoded body. Critical: a gzipped
StaticFS page passes untouched (strong ETag kept), the plain one is inlined.

Eight deliberate breaks, each caught: gzip offered with a Range, no Vary,
date conditions on a zero mod time, the copy kept when it doesn't pay, q
ignored, the copy sharing the identity tag, compressing every type, and the
range guard in `serveBody`.

### Commits

- `a05137f` StaticFS: serve an fs.FS from memory, gzipped once, content-hash ETags (N-086)
- this doc + next-list; tag v0.4.0

## Next

Closed: N-086. Declined: None. Raised: None.
Deferred: None. Promoted: None. Moved: None.
Updated: None. Full list: `ai_docs/todo/next-list.md`.
