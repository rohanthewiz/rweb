package rweb

// BenchmarkKeepAliveStaticFS: StaticFS assets over a keep-alive connection,
// the yardstick for P-01 (one write for a small in-memory file, headers
// computed once per file, a large one written from memory without a copy
// buffer). The assets are the size of a small site's own:
//
//	app.css  7.5 KB   gzip copy 1.3 KB   under coalesceBodyMax either way
//	app.js   53 KB    gzip copy 3 KB     only the gzip copy is under it
//
// Variants: the gzip copy (Accept-Encoding: gzip, as a browser asks), the
// file's own bytes (no Accept-Encoding), and a revalidation answered 304
// (If-None-Match with the file's tag). Each in plain TCP and TLS.

import (
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
)

// benchAssets returns a stylesheet and a script of the sizes above: text
// that repeats with small differences, as real CSS and JS do, so gzip
// shrinks it about as much as it shrinks the real thing.
func benchAssets() (css, js []byte) {
	var c, j strings.Builder
	for i := range 120 {
		fmt.Fprintf(&c, ".card-%d { margin: %dpx auto; padding: 0 %dpx; color: #%06x; }\n", i, i%16, i%24, i*2654435%0xffffff)
	}
	for i := range 400 {
		fmt.Fprintf(&j, "export function handler%d(ev) { const el = document.getElementById('item-%d'); if (el) el.classList.toggle('open', ev.detail > %d); }\n", i, i, i%7)
	}
	return []byte(c.String()), []byte(j.String())
}

func BenchmarkKeepAliveStaticFS(b *testing.B) {
	css, js := benchAssets()
	fsys := fstest.MapFS{"app.css": {Data: css}, "app.js": {Data: js}}
	setup := func(s *Server) { s.StaticFS("/s/", fsys, 1) }
	get := func(path, extra string) string {
		return "GET " + path + " HTTP/1.1\r\nHost: bench\r\n" + extra + "\r\n"
	}
	cases := []struct{ name, req string }{
		{"css-gzip", get("/s/app.css", "Accept-Encoding: gzip\r\n")},
		{"css", get("/s/app.css", "")},
		{"js-gzip", get("/s/app.js", "Accept-Encoding: gzip\r\n")},
		{"js", get("/s/app.js", "")},
		{"css-304", get("/s/app.css", "If-None-Match: "+contentETag(css, "")+"\r\n")},
	}
	for _, tr := range []struct {
		suffix string
		tls    bool
	}{{"", false}, {"-tls", true}} {
		for _, c := range cases {
			b.Run(c.name+tr.suffix, func(b *testing.B) { benchKeepAlive(b, tr.tls, setup, c.req) })
		}
	}
}
