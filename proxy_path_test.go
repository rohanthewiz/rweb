package rweb_test

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/rohanthewiz/assert"
	"github.com/rohanthewiz/rweb"
)

// ---------------------------------------------------------------------------
// The upstream path a Proxy route builds (R-04 of the reliability plan).
//
// The router matches the raw request path and does not resolve dot
// segments, so "GET /api/../admin" reaches the /api proxy route. Before the
// fix the proxy then joined the client's part onto the target's base path
// with path.Join, which resolves ".." across the whole result: the request
// went upstream as "/admin", outside the base path ("/v1") the route was
// meant to reach. A prefix registered with a trailing slash ("/api/") also
// sent "GET /api" to "/v1/api", since the prefix was found in the path by an
// unanchored search for "api/".
// ---------------------------------------------------------------------------

// pathRecordingUpstream answers every request with its raw request target
// and records the targets it was sent, so a test sees the bytes on the wire
// after the proxy, not a decoded or cleaned form. A plain handler, not a
// ServeMux, so nothing on the upstream side cleans the path either.
func pathRecordingUpstream(t *testing.T) (url string, seen func() []string) {
	t.Helper()
	var mu sync.Mutex
	var targets []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		targets = append(targets, r.RequestURI)
		mu.Unlock()
		_, _ = w.Write([]byte(r.RequestURI))
	}))
	t.Cleanup(up.Close)
	return up.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), targets...)
	}
}

// proxyGet sends one GET with the raw target and returns the status and body.
func proxyGet(t *testing.T, addr, target string) (int, string) {
	t.Helper()
	c, br := dialProxyTest(t, addr)
	resp, body := proxyRoundTrip(t, c, br, "GET",
		"GET "+target+" HTTP/1.1\r\nHost: front.test\r\nConnection: close\r\n\r\n")
	return resp.StatusCode, body
}

// wantProxied checks that target was proxied with 200 and reached the
// upstream (which echoes it) as upstream.
func wantProxied(t *testing.T, addr, target, upstream string) {
	t.Helper()
	code, body := proxyGet(t, addr, target)
	if code != http.StatusOK || body != upstream {
		t.Errorf("%s: got %d %q upstream, want 200 %q", target, code, body, upstream)
	}
}

// wantRefused checks that target was answered 400 by the proxy itself.
func wantRefused(t *testing.T, addr, target string) {
	t.Helper()
	code, body := proxyGet(t, addr, target)
	if code != http.StatusBadRequest {
		t.Errorf("%s: got %d %q upstream, want 400", target, code, body)
	}
}

// wantSeen checks the targets the upstream was sent, in order.
func wantSeen(t *testing.T, seen func() []string, want ...string) {
	t.Helper()
	if got := seen(); !slices.Equal(got, want) { // nil and empty compare equal
		t.Errorf("upstream was sent %q, want %q", got, want)
	}
}

// Dot segments in the client's part of the path are resolved inside that
// part, as path.Join did before, and an encoded dot ("%2e", RFC 3986 §2.3:
// the same as ".") counts as a dot. Segments that only look like dots
// ("...", "..a") and other escapes are sent as the client wrote them.
func TestProxyResolvesDotSegmentsInsideTheRoute(t *testing.T) {
	upURL, _ := pathRecordingUpstream(t)
	s := rweb.NewServer()
	assert.Nil(t, s.Proxy("/api", upURL+"/v1", 1))
	addr := serveProxyTest(t, s)

	cases := []struct{ target, upstream string }{
		{"/api", "/v1"},
		{"/api/x", "/v1/x"},
		{"/api/x?q=1&r=../s", "/v1/x?q=1&r=../s"}, // the query is not a path
		{"/api/a/../b", "/v1/b"},
		{"/api/./b", "/v1/b"},
		{"/api/a/..", "/v1"},
		{"/api/a/b/../../c", "/v1/c"},
		{"/api/a/%2e%2e/b", "/v1/b"},
		{"/api/a/%2E./b", "/v1/b"},
		{"/api/a/.%2e/b", "/v1/b"},
		{"/api/%2e/b", "/v1/b"},
		{"/api/...", "/v1/..."},
		{"/api/..a/b", "/v1/..a/b"},
		{"/api/a..", "/v1/a.."},
		{"/api/a%2eb", "/v1/a%2eb"},           // not a whole dot segment: left encoded
		{"/api/a%2Fb", "/v1/a%2Fb"},           // an encoded slash is data, not a separator
		{"/api/%2e%2e%2fb", "/v1/%2e%2e%2fb"}, // one segment, not "..": left as sent
		{"/api/a/%2e%2e/b%20c", "/v1/b%20c"},  // escapes in kept segments survive the rewrite
	}
	for _, tc := range cases {
		wantProxied(t, addr, tc.target, tc.upstream)
	}
}

