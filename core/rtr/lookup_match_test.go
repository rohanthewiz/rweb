package rtr_test

// Tests for R-05 (plan neon-relia-perf.md): what a lookup matches when the
// first way down the tree fails. A :param never takes an empty segment; a
// junction (a node no route ends at) and a :param with no route of its own
// fall back to the saved *wildcard; a :param beside a static child is tried
// when the static subtree has no route; and the params a lookup reports are
// always those of the route it returns, never a value captured on a way
// that failed. Plus the registration check for bytes the child index cannot
// hold. A randomized check compares every lookup against a matcher written
// from the precedence rule alone (refLookup).

import (
	"fmt"
	"math/rand"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/rohanthewiz/assert"
	"github.com/rohanthewiz/rweb/consts"
	"github.com/rohanthewiz/rweb/core/rtr"
)

// lookupCase is one path and what it must resolve to: the route string (each
// test registers a route with its own path as data) and the params, as
// "key=value" in route order. want "" is a miss, which must report no params.
type lookupCase struct {
	path   string
	want   string
	params []string
}

// newRouteTree registers each route under GET with the route as its data.
func newRouteTree(routes ...string) *rtr.RadixRouter[string] {
	r := rtr.New[string]()
	for _, route := range routes {
		r.Add(consts.MethodGet, route, route)
	}
	return r
}

// checkLookups runs every case through all three lookups, which must agree:
// Lookup, LookupNoAlloc (params through the callback) and LookupAppend onto
// a slice that already holds an entry of the caller's, which must survive
// untouched (and be all that comes back on a miss).
func checkLookups(t *testing.T, r *rtr.RadixRouter[string], cases []lookupCase) {
	t.Helper()
	for _, c := range cases {
		data, params := r.Lookup(consts.MethodGet, c.path)
		checkResult(t, "Lookup", c, data, paramStrings(params), c.params)

		var reported []rtr.Parameter
		data = r.LookupNoAlloc(consts.MethodGet, c.path, func(k, v string) {
			reported = append(reported, rtr.Parameter{Key: k, Value: v})
		})
		checkResult(t, "LookupNoAlloc", c, data, paramStrings(reported), c.params)

		mine := []rtr.Parameter{{Key: "caller", Value: "kept"}}
		data, appended := r.LookupAppend(consts.MethodGet, c.path, mine)
		checkResult(t, "LookupAppend", c, data, paramStrings(appended),
			append([]string{"caller=kept"}, c.params...))
	}
}

// checkResult reports a lookup whose route or params differ from the case.
func checkResult(t *testing.T, how string, c lookupCase, data string, got, want []string) {
	t.Helper()
	if data != c.want || !slices.Equal(got, want) {
		t.Errorf("%s(%q) = %q %q, want %q %q", how, c.path, data, got, c.want, want)
	}
}

// paramStrings renders params as "key=value", nil for none, so a miss's
// empty list compares equal to a case's nil.
func paramStrings(params []rtr.Parameter) []string {
	var out []string
	for _, p := range params {
		out = append(out, p.Key+"="+p.Value)
	}
	return out
}

// A :param matches one non-empty segment. "/users//admin" used to match
// /users/:id with id "/admin", and "/users///posts" /users/:id/posts with
// id "/".
func TestParamRefusesEmptySegment(t *testing.T) {
	r := newRouteTree("/users/:id", "/users/:id/posts")
	checkLookups(t, r, []lookupCase{
		{"/users//admin", "", nil},
		{"/users///posts", "", nil},
		{"/users//", "", nil},
		{"/users/", "", nil},
		{"/users/7", "/users/:id", []string{"id=7"}},
		{"/users/7/", "/users/:id", []string{"id=7"}},
		{"/users/7/posts", "/users/:id/posts", []string{"id=7"}},
	})

	// With a wildcard behind it, the empty segment falls back to it like any
	// other failure.
	r = newRouteTree("/users/:id", "/users/*rest")
	checkLookups(t, r, []lookupCase{
		{"/users//admin", "/users/*rest", []string{"rest=/admin"}},
		{"/users/7", "/users/:id", []string{"id=7"}},
	})
}

