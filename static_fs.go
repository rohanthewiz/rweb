package rweb

// Static files from an fs.FS (an embed.FS above all), held in memory.
//
// StaticFiles reads a directory on disk per request, so an edit is served
// at once and its validators come from the file's mtime and size. A file
// system compiled into the binary is the other case: it cannot change
// while the server runs, and an embed.FS has no mtimes at all. StaticFS
// takes that as its premise and does the work once, at registration:
//
//	registration (once)                          request (each)
//	───────────────────────────────────────────  ─────────────────────────────────
//	walk fsys under the route's kept tokens      wildcard "js/app.js"
//	  each regular file → fsFile:                  → ".." and NUL refused, cleaned
//	    body     its bytes                         → files[name], else a directory's
//	    etag     "<sha-256, 128 bits, hex>"          Index, else SPAFallback, else 404
//	    gz, gzEtag  gzip copy, "<hash>-gzip"     pick the body:
//	      (compressible types, when it saves       gz when it exists, Accept-Encoding
//	       a tenth or more; in parallel)           admits gzip, and there is no Range
//	                                             Vary: Accept-Encoding when gz exists
//	                                             serveBody: 304 / 412 / 206 / 416 /
//	                                               200, the same code as StaticFiles
//
// The ETag is a hash of the content, not a time: an embed.FS has no mtime,
// and a hash also survives a rebuild unchanged, so a client's copy of a
// file that did not change stays good across releases.
//
// What it does not do: notice changes (a file system read from disk,
// os.DirFS say, is a snapshot; use StaticFiles for a directory being
// edited), or contain symlinks (os.DirFS follows a link out of its
// directory; an os.Root's FS() does not, and can be passed instead).

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/url"
	"path"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rohanthewiz/rweb/consts"
)

// fsFile is one file of a StaticFS route, read and prepared at
// registration. Nothing in it changes afterwards, so requests share it
// without locking; serveBody gets a fresh bytes.Reader over it each time.
type fsFile struct {
	body    []byte
	etag    string
	modTime time.Time // zero for an embed.FS: no Last-Modified then
	// gz is the gzip copy of body, nil when the type is not one that
	// compresses or the copy would not save a tenth of the size.
	gz     []byte
	gzEtag string
	// hdr are the file headers (Content-Type, Last-Modified, download
	// headers), worked out once here, as the file's name and time are
	// fixed: every response sets them as they are (P-01).
	hdr fileHeaders
}

// fsTree is what a StaticFS route serves: its files and directories, by
// slash path relative to the root of fsys ("js/app.js", "." for the root).
type fsTree struct {
	files map[string]*fsFile
	dirs  map[string]bool
}

// StaticFS serves the files of fsys under the URL prefix reqDir, as
// StaticFiles serves a directory: nbrOfTokensToStrip drops leading tokens
// of reqDir, and the rest is the path in fsys the prefix maps to.
//
//	//go:embed static
//	var staticFiles embed.FS
//
//	sub, _ := fs.Sub(staticFiles, "static")
//	s.StaticFS("/static/", sub, 1) // GET /static/js/app.js → static/js/app.js
//
// Every file is read into memory when the route is registered, and a gzip
// copy is made of each one that is text, SVG, WebAssembly or an
// uncompressed font, kept when it is at least a tenth smaller. A client
// whose Accept-Encoding admits gzip gets the copy (Content-Encoding: gzip,
// and Vary: Accept-Encoding on every response for that file). A request
// with a Range gets the file's own bytes, so a span means the same thing
// whichever body a client took first.
//
// The ETag is a hash of the file's content, and conditional requests (304,
// 412) and byte ranges (206, 416) are answered as for StaticFiles. An
// embed.FS has no modification times, so there is no Last-Modified, and
// If-Modified-Since is ignored for its files.
//
// For a file system that cannot change, an embed.FS, the usual pattern is
// a content hash in the URL, so the files can be cached for good: mount
// the route at "/static/v-<hash>/" with StaticFSWithOptions and
// CacheControl "public, max-age=31536000, immutable", and a new build's
// changed hash makes every client fetch the new files.
//
// A file system that is read from disk (os.DirFS) is read once too, so
// edits are not seen until the next start: for a directory being edited,
// use StaticFiles. A nil fsys, or one that cannot be read under the
// prefix, is logged and the route is not registered.
//
// Middleware that rewrites bodies sees the gzip copy when a client takes
// it, and must leave a response with a Content-Encoding alone (the
// critical package's middleware does, so a page served from here gets no
// critical CSS in a browser).
func (s *Server) StaticFS(reqDir string, fsys fs.FS, nbrOfTokensToStrip int) {
	s.staticFS(reqDir, fsys, nbrOfTokensToStrip, StaticOptions{}, nil)
}

