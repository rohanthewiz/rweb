package critical

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/rohanthewiz/element"
	styl "github.com/rohanthewiz/go-styl"
	"github.com/rohanthewiz/go-styl/stylcrit"
	"github.com/rohanthewiz/rweb"
)

var testFS = fstest.MapFS{
	"app.styl": &fstest.MapFile{Data: []byte(`@import "theme"

.card
  background primary

.card__title
  font-weight bold

.unused-widget
  color red

.menu--open
  display block
`)},
	"theme.styl":  &fstest.MapFile{Data: []byte("primary = #0af\n")},
	"broken.styl": &fstest.MapFile{Data: []byte(".x\n  nope()\n")},
}

// renderPage builds the test page the way a real rweb app would — with
// element.
func renderPage() string {
	b := element.NewBuilder()
	b.Html().R(
		b.Head().R(
			b.Title().T("Critical"),
		),
		b.Body().R(
			b.DivClass("card").R(
				b.H2Class("card__title").T("Hello"),
			),
		),
	)
	return b.String()
}

func newServer(opts stylcrit.Options) *rweb.Server {
	if opts.Path == "" {
		opts.Path = "app.styl"
	}
	if opts.FS == nil {
		opts.FS = testFS
	}
	s := rweb.NewServer(rweb.ServerOptions{Address: ":0"})
	s.Use(Middleware(opts))
	s.Get("/", func(ctx rweb.Context) error {
		return ctx.WriteHTML(renderPage())
	})
	s.Get("/api", func(ctx rweb.Context) error {
		return ctx.WriteJSON(map[string]string{"class": "card"})
	})
	s.Get("/away", func(ctx rweb.Context) error {
		return ctx.Redirect(http.StatusFound, "/")
	})
	return s
}

func TestInlinesCriticalCSS(t *testing.T) {
	s := newServer(stylcrit.Options{})
	res := s.Request(http.MethodGet, "/", nil, nil)

	if res.Status() != http.StatusOK {
		t.Fatalf("status = %d, body = %s", res.Status(), res.Body())
	}
	body := string(res.Body())
	if !strings.Contains(body, "<style>") || !strings.Contains(body, "</style></head>") {
		t.Fatalf("style block not injected before </head>:\n%s", body)
	}
	for _, want := range []string{".card{background:#0af}", ".card__title{font-weight:bold}"} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
	for _, gone := range []string{".unused-widget", ".menu--open"} {
		if strings.Contains(body, gone) {
			t.Errorf("unused rule %q survived:\n%s", gone, body)
		}
	}
}

func TestSafelistSurvives(t *testing.T) {
	s := newServer(stylcrit.Options{
		Safelist: styl.Used{Classes: []string{"menu--open"}},
	})
	body := string(s.Request(http.MethodGet, "/", nil, nil).Body())
	if !strings.Contains(body, ".menu--open{display:block}") {
		t.Errorf("safelisted rule pruned:\n%s", body)
	}
}

func TestNonHTMLUntouched(t *testing.T) {
	s := newServer(stylcrit.Options{})
	res := s.Request(http.MethodGet, "/api", nil, nil)
	if body := string(res.Body()); strings.Contains(body, "<style>") {
		t.Errorf("JSON response modified:\n%s", body)
	}
}

func TestRedirectUntouched(t *testing.T) {
	s := newServer(stylcrit.Options{})
	res := s.Request(http.MethodGet, "/away", nil, nil)
	if res.Status() != http.StatusFound {
		t.Fatalf("status = %d, want 302", res.Status())
	}
	if strings.Contains(string(res.Body()), "<style>") {
		t.Errorf("redirect body modified: %q", res.Body())
	}
}

func TestCompileErrorFailsLoudly(t *testing.T) {
	s := newServer(stylcrit.Options{Path: "broken.styl"})
	res := s.Request(http.MethodGet, "/", nil, nil)
	if res.Status() != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500 (body %q)", res.Status(), res.Body())
	}
}

// A static HTML file: the whole page is rewritten and its file validators
// adjusted, while a byte range of it (206) passes through untouched, since
// a fragment has no <head> to inline into.
func TestStaticFileRangeAndValidators(t *testing.T) {
	dir := t.TempDir()
	page := renderPage()
	if err := os.WriteFile(filepath.Join(dir, "page.html"), []byte(page), 0o644); err != nil {
		t.Fatal(err)
	}
	s := rweb.NewServer(rweb.ServerOptions{Address: ":0"})
	s.Use(Middleware(stylcrit.Options{Path: "app.styl", FS: testFS}))
	s.StaticFilesAbs("/s/", dir, 1)

	full := s.Request(http.MethodGet, "/s/page.html", nil, nil)
	if !strings.Contains(string(full.Body()), "<style>") {
		t.Fatalf("whole page not rewritten:\n%s", full.Body())
	}
	if et := full.Header("ETag"); !strings.HasPrefix(et, `W/"`) {
		t.Errorf("rewritten page ETag = %q, want the file's tag made weak", et)
	}
	if ar := full.Header("Accept-Ranges"); ar != "none" {
		t.Errorf("rewritten page Accept-Ranges = %q, want none", ar)
	}

	part := s.Request(http.MethodGet, "/s/page.html", []rweb.Header{{Key: "Range", Value: "bytes=0-9"}}, nil)
	if part.Status() != http.StatusPartialContent || string(part.Body()) != page[:10] {
		t.Errorf("range = %d %q, want 206 %q untouched", part.Status(), part.Body(), page[:10])
	}
}

// A page from StaticFS comes gzipped to a client that takes it: those
// bytes are not HTML, and the middleware passes the response on untouched,
// its strong ETag included (it would weaken the tag of a page it
// rewrote). The same page unencoded is still inlined.
func TestGzippedStaticPageUntouched(t *testing.T) {
	// Long enough for gzip to pay, so StaticFS keeps a copy.
	page := strings.Replace(renderPage(), "</body>",
		strings.Repeat(`<p class="card">filler</p>`, 100)+"</body>", 1)
	s := rweb.NewServer(rweb.ServerOptions{Address: ":0"})
	s.Use(Middleware(stylcrit.Options{Path: "app.styl", FS: testFS}))
	s.StaticFS("/s/", fstest.MapFS{"page.html": {Data: []byte(page)}}, 1)

	zipped := s.Request(http.MethodGet, "/s/page.html", []rweb.Header{{Key: "Accept-Encoding", Value: "gzip"}}, nil)
	if zipped.Header("Content-Encoding") != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", zipped.Header("Content-Encoding"))
	}
	if et := zipped.Header("ETag"); strings.HasPrefix(et, "W/") || et == "" {
		t.Errorf("gzipped page ETag = %q, want StaticFS's strong tag", et)
	}
	zr, err := gzip.NewReader(bytes.NewReader(zipped.Body()))
	if err != nil {
		t.Fatalf("gzipped page no longer gzip: %v", err)
	}
	got, err := io.ReadAll(zr)
	if err != nil || string(got) != page {
		t.Errorf("gzipped page decodes to %d bytes (err %v), want the page as stored", len(got), err)
	}

	plain := s.Request(http.MethodGet, "/s/page.html", nil, nil)
	if !strings.Contains(string(plain.Body()), "<style>") {
		t.Errorf("unencoded page not inlined")
	}
}
