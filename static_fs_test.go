package rweb

// Tests for StaticFS: files from an fs.FS held in memory, content-hash
// ETags, a gzip copy offered by Accept-Encoding, ranges on the file's own
// bytes, the StaticOptions it shares with StaticFiles, and the refusals at
// registration.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"embed"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/rohanthewiz/rweb/consts"
)

// The package's README, as an embed.FS: a real one, whose files have no
// modification time. Markdown is text, so it gets a gzip copy.
//
//go:embed README.md
var embeddedReadme embed.FS

// fsFixture is a small site: a JavaScript file that compresses well, a
// PNG (random bytes, never compressed), a text file too short to gain from
// gzip, and pages for Index and SPAFallback.
func fsFixture(t *testing.T) (fstest.MapFS, []byte) {
	t.Helper()
	js := []byte(strings.Repeat("export const answer = 42; // a line that repeats\n", 200))
	png := make([]byte, 4096)
	if _, err := rand.Read(png); err != nil {
		t.Fatal(err)
	}
	return fstest.MapFS{
		"js/app.js":       {Data: js},
		"img/logo.png":    {Data: png},
		"tiny.txt":        {Data: []byte("hi")},
		"index.html":      {Data: []byte("root index")},
		"docs/index.html": {Data: []byte("docs index")},
		"docs/guide.html": {Data: []byte("guide")},
		"empty":           {Mode: fs.ModeDir},
	}, js
}

// gunzip decodes a gzip body, failing the test when it is not one.
func gunzip(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("body is not gzip: %v", err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gzip body does not decode: %v", err)
	}
	return out
}

func TestStaticFSServesAndNegotiatesGzip(t *testing.T) {
	fsys, js := fsFixture(t)
	s := NewServer()
	s.StaticFSWithOptions("/static/", fsys, 1, StaticOptions{CacheControl: "public, max-age=31536000, immutable"})
	const path = "/static/js/app.js"

	// No Accept-Encoding: the file's own bytes, with a content-hash tag
	// and the Vary that says another client may get the copy.
	plain := staticGet(s, "GET", path)
	if plain.Status() != 200 || !bytes.Equal(plain.Body(), js) {
		t.Fatalf("GET = %d, %d bytes; want 200, the file", plain.Status(), len(plain.Body()))
	}
	if got := plain.Header("Content-Type"); got != consts.MIMEJavaScript+"; "+consts.CharsetUTF8 {
		t.Errorf("Content-Type = %q", got)
	}
	if plain.Header("Content-Encoding") != "" || plain.Header("Vary") != "Accept-Encoding" ||
		plain.Header("Accept-Ranges") != "bytes" || plain.Header("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Errorf("identity headers: Content-Encoding %q, Vary %q, Accept-Ranges %q, Cache-Control %q",
			plain.Header("Content-Encoding"), plain.Header("Vary"), plain.Header("Accept-Ranges"), plain.Header("Cache-Control"))
	}
	if plain.Header("Last-Modified") != "" {
		t.Errorf("Last-Modified = %q for a file with no mod time", plain.Header("Last-Modified"))
	}
	wantTag := contentETag(js, "")
	if plain.Header("ETag") != wantTag || len(wantTag) != 34 {
		t.Errorf("ETag = %q, want %q (32 hex digits, quoted)", plain.Header("ETag"), wantTag)
	}

	// A browser's header: the gzip copy, decoding to the file, with a tag
	// of its own and no Accept-Ranges.
	zipped := staticGet(s, "GET", path, "Accept-Encoding", "gzip, deflate, br, zstd")
	if zipped.Status() != 200 || zipped.Header("Content-Encoding") != "gzip" {
		t.Fatalf("GET with gzip = %d, Content-Encoding %q; want 200, gzip", zipped.Status(), zipped.Header("Content-Encoding"))
	}
	if got := gunzip(t, zipped.Body()); !bytes.Equal(got, js) {
		t.Errorf("gzip body decodes to %d bytes, want the file's %d", len(got), len(js))
	}
	if len(zipped.Body()) >= len(js)/2 {
		t.Errorf("gzip body is %d bytes for a %d-byte file that repeats one line", len(zipped.Body()), len(js))
	}
	gzTag := zipped.Header("ETag")
	if gzTag == wantTag || gzTag != contentETag(js, "-gzip") {
		t.Errorf("gzip ETag = %q; want %q, not the identity tag", gzTag, contentETag(js, "-gzip"))
	}
	if zipped.Header("Vary") != "Accept-Encoding" || zipped.Header("Accept-Ranges") != "" {
		t.Errorf("gzip headers: Vary %q, Accept-Ranges %q; want Accept-Encoding, none", zipped.Header("Vary"), zipped.Header("Accept-Ranges"))
	}

	// Revalidation: each body's tag gets a 304 for the request that would
	// get that body, and only for it.
	if r := staticGet(s, "GET", path, "Accept-Encoding", "gzip", "If-None-Match", gzTag); r.Status() != 304 ||
		r.Header("ETag") != gzTag || r.Header("Vary") != "Accept-Encoding" || r.Header("Cache-Control") == "" {
		t.Errorf("revalidate gzip = %d, ETag %q, Vary %q, Cache-Control %q; want 304 with all three",
			r.Status(), r.Header("ETag"), r.Header("Vary"), r.Header("Cache-Control"))
	}
	if r := staticGet(s, "GET", path, "If-None-Match", wantTag); r.Status() != 304 {
		t.Errorf("revalidate identity = %d, want 304", r.Status())
	}
	if r := staticGet(s, "GET", path, "Accept-Encoding", "gzip", "If-None-Match", wantTag); r.Status() != 200 ||
		r.Header("Content-Encoding") != "gzip" {
		t.Errorf("identity tag, gzip accepted = %d %q; want 200 gzip (another body)", r.Status(), r.Header("Content-Encoding"))
	}
	// No mod time, so a date condition is ignored rather than compared
	// with the zero time (which would make every one a 304).
	future := time.Now().Add(time.Hour).UTC().Format(http.TimeFormat)
	if r := staticGet(s, "GET", path, "If-Modified-Since", future); r.Status() != 200 {
		t.Errorf("If-Modified-Since without a mod time = %d, want 200", r.Status())
	}

	// A Range gets the file's own bytes, even from a client taking gzip.
	part := staticGet(s, "GET", path, "Accept-Encoding", "gzip", "Range", "bytes=0-9")
	if part.Status() != 206 || !bytes.Equal(part.Body(), js[:10]) || part.Header("Content-Encoding") != "" ||
		part.Header("Content-Range") != "bytes 0-9/"+strconv.Itoa(len(js)) {
		t.Errorf("range = %d %q, Content-Encoding %q, Content-Range %q; want 206 of the file",
			part.Status(), part.Body(), part.Header("Content-Encoding"), part.Header("Content-Range"))
	}

	// A PNG is not tried, and a file gzip cannot shrink by a tenth keeps
	// only its own bytes: no Vary for either.
	for _, p := range []string{"/static/img/logo.png", "/static/tiny.txt"} {
		r := staticGet(s, "GET", p, "Accept-Encoding", "gzip")
		if r.Status() != 200 || r.Header("Content-Encoding") != "" || r.Header("Vary") != "" {
			t.Errorf("GET %s = %d, Content-Encoding %q, Vary %q; want 200 and neither", p, r.Status(), r.Header("Content-Encoding"), r.Header("Vary"))
		}
	}
	expectGet(t, s, "/static/tiny.txt", 200, "hi")
	expectGet(t, s, "/static/nope.js", 404, "")
}

