package rtr_test

import (
	"testing"

	"github.com/rohanthewiz/rweb/consts"
	"github.com/rohanthewiz/rweb/core/rtr"
	"github.com/rohanthewiz/rweb/core/rtr/testdata"
)

func BenchmarkBlog(b *testing.B) {
	routes := testdata.Routes("testdata/blog.txt")
	r := rtr.New[string]()

	for _, route := range routes {
		r.Add(route.Method, route.Path, "")
	}

	b.Run("Len1-Param0", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			r.LookupNoAlloc(consts.MethodGet, "/", noop)
		}
	})

	b.Run("Len1-Param1", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			r.LookupNoAlloc(consts.MethodGet, "/:id", noop)
		}
	})
}

func BenchmarkGitHub(b *testing.B) {
	routes := testdata.Routes("testdata/github.txt")
	r := rtr.New[string]()

	for _, route := range routes {
		r.Add(route.Method, route.Path, "")
	}

	b.Run("Len7-Param0", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			r.LookupNoAlloc(consts.MethodGet, "/issues", noop)
		}
	})

	b.Run("Len7-Param1", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			r.LookupNoAlloc(consts.MethodGet, "/gists/:id", noop)
		}
	})

	b.Run("Len7-Param2", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			r.LookupNoAlloc(consts.MethodGet, "/repos/:owner/:repo/issues", noop)
		}
	})
}

// BenchmarkGitHubAppend is BenchmarkGitHub through LookupAppend into a
// reused slice, the way rweb's dispatch looks routes up: no stack buffer
// and no call per param.
func BenchmarkGitHubAppend(b *testing.B) {
	routes := testdata.Routes("testdata/github.txt")
	r := rtr.New[string]()

	for _, route := range routes {
		r.Add(route.Method, route.Path, "")
	}

	params := make([]rtr.Parameter, 0, 8)
	for _, tc := range []struct{ name, path string }{
		{"Len7-Param0", "/issues"},
		{"Len7-Param1", "/gists/:id"},
		{"Len7-Param2", "/repos/:owner/:repo/issues"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				_, params = r.LookupAppend(consts.MethodGet, tc.path, params[:0])
			}
		})
	}
}

// BenchmarkBranchFallback times the lookups that take the second stage
// (search): a walk that passes a branch point and finds nothing. Hit: the
// static sibling has the route, no search. Shadowed: a :param beside a
// static child that does not match, found by search. Miss: no route at all,
// after a branch point.
func BenchmarkBranchFallback(b *testing.B) {
	r := rtr.New[string]()
	r.Add(consts.MethodGet, "/static/*path", "static")
	r.Add(consts.MethodGet, "/:page", "page")
	r.Add(consts.MethodGet, "/:page/edit", "edit")

	params := make([]rtr.Parameter, 0, 8)
	for _, tc := range []struct{ name, path string }{
		{"Hit", "/static/css/site.css"},
		{"Shadowed", "/stats"},
		{"Miss", "/stats/x"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				_, params = r.LookupAppend(consts.MethodGet, tc.path, params[:0])
			}
		})
	}
}

// noop serves as an empty addParameter function.
func noop(string, string) {}