// A node where no route ends answers with the saved wildcard, not with its
// own zero value: a :param that only leads on, and a junction made by a
// split.
func TestJunctionFallsBackToWildcard(t *testing.T) {
	r := newRouteTree("/*path", "/users/:id/profile")
	checkLookups(t, r, []lookupCase{
		{"/users/42", "/*path", []string{"path=users/42"}},
		{"/users/42/x", "/*path", []string{"path=users/42/x"}},
		{"/users/42/profile", "/users/:id/profile", []string{"id=42"}},
	})

	r = newRouteTree("/*path", "/abc", "/abd")
	checkLookups(t, r, []lookupCase{
		{"/ab", "/*path", []string{"path=ab"}},
		{"/abc", "/abc", nil},
		{"/abd", "/abd", nil},
		{"/a", "/*path", []string{"path=a"}},
	})

	r = newRouteTree("/files/*path", "/files/:id/meta")
	checkLookups(t, r, []lookupCase{
		{"/files/logo.png", "/files/*path", []string{"path=logo.png"}},
		{"/files/a/meta", "/files/:id/meta", []string{"id=a"}},
		{"/files/a/b", "/files/*path", []string{"path=a/b"}},
	})

	// No wildcard: the junction is a miss, with nothing reported.
	r = newRouteTree("/abc", "/abd", "/users/:id/profile")
	checkLookups(t, r, []lookupCase{
		{"/ab", "", nil},
		{"/users/42", "", nil},
		{"/users/42/x", "", nil},
	})
}

// A wildcard fallback keeps the params captured before the wildcard was
// saved and drops the ones captured after it, and a miss reports nothing.
func TestFallbackKeepsOnlyTheRoutesParams(t *testing.T) {
	r := newRouteTree("/users/:id/files/*path", "/users/:id/files/:fid/meta")
	checkLookups(t, r, []lookupCase{
		{"/users/7/files/a/b", "/users/:id/files/*path", []string{"id=7", "path=a/b"}},
		{"/users/7/files/a", "/users/:id/files/*path", []string{"id=7", "path=a"}},
		{"/users/7/files/a/meta", "/users/:id/files/:fid/meta", []string{"id=7", "fid=a"}},
		{"/users/7/other", "", nil},
	})

	r = newRouteTree("/*path", "/users/:id/profile")
	checkLookups(t, r, []lookupCase{
		{"/users/42/x", "/*path", []string{"path=users/42/x"}},
	})
}

// A :param beside a static child is tried when nothing under the static
// child matches. Before, the walk never came back: with a static file route
// at /static and a page route /:page, GET /stats was a 404.
func TestParamTriedAfterStaticBranchFails(t *testing.T) {
	r := newRouteTree("/static/*path", "/:page")
	checkLookups(t, r, []lookupCase{
		{"/stats", "/:page", []string{"page=stats"}},
		{"/s", "/:page", []string{"page=s"}},
		{"/static", "/:page", []string{"page=static"}},
		{"/static/x", "/static/*path", []string{"path=x"}},
		{"/about", "/:page", []string{"page=about"}},
	})

	r = newRouteTree("/users/:id", "/users/new/:step")
	checkLookups(t, r, []lookupCase{
		{"/users/nemo", "/users/:id", []string{"id=nemo"}},
		{"/users/n", "/users/:id", []string{"id=n"}},
		{"/users/new", "/users/:id", []string{"id=new"}},
		{"/users/new/1", "/users/new/:step", []string{"step=1"}},
		{"/users/newer/x", "", nil},
	})

	// Branch points at two levels: the deeper one is retried first, then the
	// walk goes back to the shallower one.
	r = newRouteTree("/a/b/c", "/a/:x/d", "/:y/b/e")
	checkLookups(t, r, []lookupCase{
		{"/a/b/c", "/a/b/c", nil},
		{"/a/b/d", "/a/:x/d", []string{"x=b"}},
		{"/a/b/e", "/:y/b/e", []string{"y=a"}},
		{"/a/b/f", "", nil},
	})

	// A wildcard under the static child outranks the :param beside it, and
	// the :param outranks a wildcard at the branch point itself.
	r = newRouteTree("/a/b/*w", "/a/:x/c", "/a/*v")
	checkLookups(t, r, []lookupCase{
		{"/a/b/z", "/a/b/*w", []string{"w=z"}},
		{"/a/b/c", "/a/b/*w", []string{"w=c"}},
		{"/a/q/c", "/a/:x/c", []string{"x=q"}},
		{"/a/bb/c", "/a/:x/c", []string{"x=bb"}},
		{"/a/bb/z", "/a/*v", []string{"v=bb/z"}},
		{"/a/b", "/a/*v", []string{"v=b"}},
	})
}