// StaticFSWithOptions is StaticFS with StaticOptions: a Cache-Control
// header, an index file for directories, and a fallback file for a
// single-page app, as for StaticFilesWithOptions. A fallback that names
// no file in fsys is logged and the route is not registered (fsys cannot
// change, so it would never be found).
//
//	s.StaticFSWithOptions("/static/v-"+hash+"/", sub, 2, rweb.StaticOptions{
//		CacheControl: "public, max-age=31536000, immutable",
//	})
func (s *Server) StaticFSWithOptions(reqDir string, fsys fs.FS, nbrOfTokensToStrip int, opts StaticOptions) {
	s.staticFS(reqDir, fsys, nbrOfTokensToStrip, opts, nil)
}

// staticFS is the shared implementation of the Server's and the Group's
// StaticFS methods; wrap is as in staticFiles (a Group's middleware, nil
// for the Server).
func (s *Server) staticFS(reqDir string, fsys fs.FS, nbrOfTokensToStrip int, opts StaticOptions, wrap func(Handler) Handler) {
	if reqDir == "" {
		s.log.Error("rweb: StaticFS URL prefix is empty; route not registered")
		return
	}
	if fsys == nil {
		s.log.Error("rweb: StaticFS file system is nil; route not registered", "prefix", reqDir)
		return
	}
	// The same rule as staticFiles: Index is a file in the requested
	// directory, nothing more.
	if opts.Index != "" && (strings.ContainsAny(opts.Index, `/\`) || opts.Index == "." || opts.Index == "..") {
		s.log.Error("rweb: StaticFS index is not a plain file name; route not registered",
			"prefix", reqDir, "index", opts.Index)
		return
	}
	// fs.ValidPath is the fs.FS form of filepath.IsLocal: slash-separated,
	// relative, no "." or ".." elements.
	if opts.SPAFallback != "" && (!fs.ValidPath(opts.SPAFallback) || opts.SPAFallback == ".") {
		s.log.Error("rweb: StaticFS SPA fallback is not a path under the served directory; route not registered",
			"prefix", reqDir, "spaFallback", opts.SPAFallback)
		return
	}

	route := path.Join("/", reqDir, "*path")
	prefixRoute := path.Join("/", reqDir)

	// The tokens of reqDir kept after stripping name the directory in fsys
	// the prefix maps to, exactly as staticFiles keeps them for a
	// directory on disk ("/pub/img/", strip 1 → "img").
	tokens := strings.Split(strings.TrimPrefix(reqDir, "/"), "/")
	var kept []string
	if len(tokens) >= nbrOfTokensToStrip {
		kept = tokens[nbrOfTokensToStrip:]
	}
	base := path.Join(".", strings.Join(kept, "/")) // "." when all were stripped

	tree, err := loadFSTree(fsys, base)
	if err != nil {
		s.log.Error("rweb: StaticFS cannot read the file system; route not registered",
			"prefix", reqDir, "dir", base, "error", err)
		return
	}
	var fallback string
	if opts.SPAFallback != "" {
		fallback = path.Join(base, opts.SPAFallback)
		if tree.files[fallback] == nil {
			s.log.Error("rweb: StaticFS SPA fallback names no file; route not registered",
				"prefix", reqDir, "spaFallback", opts.SPAFallback)
			return
		}
	}
	if s.options.Debug {
		var size, gzSize int
		for _, f := range tree.files {
			size += len(f.body)
			gzSize += len(f.gz)
		}
		s.log.Debug("rweb: static FS route", "route", route, "files", len(tree.files),
			"bytes", size, "gzipBytes", gzSize)
	}

	var fileHandler Handler = func(ctx Context) error {
		// The same refusals as staticFiles, for the same reasons: a raw
		// path that does not decode is a 404, never a file named "%zz",
		// and the param, decoded once already, is not decoded again.
		if rawPath := ctx.Request().Path(); strings.IndexByte(rawPath, '%') >= 0 {
			if _, err := url.PathUnescape(rawPath); err != nil {
				ctx.SetStatus(consts.StatusNotFound)
				return nil
			}
		}
		decoded := ctx.Request().Param("path")
		// Only names found by the walk can be served, so nothing outside
		// base is reachable whatever the path says. ".." is still refused
		// rather than resolved, as staticFiles does, so the two kinds of
		// route answer such a request alike (404, whatever is there).
		if strings.ContainsRune(decoded, 0) || slices.Contains(strings.Split(decoded, "/"), "..") {
			ctx.SetStatus(consts.StatusNotFound)
			return nil
		}
		// path.Join cleans: "a//b" names "a/b", as filepath.Join makes it
		// on disk, and an empty wildcard (the prefix route) names base.
		name := path.Join(base, decoded)

		// What is served, in the order staticFiles uses:
		//
		//	the named file ── a directory ──► its Index file (when set)
		//	      │                                 │
		//	      └── missing (or dir, no index) ◄──┘ missing
		//	                 │
		//	                 ▼
		//	      SPAFallback (when set) ── missing ──► 404
		served, servedName := tree.files[name], path.Base(name)
		if served == nil && opts.Index != "" && tree.dirs[name] {
			served, servedName = tree.files[path.Join(name, opts.Index)], opts.Index
		}
		if served == nil && fallback != "" {
			served, servedName = tree.files[fallback], path.Base(fallback)
		}
		if served == nil {
			ctx.SetStatus(consts.StatusNotFound)
			return nil
		}
		return serveFSFile(ctx, served, servedName, opts.CacheControl)
	}

	if wrap != nil {
		fileHandler = wrap(fileHandler)
	}
	s.Get(route, fileHandler)
	// As in staticFiles: the wildcard never matches an empty remainder, so
	// the prefix itself is a route of its own when there is something to
	// serve there.
	if opts.Index != "" || opts.SPAFallback != "" {
		s.Get(prefixRoute, fileHandler)
	}
}

// serveFSFile picks the body of f to send and hands it to serveBody.
//
// The body goes to serveBody as data, not as a reader: a small file then
// goes out in the header block's Write, and none costs a reader per
// request (sendFileBytes). It used to be a bytes.NewReader of the file,
// made and then dropped for a second one of the gzip copy, and passed to
// Stream, which kept the header block on a Write of its own.
func serveFSFile(ctx Context, f *fsFile, name, cacheControl string) error {
	body := fileBody{data: f.body, size: int64(len(f.body)), modTime: f.modTime, etag: f.etag, hdr: &f.hdr}
	if f.gz != nil {
		// Set before serveBody, so a 304 carries it too: a cache must
		// know that the next client's Accept-Encoding may get it a
		// different body (RFC 9110 §12.5.5). Added, not set, so a Vary a
		// middleware put there first (Origin, for CORS) stays.
		ctx.Response().AddHeader(consts.HeaderVary, consts.HeaderAcceptEncoding)
		req := ctx.Request()
		// A Range (on a GET; serveBody ignores one on a HEAD) asks for
		// the file's own bytes, so the copy is not offered then; see
		// fileBody.encoding.
		ranged := req.Method() == consts.MethodGet && req.Header(consts.HeaderRange) != ""
		if !ranged && acceptsGzip(req.Header(consts.HeaderAcceptEncoding)) {
			body.data, body.size, body.etag, body.encoding = f.gz, int64(len(f.gz)), f.gzEtag, "gzip"
		}
	}
	return serveBody(ctx, body, name, cacheControl)
}

// acceptsGzip reports whether an Accept-Encoding value admits gzip (RFC
// 9110 §12.5.3): gzip (or its old alias x-gzip) listed with a q above
// zero, or, when it is not listed, "*" with a q above zero. "gzip;q=0"
// refuses it whatever "*" says. An absent or empty header admits only the
// file's own bytes: the RFC lets a server pick any coding then, but a
// client that sends nothing is more often a script or a test than a
// browser, and gets what it would get from StaticFiles.
//
// A malformed q is taken as 0, so a header that cannot be read never gets
// a body its sender might not decode.
func acceptsGzip(header string) bool {
	star := false
	for item := range strings.SplitSeq(header, ",") {
		coding, params, _ := strings.Cut(item, ";")
		coding = strings.TrimSpace(coding)
		q := 1.0
		for p := range strings.SplitSeq(params, ";") {
			k, v, ok := strings.Cut(p, "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
				continue
			}
			f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			if err != nil || f < 0 || f > 1 {
				f = 0
			}
			q = f
		}
		switch {
		case strings.EqualFold(coding, "gzip"), strings.EqualFold(coding, "x-gzip"):
			return q > 0
		case coding == "*":
			star = q > 0
		}
	}
	return star
}

// loadFSTree reads every regular file of fsys under base into memory, with
// its content-hash ETag and, where it pays, a gzip copy.
//
// Directories are recorded (for Index) and walked into; anything that is
// neither a regular file nor a directory once links are followed (a
// device, a socket, a link to nothing) is skipped. fs.WalkDir does not
// follow a link to a directory, so a linked directory is not served; a
// linked file is, as the file it names.
//
// The gzip copies are made on GOMAXPROCS goroutines: compressing is the
// whole cost of the load (about 60 ms on one core for 3.3 MB of
// JavaScript), and the files are independent.
func loadFSTree(fsys fs.FS, base string) (*fsTree, error) {
	tree := &fsTree{files: map[string]*fsFile{}, dirs: map[string]bool{}}
	err := fs.WalkDir(fsys, base, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			tree.dirs[name] = true
			return nil
		}
		info, err := fs.Stat(fsys, name) // follows a link, unlike d.Info
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		tree.files[name] = &fsFile{body: b, etag: contentETag(b, ""), modTime: info.ModTime(),
			hdr: newFileHeaders(path.Base(name), info.ModTime())}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Each goroutine writes only the fsFile it took, and Wait orders every
	// write before the tree is handed to the route's handler.
	var wg sync.WaitGroup
	sem := make(chan struct{}, runtime.GOMAXPROCS(0))
	for name, f := range tree.files {
		if !compressible(name) {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			if gz := gzipBytes(f.body); len(gz) <= len(f.body)-len(f.body)/10 {
				f.gz, f.gzEtag = gz, variantETag(f.etag, "-gzip")
			}
		}()
	}
	wg.Wait()
	return tree, nil
}

// compressible reports whether a file's type is one gzip shrinks: text
// (HTML, CSS, JavaScript, JSON, SVG, XML and the rest of fileType's text
// types, or any text/* the mime table knows), WebAssembly, and the font
// and image formats that are not compressed already. PNG, JPEG, WOFF2,
// archives and media are, and are not tried.
func compressible(name string) bool {
	mimeType, text, _ := fileType(name)
	if text || strings.HasPrefix(mimeType, "text/") {
		return true
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".wasm", ".ttf", ".otf", ".ico", ".bmp":
		return true
	}
	return false
}

// gzipBytes compresses b at gzip's default level. The best level saves
// about a tenth of a percent more on JavaScript for a fifth more time, and
// the copy is made at every start.
func gzipBytes(b []byte) []byte {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	// Writes to a bytes.Buffer do not fail.
	_, _ = w.Write(b)
	_ = w.Close()
	return buf.Bytes()
}

// contentETag is a strong entity tag from a hash of b: 128 bits of its
// SHA-256 in hex, quoted, with suffix inside the quotes ("-gzip" for the
// compressed copy, whose tag must differ from the file's own). 128 bits
// make a collision between two versions of a file nothing to plan for.
func contentETag(b []byte, suffix string) string {
	sum := sha256.Sum256(b)
	return `"` + hex.EncodeToString(sum[:16]) + suffix + `"`
}

// variantETag is contentETag(b, suffix) from contentETag(b, ""), the tag
// the file already has: the suffix goes inside the closing quote. The gzip
// copy's tag is made this way, so the file is hashed once, not once more
// for each copy.
func variantETag(etag, suffix string) string {
	return etag[:len(etag)-1] + suffix + `"`
}