// Dot segments that climb above the route's prefix are refused with 400 and
// never reach the upstream. Before the fix each of these went upstream
// outside "/v1" (for "/api/../secret": "/secret").
func TestProxyRefusesDotSegmentsAboveThePrefix(t *testing.T) {
	upURL, seen := pathRecordingUpstream(t)
	s := rweb.NewServer()
	assert.Nil(t, s.Proxy("/api", upURL+"/v1", 1))
	// Prefix tokens kept (0 removed): the upstream base is "/api/v1", and a
	// climb out of it used to land on "/api/secret".
	assert.Nil(t, s.Proxy("/keep", upURL+"/v1", 0))
	addr := serveProxyTest(t, s)

	for _, target := range []string{
		"/api/..",
		"/api/../secret",
		"/api/../secret?x=1",
		"/api/a/../../secret",
		"/api/./../secret",
		"/api/%2e%2e/secret",
		"/api/%2E%2E/secret",
		"/api/.%2e/secret",
		"/api/%2e./secret",
		"/api/a/%2e%2e/%2e%2e/secret",
		"/api//../secret", // an empty segment is no level to climb out of
		"/keep/../secret",
	} {
		wantRefused(t, addr, target)
	}
	wantSeen(t, seen) // nothing reached the upstream
}

// A proxy mounted at the root has no prefix to climb out of, but the target's
// base path still bounds it.
func TestProxyAtRootRefusesClimbAboveTargetBase(t *testing.T) {
	upURL, seen := pathRecordingUpstream(t)
	s := rweb.NewServer()
	assert.Nil(t, s.Proxy("/", upURL+"/v1", 0))
	addr := serveProxyTest(t, s)

	wantProxied(t, addr, "/x/../y", "/v1/y")
	wantRefused(t, addr, "/../secret")
	wantRefused(t, addr, "/x/%2e%2e/%2e%2e/secret")
	wantSeen(t, seen, "/v1/y")
}

// A prefix registered with slashes around it is the same prefix as without.
// "GET /api" used to go to "/v1/api": the prefix was looked for as "api/".
func TestProxyPrefixWithTrailingSlash(t *testing.T) {
	upURL, _ := pathRecordingUpstream(t)
	s := rweb.NewServer()
	assert.Nil(t, s.Proxy("/api/", upURL+"/v1", 1))
	assert.Nil(t, s.Proxy("docs/", upURL+"/d", 0)) // no leading slash either
	addr := serveProxyTest(t, s)

	for _, tc := range []struct{ target, upstream string }{
		{"/api", "/v1"},
		{"/api/x", "/v1/x"},
		{"/api/x/y", "/v1/x/y"},
		{"/docs", "/docs/d"},
		{"/docs/x", "/docs/d/x"},
	} {
		wantProxied(t, addr, tc.target, tc.upstream)
	}
	wantRefused(t, addr, "/api/../secret")
}

// A group's proxy is bounded the same way: its prefix includes the group's.
func TestGroupProxyRefusesClimbAboveThePrefix(t *testing.T) {
	upURL, seen := pathRecordingUpstream(t)
	s := rweb.NewServer()
	g := s.Group("/g")
	assert.Nil(t, g.Proxy("/api/", upURL+"/v1", 2))
	addr := serveProxyTest(t, s)

	wantProxied(t, addr, "/g/api/a/../b", "/v1/b")
	wantRefused(t, addr, "/g/api/../secret")
	wantSeen(t, seen, "/v1/b")
}