// A trailing slash still reaches a route whose "/" node was made by a later
// route: "/a" ends at a split point (from /ab), so it has no "/" child of
// its own until /a/:x adds one, which must carry /a's route with it.
func TestTrailingSlashOnNodeMadeBySplit(t *testing.T) {
	r := newRouteTree("/ab", "/a", "/a/:x")
	checkLookups(t, r, []lookupCase{
		{"/a", "/a", nil},
		{"/a/", "/a", nil},
		{"/a/1", "/a/:x", []string{"x=1"}},
		{"/ab", "/ab", nil},
	})
}

// Bytes 0x00 and 0xFF cannot be indexed (a uint8 start of 0 means "no
// children", an end of 0xFF+1 wraps), so a route holding one panics at
// registration, naming it. 0xFE, the largest byte that fits, works; and a
// request holding 0xFF is looked up safely.
func TestRouteBytesTheIndexCannotHold(t *testing.T) {
	for _, route := range []string{"/a\xffb", "/\xff", "/a/\x00", "/:id/\xff/x"} {
		msg := func() (msg string) {
			defer func() {
				if r := recover(); r != nil {
					msg = fmt.Sprint(r)
				}
			}()
			rtr.New[string]().Add(consts.MethodGet, route, "x")
			return ""
		}()
		if !strings.Contains(msg, strconv.Quote(route)) {
			t.Errorf("Add(%q): panic %q does not name the route", route, msg)
		}
	}

	r := newRouteTree("/\xfe", "/a", "/\x01", "/:p")
	checkLookups(t, r, []lookupCase{
		{"/\xfe", "/\xfe", nil},
		{"/a", "/a", nil},
		{"/\x01", "/\x01", nil},
		{"/\xff", "/:p", []string{"p=\xff"}},
		{"/a\xff", "/:p", []string{"p=a\xff"}},
	})
}

// LookupNoAlloc buffers up to eight params on its stack; a route with more
// still reports them all, in order.
func TestLookupNoAllocManyParams(t *testing.T) {
	route := "/x/:a/:b/:c/:d/:e/:f/:g/:h/:i/:j"
	r := newRouteTree(route)
	var got []string
	data := r.LookupNoAlloc(consts.MethodGet, "/x/1/2/3/4/5/6/7/8/9/10", func(k, v string) {
		got = append(got, k+"="+v)
	})
	assert.Equal(t, data, route)
	want := []string{"a=1", "b=2", "c=3", "d=4", "e=5", "f=6", "g=7", "h=8", "i=9", "j=10"}
	if !slices.Equal(got, want) {
		t.Errorf("params %q, want %q", got, want)
	}
}

// Neither lookup allocates for a route of up to eight params, branch points
// and fallbacks included; LookupAppend given the room, LookupNoAlloc through
// its stack buffer.
func TestLookupsDoNotAllocate(t *testing.T) {
	r := newRouteTree("/repos/:owner/:repo/issues", "/static/*path", "/:page",
		"/users/:id/files/*f", "/users/:id/files/:fid/meta", "/x/:a/:b/:c/:d/:e/:f/:g/:h")
	buf := make([]rtr.Parameter, 0, 8)
	for _, path := range []string{"/repos/a/b/issues", "/stats", "/static/x", "/users/1/files/a/b",
		"/nope/x/y", "/x/1/2/3/4/5/6/7/8"} {
		n := testing.AllocsPerRun(50, func() {
			r.LookupNoAlloc(consts.MethodGet, path, func(string, string) {})
		})
		if n != 0 {
			t.Errorf("LookupNoAlloc(%q): %v allocations", path, n)
		}
		n = testing.AllocsPerRun(50, func() {
			_, buf = r.LookupAppend(consts.MethodGet, path, buf[:0])
		})
		if n != 0 {
			t.Errorf("LookupAppend(%q): %v allocations", path, n)
		}
	}
}

// refLookup is a matcher written from the precedence rule alone, with no
// tree: every route that matches the whole path is a candidate, and the one
// that wins is static for longest, position by position, then a :param, then
// a *wildcard (refBeats). A :param takes one non-empty segment; a *wildcard
// takes a non-empty rest of the path. It returns the route and its params.
func refLookup(routes []string, path string) (string, []string) {
	best, bestParams := "", []string(nil)
	var bestKinds []byte
	for _, route := range routes {
		params, kinds, ok := refMatch(route, path)
		if ok && (best == "" || refBeats(kinds, bestKinds)) {
			best, bestParams, bestKinds = route, params, kinds
		}
	}
	return best, bestParams
}