// A Vary a middleware set first is kept beside the one StaticFS adds.
func TestStaticFSKeepsOtherVary(t *testing.T) {
	fsys, _ := fsFixture(t)
	s := NewServer()
	s.Use(func(ctx Context) error {
		ctx.Response().AddHeader("Vary", "Origin")
		return ctx.Next()
	})
	s.StaticFS("/static/", fsys, 1)
	res := s.Request(consts.MethodGet, "/static/js/app.js", nil, nil).(*response)
	var vary []string
	for _, h := range res.headers {
		if strings.EqualFold(h.Key, "Vary") {
			vary = append(vary, h.Value)
		}
	}
	if strings.Join(vary, ",") != "Origin,Accept-Encoding" {
		t.Errorf("Vary lines = %q, want Origin then Accept-Encoding", vary)
	}
}

func TestAcceptsGzip(t *testing.T) {
	for h, want := range map[string]bool{
		"":                      false, // no preference: the file's own bytes
		"gzip":                  true,
		"GZIP":                  true,
		"x-gzip":                true,
		"deflate, gzip;q=0.5":   true,
		"gzip;q=0":              false,
		"gzip; q=0.000":         false,
		"gzip;q=0, *":           false, // listed and refused, whatever * says
		"*":                     true,
		"*;q=0":                 false,
		"identity":              false,
		"br, zstd":              false,
		"gzip;q=nope":           false, // an unreadable q counts as 0
		"gzip;q=2":              false,
		" gzip ;level=1; q=1 ":  true,
		"deflate;q=1, gzip;q=1": true,
	} {
		if got := acceptsGzip(h); got != want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", h, got, want)
		}
	}
}

