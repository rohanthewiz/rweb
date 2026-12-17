package rweb

// BenchmarkGroupMiddleware: a group route behind 1 and 4 group middlewares
// that each just call Next, over a keep-alive connection (benchKeepAlive),
// so the figure is what a client sees per request. It was the gate for
// P-02 (2026-12-17), a flattened group chain on the context that dropped
// the wrapper and closure Group.wrap allocates per middleware per request:
// 11 -> 3 allocs/op at mw=4, but -0.2 % ns/op (-3.3 % CPU), short of the
// 5 % bar, so the change was not kept. A later attempt is judged here.

import (
	"fmt"
	"testing"
)

func BenchmarkGroupMiddleware(b *testing.B) {
	pass := func(ctx Context) error { return ctx.Next() }
	for _, n := range []int{1, 4} {
		b.Run(fmt.Sprintf("mw=%d", n), func(b *testing.B) {
			setup := func(s *Server) {
				g := s.Group("/api")
				for range n {
					g.Use(pass)
				}
				g.Get("/item", func(ctx Context) error { return ctx.WriteString("ok") })
			}
			benchKeepAlive(b, false, setup, "GET /api/item HTTP/1.1\r\nHost: bench\r\n\r\n")
		})
	}
}
