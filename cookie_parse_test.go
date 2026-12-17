package rweb

// Request cookies are parsed by rweb itself (P-03), as a port of net/http's
// readCookies. These tests hold the port to net/http: for every input, the
// cookies a handler can read are exactly those net/http would have given
// it, a later duplicate winning, as when parseCookies built its map from
// http.Request.Cookies.

import (
	"maps"
	"net/http"
	"strings"
	"testing"
)

// stdCookies is what parseCookies produced before P-03: net/http's parse
// of the same lines, into a map where a later name replaces an earlier one.
func stdCookies(lines []string) map[string]string {
	h := http.Header{}
	for _, l := range lines {
		if l != "" {
			h.Add("Cookie", l)
		}
	}
	out := map[string]string{}
	for _, c := range (&http.Request{Header: h}).Cookies() {
		out[c.Name] = c.Value
	}
	return out
}

// rwebCookies runs parseCookies on a context holding these Cookie lines.
func rwebCookies(t testing.TB, lines []string) map[string]string {
	s := NewServer()
	ctx := s.newContext()
	for _, l := range lines {
		ctx.request.headers = append(ctx.request.headers, Header{Key: "Cookie", Value: l})
	}
	ctx.parseCookies()
	out := map[string]string{}
	maps.Copy(out, ctx.parsedCookies)
	return out
}

func TestCookieParseMatchesNetHTTP(t *testing.T) {
	many := func(n int) string {
		parts := make([]string, n)
		for i := range parts {
			parts[i] = "k=v"
		}
		return strings.Join(parts, "; ")
	}
	for _, lines := range [][]string{
		{"session=abc123"},
		{"a=1; b=2; c=3"},
		{"a=1;b=2;;; c=3;"},
		{"  a=1 ;\tb=2\t"},
		{`q="quoted"; e=""; one="; two=""x""`},
		{`sp="a b"; sp2=a b; tab="a` + "\t" + `b"`},
		{"flag; =novalue; =; x="},
		{"bad name=1; b@d=2; ok_name-1.2=3; !#$%&'*+-.^_`|~=4"},
		{`semi="a;b"; bs=a\b; dq=a"b; del=a` + "\x7f" + "; nul=a\x00b; hi=caf\xc3\xa9"},
		{"dup=1; dup=2", "dup=3"},
		{"a=1", "b=2", "", "c=3"},
		{"a=1\r\n; b=2"},
		{"name=value=with=equals; b64=YWJj=="},
		{"a= b; c =d; e = f ; g=h "},
		{"  "},
		{";"},
		{many(3000)},
		{many(3001)},
		{many(1500), many(1500)},
		{many(1500), many(1501)},
	} {
		want, got := stdCookies(lines), rwebCookies(t, lines)
		if !maps.Equal(got, want) {
			label := strings.Join(lines, " | ")
			if len(label) > 80 {
				label = label[:80] + "..."
			}
			t.Errorf("Cookie %q:\n got %v\nwant %v", label, got, want)
		}
	}
}

// The header name is matched without regard to case, as every other
// header is, and a request with no Cookie line allocates nothing.
func TestCookieParseHeaderCaseAndNoCookie(t *testing.T) {
	s := NewServer()
	ctx := s.newContext()
	ctx.request.headers = append(ctx.request.headers, Header{Key: "cOOKIE", Value: "a=1"})
	if v, err := ctx.GetCookie("a"); err != nil || v != "1" {
		t.Errorf("GetCookie with header cOOKIE = %q, %v", v, err)
	}

	ctx = s.newContext()
	ctx.request.headers = append(ctx.request.headers, Header{Key: "Accept", Value: "*/*"})
	if allocs := testing.AllocsPerRun(10, func() {
		ctx.cookiesParsed = false
		ctx.parseCookies()
	}); allocs != 0 {
		t.Errorf("%v allocations for a request without cookies, want none", allocs)
	}
}

// FuzzCookieParse: any two Cookie lines parse to what net/http makes of
// them. go test -fuzz=FuzzCookieParse runs it; the seeds run as a test.
func FuzzCookieParse(f *testing.F) {
	for _, seed := range [][2]string{
		{"a=1; b=2", ""},
		{`x="y"; z`, "a=1"},
		{"dup=1", "dup=2"},
		{" ;=; \t", `q="a b"`},
	} {
		f.Add(seed[0], seed[1])
	}
	f.Fuzz(func(t *testing.T, a, b string) {
		lines := []string{a, b}
		if want, got := stdCookies(lines), rwebCookies(t, lines); !maps.Equal(got, want) {
			t.Errorf("Cookie %q, %q:\n got %v\nwant %v", a, b, got, want)
		}
	})
}