func TestStaticFSIndexFallbackAndRefusals(t *testing.T) {
	fsys, _ := fsFixture(t)
	s := NewServer()
	s.StaticFSWithOptions("/site/", fsys, 1, StaticOptions{Index: "index.html"})
	s.StaticFSWithOptions("/app/", fsys, 1, StaticOptions{SPAFallback: "index.html", CacheControl: "no-cache"})
	s.StaticFS("/plain/", fsys, 1)
	// strip 0: the prefix token is a directory in the file system.
	s.StaticFS("/docs/", fsys, 0)

	expectGet(t, s, "/site/docs", 200, "docs index")
	expectGet(t, s, "/site", 200, "root index")
	expectGet(t, s, "/site/", 200, "root index")
	expectGet(t, s, "/site/docs/guide.html", 200, "guide")
	expectGet(t, s, "/site//docs//guide.html", 200, "guide") // cleaned, as on disk
	expectGet(t, s, "/site/empty", 404, "")                  // a directory with no index

	res := expectGet(t, s, "/app/users/42", 200, "root index")
	if res.Header("Content-Type") != consts.MIMEHTMLUTF8 || res.Header("Cache-Control") != "no-cache" {
		t.Errorf("fallback headers: Content-Type %q, Cache-Control %q", res.Header("Content-Type"), res.Header("Cache-Control"))
	}
	expectGet(t, s, "/app/docs/guide.html", 200, "guide")
	expectGet(t, s, "/app", 200, "root index")

	expectGet(t, s, "/plain/docs", 404, "") // a directory, and no Index
	expectGet(t, s, "/docs/guide.html", 200, "guide")
	expectGet(t, s, "/docs/index.html", 200, "docs index")

	// Refusals are 404s, never the fallback.
	for _, p := range []string{"/app/%2e%2e/index.html", "/app/%zz", "/app/a%00b", "/site/docs/../index.html"} {
		expectGet(t, s, p, 404, "")
	}
}

func TestStaticFSRefusedAtRegistration(t *testing.T) {
	fsys, _ := fsFixture(t)
	s := NewServer()
	s.StaticFS("/nil/", nil, 1)
	s.StaticFS("", fsys, 0)
	s.StaticFSWithOptions("/a/", fsys, 1, StaticOptions{Index: "docs/index.html"})
	s.StaticFSWithOptions("/b/", fsys, 1, StaticOptions{Index: ".."})
	s.StaticFSWithOptions("/c/", fsys, 1, StaticOptions{SPAFallback: "../index.html"})
	s.StaticFSWithOptions("/d/", fsys, 1, StaticOptions{SPAFallback: "/index.html"})
	s.StaticFSWithOptions("/e/", fsys, 1, StaticOptions{SPAFallback: "missing.html"})
	s.StaticFS("/nope/", fsys, 0) // no "nope" directory in fsys
	for _, p := range []string{"/nil/index.html", "/a/index.html", "/b/index.html", "/c/index.html",
		"/d/index.html", "/e/index.html", "/nope/index.html"} {
		expectGet(t, s, p, 404, "") // the route was not registered at all
	}
}

func TestGroupStaticFS(t *testing.T) {
	fsys, _ := fsFixture(t)
	s := NewServer()
	g := s.Group("/g")
	var hits int
	g.Use(func(ctx Context) error { hits++; return ctx.Next() })
	g.StaticFS("/files/", fsys, 2)
	g.StaticFSWithOptions("/site/", fsys, 2, StaticOptions{Index: "index.html"})

	expectGet(t, s, "/g/files/docs/guide.html", 200, "guide")
	expectGet(t, s, "/g/site", 200, "root index")
	if hits != 2 {
		t.Errorf("group middleware ran %d times, want 2", hits)
	}
}

// A real embed.FS: its files have no mod time, so no Last-Modified, and
// the hash tag is all there is to revalidate with.
func TestStaticFSEmbed(t *testing.T) {
	src, err := embeddedReadme.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer()
	s.StaticFS("/src/", embeddedReadme, 1)
	res := staticGet(s, "GET", "/src/README.md", "Accept-Encoding", "gzip")
	if res.Status() != 200 || res.Header("Content-Encoding") != "gzip" || !bytes.Equal(gunzip(t, res.Body()), src) {
		t.Fatalf("GET = %d, Content-Encoding %q; want 200, the README gzipped", res.Status(), res.Header("Content-Encoding"))
	}
	if res.Header("Last-Modified") != "" {
		t.Errorf("Last-Modified = %q from an embed.FS", res.Header("Last-Modified"))
	}
	if r := staticGet(s, "GET", "/src/README.md", "Accept-Encoding", "gzip", "If-None-Match", res.Header("ETag")); r.Status() != 304 {
		t.Errorf("revalidation = %d, want 304", r.Status())
	}
}

