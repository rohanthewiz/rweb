package rweb

import "testing"

// dotSegment classifies one path segment; the wire tests in
// proxy_path_test.go cover it through the proxy, this pins its contract.
func TestDotSegment(t *testing.T) {
	for seg, want := range map[string]int{
		".": 1, "%2e": 1, "%2E": 1,
		"..": 2, ".%2e": 2, "%2e.": 2, "%2E%2e": 2,
		"":    0,
		"...": 0, "%2e%2e%2e": 0, "..%2e": 0, // a third dot: an ordinary name
		"..a": 0, "a..": 0, ".a": 0, "%2f": 0, "%2": 0, "%": 0, "%2e%2": 0,
		"%3e": 0, "%2x": 0, "..%2f": 0, "%252e": 0,
	} {
		if got := dotSegment(seg); got != want {
			t.Errorf("dotSegment(%q) = %d, want %d", seg, got, want)
		}
	}
}

// proxyRestPath, called the way Server.proxy calls it.
func TestProxyRestPath(t *testing.T) {
	for _, tc := range []struct {
		path, prefix, want string
		ok                 bool
	}{
		{"/api", "api", "", true},
		{"/api/x/y", "api", "/x/y", true},
		{"/api/x//y/", "api", "/x//y/", true}, // no dot segment: as sent, path.Join cleans
		{"/api/a/../b", "api", "/b", true},
		{"/api/a/%2e%2e/b%2Fc/", "api", "/b%2Fc", true},
		{"/api/./a/./b/..", "api", "/a", true},
		{"/api/a/..", "api", "/", true},
		{"/api/..", "api", "", false},
		{"/api/a/../..", "api", "", false},
		{"/api//..", "api", "", false},
		{"/x", "", "/x", true},
		{"/..", "", "", false},
		{"/a/b/../..", "", "/", true},
		{"/g/api/x", "g/api", "/x", true},
		// A path the router would not have sent here: whole path as rest.
		{"/apix/y", "api", "/apix/y", true},
		{"/other", "api", "/other", true},
	} {
		got, ok := proxyRestPath(tc.path, tc.prefix)
		if got != tc.want || ok != tc.ok {
			t.Errorf("proxyRestPath(%q, %q) = %q, %v; want %q, %v", tc.path, tc.prefix, got, ok, tc.want, tc.ok)
		}
	}
}