// Step kinds for refMatch, in rank order: lower outranks higher.
const (
	refStatic byte = iota // one static byte
	refParam              // a :param's segment
	refWild               // a *wildcard's rest
)

// refMatch matches route against path. kinds has one entry per step taken
// (refStatic, refParam, refWild).
// Two matches of one path take their steps at the same positions until
// their kinds first differ (a static byte or a :param of the same segment
// moves both alike), so comparing kinds element by element compares
// positions too.
func refMatch(route, path string) (params []string, kinds []byte, ok bool) {
	ri, pi := 0, 0
	for ri < len(route) {
		switch route[ri] {
		case ':':
			nameEnd := strings.IndexByte(route[ri:], '/')
			if nameEnd < 0 {
				nameEnd = len(route)
			} else {
				nameEnd += ri
			}
			valueEnd := strings.IndexByte(path[pi:], '/')
			if valueEnd < 0 {
				valueEnd = len(path)
			} else {
				valueEnd += pi
			}
			if valueEnd == pi {
				return nil, nil, false
			}
			params = append(params, route[ri+1:nameEnd]+"="+path[pi:valueEnd])
			kinds = append(kinds, refParam)
			ri, pi = nameEnd, valueEnd
		case '*':
			if pi == len(path) {
				return nil, nil, false
			}
			params = append(params, route[ri+1:]+"="+path[pi:])
			kinds = append(kinds, refWild)
			ri, pi = len(route), len(path)
		default:
			if pi == len(path) || path[pi] != route[ri] {
				return nil, nil, false
			}
			kinds = append(kinds, refStatic)
			ri++
			pi++
		}
	}
	return params, kinds, pi == len(path)
}

// refBeats reports whether a match with kinds a outranks one with kinds b:
// at the first step where they differ, the lower kind wins.
func refBeats(a, b []byte) bool {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// Random route sets against refLookup. Static segments share prefixes ("a",
// "ab", "abc") so that splits and branch points beside :params are common;
// paths draw from the same words plus one no route has and an empty
// segment ("//"). Paths never end in "/": the tree also answers "/x/" for a
// route "/x" (its trailing-slash rule), which refLookup does not model.
// Param and wildcard names follow the segment index, so routes that share a
// position share its name, as the router requires (checkParamName).
func TestLookupMatchesReference(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	words := []string{"a", "ab", "abc", "b", "ba"}
	pathWords := append([]string{"x", ""}, words...)

	for set := 0; set < 3000; set++ {
		seen := map[string]bool{}
		var routes []string
		for n := 1 + rng.Intn(8); len(routes) < n; {
			var sb strings.Builder
			segs := 1 + rng.Intn(3)
			for seg := 0; seg < segs; seg++ {
				sb.WriteByte('/')
				switch k := rng.Intn(20); {
				case k < 12:
					sb.WriteString(words[rng.Intn(len(words))])
				case k < 17 || seg < segs-1:
					sb.WriteString(":p" + strconv.Itoa(seg))
				default:
					sb.WriteString("*w" + strconv.Itoa(seg))
				}
			}
			if route := sb.String(); !seen[route] {
				seen[route] = true
				routes = append(routes, route)
			}
		}

		r := newRouteTree(routes...)
		var cases []lookupCase
		for p := 0; p < 40; p++ {
			var sb strings.Builder
			segs := 1 + rng.Intn(4)
			for seg := 0; seg < segs; seg++ {
				sb.WriteByte('/')
				w := pathWords[rng.Intn(len(pathWords))]
				if seg == segs-1 && w == "" {
					w = "x"
				}
				sb.WriteString(w)
			}
			path := sb.String()
			want, params := refLookup(routes, path)
			cases = append(cases, lookupCase{path, want, params})
		}
		for _, route := range routes { // each route's own pattern, as a path
			path := strings.NewReplacer(":p", "v", "*w", "v").Replace(route)
			want, params := refLookup(routes, path)
			cases = append(cases, lookupCase{path, want, params})
		}

		if !t.Run("", func(t *testing.T) { checkLookups(t, r, cases) }) {
			t.Fatalf("routes %q", routes)
		}
	}
}
