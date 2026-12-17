// Package stylus serves compiled Stylus (.styl) stylesheets from an rweb
// server, powered by the go-styl compiler (github.com/rohanthewiz/go-styl).
//
// Stylesheets are compiled on first request and cached; the cache is
// invalidated when the source or any of its @imports change. Responses carry
// strong ETags (with If-None-Match handled for 304s) and Last-Modified.
//
// Register the handler on a wildcard route; the wildcard segment selects the
// stylesheet ("/css/app.css" compiles "<root>/app.styl"):
//
//	s := rweb.NewServer(rweb.ServerOptions{Address: ":8080"})
//	s.Get("/css/*path", stylus.Handler(stylserve.Options{Dir: "./styles"}))
//
// With go:embed the stylesheets ship inside the binary:
//
//	//go:embed styles/*.styl
//	var styles embed.FS
//	sub, _ := fs.Sub(styles, "styles")
//	s.Get("/css/*path", stylus.Handler(stylserve.Options{FS: sub}))
//
// With Options.SourceMaps set, "<name>.css.map" is served alongside and the
// CSS gains a sourceMappingURL comment for DevTools.
package stylus

import (
	"errors"
	"io/fs"
	"net/http"
	"strings"

	"github.com/rohanthewiz/go-styl/stylserve"
	"github.com/rohanthewiz/rweb"
)

// Handler returns an rweb handler serving compiled CSS from the source root
// described by opts (stylserve.Options{Dir | FS, IncludePaths, Pretty,
// MergeDuplicates, SourceMaps}). Mount it on a route whose final segment is
// the "*path" wildcard.
func Handler(opts stylserve.Options) func(rweb.Context) error {
	eng := stylserve.New(opts)

	return func(ctx rweb.Context) error {
		asset, err := eng.Asset(ctx.Request().PathParam("path"))
		if errors.Is(err, fs.ErrNotExist) {
			return ctx.SetStatus(http.StatusNotFound).WriteString("not found")
		}
		if err != nil {
			// go-styl compile errors are positioned (file:line:col) — surface them.
			return ctx.SetStatus(http.StatusInternalServerError).WriteString(err.Error())
		}

		res := ctx.Response()
		res.SetHeader("Content-Type", asset.ContentType)
		res.SetHeader("ETag", asset.ETag)
		if !asset.ModTime.IsZero() {
			res.SetHeader("Last-Modified", asset.ModTime.UTC().Format(http.TimeFormat))
		}
		if noneMatchHas(ctx.Request().Header("If-None-Match"), asset.ETag) {
			ctx.SetStatus(http.StatusNotModified)
			return nil
		}
		return ctx.Bytes(asset.Body)
	}
}

// noneMatchHas reports whether an If-None-Match value names etag, by RFC
// 9110 §13.1.2: the value is "*" (any current representation, and the asset
// exists) or a comma-separated list of entity tags, `"opaque"` or
// `W/"opaque"`, compared weakly (W/"x" matches "x"):
//
//	If-None-Match: "a1"                 matches "a1"
//	If-None-Match: W/"a1"               matches "a1" (weak comparison)
//	If-None-Match: "zz", "a1"           matches "a1" (any tag in the list)
//	If-None-Match: *                    matches anything
//	If-None-Match: a1                   matches nothing (not a tag)
//
// The handler used to compare the whole header with the tag, so a list, a
// weak copy or "*" got the CSS again (R-08); browsers send back the one tag
// they were given, so that was rare. This is rweb's etagListMatches
// (file_serve.go) for If-None-Match, kept here rather than exported from
// rweb for one caller. The opaque part may hold commas, so the list is
// scanned tag by tag, not split; a malformed list stops the scan and counts
// as no match, which sends the CSS: the safe outcome.
func noneMatchHas(header, etag string) bool {
	header = strings.TrimSpace(header)
	if header == "*" {
		return true
	}
	for {
		header = strings.TrimLeft(header, " \t,")
		if header == "" {
			return false
		}
		header = strings.TrimPrefix(header, "W/") // weak comparison
		if header == "" || header[0] != '"' {
			return false
		}
		end := strings.IndexByte(header[1:], '"')
		if end < 0 {
			return false
		}
		if header[:end+2] == etag { // the tag with its quotes, as etag is
			return true
		}
		header = header[end+2:]
	}
}
