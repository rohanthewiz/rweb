package rweb_test

// R-05 (plan neon-relia-perf.md) as an app meets it: which handler a radix
// route lookup reaches, and which params that handler, a wildcard handler or
// the 404/405 hooks see. Router-level cases, and a randomized check against a
// reference matcher, are in core/rtr/lookup_match_test.go.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rohanthewiz/assert"
	"github.com/rohanthewiz/rweb"
)

// A page route beside StaticFiles: the static route's prefix used to shadow
// every page that began like it ("/stats", "/s"), which were 404s.
func TestPageRouteBesideStaticFiles(t *testing.T) {
	dir := t.TempDir()
	assert.Nil(t, os.WriteFile(filepath.Join(dir, "app.css"), []byte("body{}"), 0o644))

	s := rweb.NewServer()
	s.StaticFilesAbs("/static/", dir, 1)
	s.Get("/:page", func(ctx rweb.Context) error {
		return ctx.WriteString("page " + ctx.Request().Param("page"))
	})

	for path, want := range map[string]string{
		"/stats":          "page stats",
		"/s":              "page s",
		"/static":         "page static",
		"/about":          "page about",
		"/static/app.css": "body{}",
	} {
		resp := s.Request("GET", path, nil, nil)
		assert.Equal(t, 200, resp.Status())
		assert.Equal(t, want, string(resp.Body()))
	}
}

// An empty segment is not a :param value: "/users//admin" was served by
// /users/:id with id "/admin".
func TestParamRouteRefusesEmptySegment(t *testing.T) {
	s := rweb.NewServer()
	s.Get("/users/:id", func(ctx rweb.Context) error {
		return ctx.WriteString("user " + ctx.Request().Param("id"))
	})

	assert.Equal(t, 404, s.Request("GET", "/users//admin", nil, nil).Status())
	resp := s.Request("GET", "/users/7", nil, nil)
	assert.Equal(t, 200, resp.Status())
	assert.Equal(t, "user 7", string(resp.Body()))
}

// A wildcard handler reached by falling back sees its own param only, not
// one captured on the way that failed; the 404 and 405 hooks see none.
// Before, each saw id=42 from /users/:id/profile, a route that did not match.
func TestFallbackHandlersSeeNoStaleParams(t *testing.T) {
	s := rweb.NewServer()
	s.Get("/*path", func(ctx rweb.Context) error {
		return ctx.WriteString("id=" + ctx.Request().Param("id") + " path=" + ctx.Request().Param("path"))
	})
	s.Get("/users/:id/profile", func(ctx rweb.Context) error {
		return ctx.WriteString("profile " + ctx.Request().Param("id"))
	})
	s.Post("/users/:id/profile", func(ctx rweb.Context) error { return nil })
	s.Put("/users/:id", func(ctx rweb.Context) error { return nil })
	s.SetNotFoundHandler(func(ctx rweb.Context) error {
		return ctx.WriteString("404 id=" + ctx.Request().Param("id"))
	})
	s.SetMethodNotAllowedHandler(func(ctx rweb.Context) error {
		return ctx.WriteString("405 id=" + ctx.Request().Param("id"))
	})

	resp := s.Request("GET", "/users/42/x", nil, nil)
	assert.Equal(t, 200, resp.Status())
	assert.Equal(t, "id= path=users/42/x", string(resp.Body()))

	resp = s.Request("GET", "/users/42", nil, nil) // a junction: :id has no GET route
	assert.Equal(t, "id= path=users/42", string(resp.Body()))

	resp = s.Request("GET", "/users/42/profile", nil, nil)
	assert.Equal(t, "profile 42", string(resp.Body()))

	// POST /users/42/x: the POST tree captures id=42, then "/profile"
	// fails, and there is no POST wildcard. GET /*path routes the path, so
	// it is a 405.
	resp = s.Request("POST", "/users/42/x", nil, nil)
	assert.Equal(t, 405, resp.Status())
	assert.Equal(t, "405 id=", string(resp.Body()))

	// DELETE has no routes: nothing is captured, and the path exists for
	// GET (the wildcard) and PUT (/users/:id), so it is a 405 too.
	resp = s.Request("DELETE", "/users/42", nil, nil)
	assert.Equal(t, 405, resp.Status())
	assert.Equal(t, "405 id=", string(resp.Body()))

	// Without the wildcard, a partial match is a 404 with no params.
	s2 := rweb.NewServer()
	s2.Get("/users/:id/profile", func(ctx rweb.Context) error { return nil })
	s2.SetNotFoundHandler(func(ctx rweb.Context) error {
		return ctx.WriteString("404 id=" + ctx.Request().Param("id"))
	})
	resp = s2.Request("GET", "/users/42/x", nil, nil)
	assert.Equal(t, 404, resp.Status())
	assert.Equal(t, "404 id=", string(resp.Body()))
}

// Params are still percent-decoded once the route is known (decodeParam),
// including the ones kept on a wildcard fallback.
func TestFallbackParamsAreDecoded(t *testing.T) {
	s := rweb.NewServer()
	s.Get("/u/:id/files/*path", func(ctx rweb.Context) error {
		return ctx.WriteString(ctx.Request().Param("id") + "|" + ctx.Request().Param("path"))
	})
	s.Get("/u/:id/files/:fid/meta", func(ctx rweb.Context) error {
		return ctx.WriteString("meta " + ctx.Request().Param("fid"))
	})

	resp := s.Request("GET", "/u/a%20b/files/c%2Fd/e", nil, nil)
	assert.Equal(t, "a b|c/d/e", string(resp.Body()))
	resp = s.Request("GET", "/u/a/files/x%20y/meta", nil, nil)
	assert.Equal(t, "meta x y", string(resp.Body()))
}