// A file system with mod times (os.DirFS) gets Last-Modified, and dates
// are compared as for StaticFiles. It is read once: an edit after
// registration is not seen.
func TestStaticFSDirFSSnapshot(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(p, []byte("first"), 0o644); err != nil {
		t.Fatal(err)
	}
	modTime := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := os.Chtimes(p, modTime, modTime); err != nil {
		t.Fatal(err)
	}
	s := NewServer()
	s.StaticFS("/d/", os.DirFS(dir), 1)

	res := expectGet(t, s, "/d/a.txt", 200, "first")
	if res.Header("Last-Modified") != modTime.Format(http.TimeFormat) {
		t.Errorf("Last-Modified = %q, want %q", res.Header("Last-Modified"), modTime.Format(http.TimeFormat))
	}
	if r := staticGet(s, "GET", "/d/a.txt", "If-Modified-Since", modTime.Format(http.TimeFormat)); r.Status() != 304 {
		t.Errorf("If-Modified-Since the mod time = %d, want 304", r.Status())
	}
	if err := os.WriteFile(p, []byte("second"), 0o644); err != nil {
		t.Fatal(err)
	}
	expectGet(t, s, "/d/a.txt", 200, "first")
}

// Over a real keep-alive connection, on both transports: the gzip and
// identity bodies each carry their own Content-Length, so the responses
// after them parse where they should, and a HEAD sends the length of the
// body a GET would get.
func TestStaticFSOverKeepAlive(t *testing.T) {
	fsys, js := fsFixture(t)
	for _, tr := range transports {
		t.Run(tr.name, func(t *testing.T) {
			s := NewServer()
			s.StaticFS("/static/", fsys, 1)
			c := dialTest(t, serveTest(t, s, tr), tr)
			br := bufio.NewReader(c)

			var gzLen int64
			for i := 0; i < 2; i++ {
				res, body := roundTripH(t, c, br, consts.MethodGet, "/static/js/app.js", "Accept-Encoding: gzip")
				if res.StatusCode != 200 || res.Header.Get("Content-Encoding") != "gzip" ||
					res.ContentLength != int64(len(body)) || !bytes.Equal(gunzip(t, body), js) {
					t.Fatalf("GET gzip #%d = %d, %q, Content-Length %d for %d bytes",
						i, res.StatusCode, res.Header.Get("Content-Encoding"), res.ContentLength, len(body))
				}
				gzLen = res.ContentLength
				res, body = roundTripH(t, c, br, consts.MethodGet, "/static/js/app.js")
				if res.StatusCode != 200 || res.ContentLength != int64(len(js)) || !bytes.Equal(body, js) {
					t.Fatalf("GET identity #%d = %d, Content-Length %d; want 200, %d", i, res.StatusCode, res.ContentLength, len(js))
				}
			}
			res, body := roundTripH(t, c, br, consts.MethodHead, "/static/js/app.js", "Accept-Encoding: gzip")
			if res.StatusCode != 200 || res.ContentLength != gzLen || len(body) != 0 {
				t.Errorf("HEAD gzip = %d, Content-Length %d, %d body bytes; want 200, %d, none",
					res.StatusCode, res.ContentLength, len(body), gzLen)
			}
			if _, body := roundTripH(t, c, br, consts.MethodGet, "/static/tiny.txt"); string(body) != "hi" {
				t.Fatalf("GET after HEAD = %q", body)
			}
		})
	}
}

// serveBody never ranges an encoded body, whoever calls it (StaticFS
// already picks the file's own bytes for a Range): a span would address
// the encoded bytes, not the file's. The whole body goes out, with no
// Accept-Ranges to invite another try.
func TestServeBodyEncodedIgnoresRange(t *testing.T) {
	s := NewServer()
	s.Get("/x", func(ctx Context) error {
		b := []byte("encoded-bytes")
		return serveBody(ctx, fileBody{content: bytes.NewReader(b), size: int64(len(b)), etag: `"t"`, encoding: "gzip"}, "x.txt", "")
	})
	r := staticGet(s, "GET", "/x", "Range", "bytes=0-3")
	if r.Status() != 200 || string(r.Body()) != "encoded-bytes" || r.Header("Content-Encoding") != "gzip" ||
		r.Header("Accept-Ranges") != "" || r.Header("Content-Range") != "" {
		t.Errorf("Range on an encoded body = %d %q, Content-Encoding %q, Accept-Ranges %q, Content-Range %q; want 200, the whole body, gzip, neither",
			r.Status(), r.Body(), r.Header("Content-Encoding"), r.Header("Accept-Ranges"), r.Header("Content-Range"))
	}
}
