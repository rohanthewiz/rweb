package rweb

// BenchmarkDispatchRadix measures the server's dispatch handler alone (the
// last handler in the chain: hash router, then the radix tree) for a path
// that only the radix tree routes, on one context reused as the pool reuses
// it. No socket and no context set-up, so what it times is the lookup, the
// params handed to the handler and their decoding; the keep-alive
// benchmarks (bench_test.go) carry too much else to show a router change
// on a busy machine.
//
// Built on both sides of a router change and run in turns, as bench_test.go
// describes for the keep-alive ones.
import "testing"

func BenchmarkDispatchRadix(b *testing.B) {
	s := NewServer(ServerOptions{})
	h := func(ctx Context) error {
		_ = ctx.Request().Param("id")
		return nil
	}
	s.Get("/products/:id", h)
	s.Get("/repos/:owner/:repo/issues/:id", h)
	s.Get("/static/*path", h)
	dispatch := s.handlers[len(s.handlers)-1]
	ctx := s.newContext()

	for _, tc := range []struct{ name, path string }{
		{"param1", "/products/42"},
		{"param3", "/repos/rohanthewiz/rweb/issues/7"},
		{"wildcard", "/static/css/site.css"},
		{"miss", "/products/42/nothing"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				ctx.request.method = "GET"
				ctx.request.path = tc.path
				ctx.request.params = ctx.request.params[:0]
				_ = dispatch(ctx)
			}
		})
	}
}
