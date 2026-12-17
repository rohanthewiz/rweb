package rweb

// BenchmarkGetCookie: a handler reading one cookie (GetCookie), over a
// keep-alive connection, for a request with one cookie, with a browser's
// four (benchBrowserRequest's), and with sixteen (a site with analytics
// and consent cookies). Each has an "unread" twin: the same request to a
// handler that reads no cookie, so read minus unread is everything
// request-cookie parsing costs per request, the most any change to it
// could save. The gate for P-03 (2026-12-17), which replaced net/http's
// parse with a port of it: before, read minus unread was 5.0 % / 4.3 % /
// 12.6 % of ns/op (single / browser / sixteen); after, over 20 interleaved
// rounds, sixteen-read -8.0 % ns/op and -15.1 % CPU (40 -> 4 allocs),
// single and browser unchanged in time (-1.1 %, +0.3 %; CPU -3.8 %,
// -4.5 %).

import (
	"fmt"
	"strings"
	"testing"
)

func BenchmarkGetCookie(b *testing.B) {
	many := make([]string, 16)
	for i := range many {
		many[i] = fmt.Sprintf("c%02d=%016x", i, uint64(i)*0x9e3779b97f4a7c15)
	}
	many[7] = "session=6f1c2b9e8a7d4c3b2a19f0e8d7c6b5a4"
	cases := []struct{ name, cookie string }{
		{"single", "session=6f1c2b9e8a7d4c3b2a19f0e8d7c6b5a4"},
		{"browser", "session=6f1c2b9e8a7d4c3b2a19f0e8d7c6b5a4; theme=dark; _ga=GA1.1.1234567890.1731300000; consent=1"},
		{"sixteen", strings.Join(many, "; ")},
	}
	setup := func(s *Server) {
		s.Get("/read", func(ctx Context) error {
			v, err := ctx.GetCookie("session")
			if err != nil {
				return err
			}
			return ctx.WriteString(v[:2])
		})
		s.Get("/unread", func(ctx Context) error { return ctx.WriteString("6f") })
	}
	for _, c := range cases {
		for _, path := range []string{"read", "unread"} {
			b.Run(c.name+"-"+path, func(b *testing.B) {
				benchKeepAlive(b, false, setup, "GET /"+path+" HTTP/1.1\r\nHost: bench\r\nCookie: "+c.cookie+"\r\n\r\n")
			})
		}
	}
}
