package rweb

// Handshake and cookie headers read the way HTTP defines them (R-06): a
// WebSocket handshake is a GET; Connection, Upgrade and
// Sec-WebSocket-Extensions are comma lists that may be split over several
// lines, matched token by token; every Cookie line counts.

import (
	"bufio"
	"io"
	"net/http"
	"strings"
	"testing"
)

// wsHeaders are the handshake headers other than Upgrade and Connection.
const wsHeaders = "Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n"

// Only a GET is a handshake (RFC 6455 §4.1). A POST carrying the headers
// was taken for one, so Proxy buffered its body whole, whatever its size,
// and kept the upgrade for the upstream.
func TestUpgradeRequiresGet(t *testing.T) {
	s := NewServer()
	for _, m := range []string{"GET", "POST", "PUT", "HEAD", "OPTIONS"} {
		ctx := s.newContext()
		ctx.request.method = m
		ctx.request.headers = append(ctx.request.headers,
			Header{Key: "Upgrade", Value: "websocket"},
			Header{Key: "Connection", Value: "Upgrade"},
			Header{Key: "Sec-WebSocket-Key", Value: "dGhlIHNhbXBsZSBub25jZQ=="},
			Header{Key: "Sec-WebSocket-Version", Value: "13"})
		if got, want := ctx.IsWebSocketUpgrade(), m == "GET"; got != want {
			t.Errorf("%s with handshake headers: IsWebSocketUpgrade = %v, want %v", m, got, want)
		}
	}
}

// Through Proxy, a POST with handshake headers is an ordinary request: its
// Upgrade and Connection are hop-by-hop and not passed on, and its body goes
// as any body does.
func TestProxyPostWithUpgradeHeadersIsNoHandshake(t *testing.T) {
	up := NewServer()
	up.Post("/echo", func(ctx Context) error {
		r := ctx.Request()
		return ctx.WriteString("upgrade=" + r.Header("Upgrade") + " body=" + string(r.Body()))
	})
	target := "http://" + serveTest(t, up, transports[0])
	_, addr := proxyFront(t, target)

	c := dialTest(t, addr, transports[0])
	writeAll(t, c, "POST /up/echo HTTP/1.1\r\nHost: front.test\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		wsHeaders+"Content-Length: 5\r\n\r\nhello")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "upgrade= body=hello" {
		t.Fatalf("got %d %q, want 200 \"upgrade= body=hello\"", resp.StatusCode, body)
	}
}

// Connection and Upgrade are lists (RFC 9110 §7.6.1, §7.8), and a list may
// be sent over several lines, which mean the same as one line joined with
// commas (§5.3). Each is matched token by token: "x-upgrade" is not
// "upgrade". Sec-WebSocket-Extensions is a list too, and an offer on its
// second line is as good as one on the first. A refused handshake gets the
// status rejectWebSocketRequest gives by the same reading: 400 when Upgrade
// lists websocket (an incomplete handshake), 426 when it does not.
func TestWebSocketHandshakeHeaderLists(t *testing.T) {
	s := NewServer()
	s.WebSocketWithOptions("/ws", WSOptions{Compression: true}, func(ws *WSConn) error {
		_, err := ws.ReadMessage()
		return err
	})
	addr := serveTest(t, s, transports[0])

	cases := []struct {
		name, lines string
		upgrade     bool
		deflate     bool
		status      int // checked when not 0
	}{
		{"one line each", "Upgrade: websocket\r\nConnection: Upgrade\r\n", true, false, 0},
		{"Connection list on one line", "Upgrade: websocket\r\nConnection: keep-alive, Upgrade\r\n", true, false, 0},
		{"Connection over two lines", "Upgrade: websocket\r\nConnection: keep-alive\r\nConnection: Upgrade\r\n", true, false, 0},
		{"Upgrade over two lines", "Upgrade: h2c\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n", true, false, 0},
		{"Connection: x-upgrade", "Upgrade: websocket\r\nConnection: x-upgrade\r\n", false, false, 400},
		{"Connection: upgraded", "Upgrade: websocket\r\nConnection: upgraded\r\n", false, false, 400},
		{"Upgrade: websocket2", "Upgrade: websocket2\r\nConnection: Upgrade\r\n", false, false, 426},
		{"Upgrade over two lines, no upgrade in Connection", "Upgrade: h2c\r\nUpgrade: websocket\r\nConnection: keep-alive\r\n", false, false, 400},
		{"extensions on one line", "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Extensions: x-other, permessage-deflate\r\n", true, true, 0},
		{"extensions over two lines", "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Extensions: x-other\r\nSec-WebSocket-Extensions: permessage-deflate\r\n", true, true, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := dialTest(t, addr, transports[0])
			writeAll(t, c, "GET /ws HTTP/1.1\r\nHost: test\r\n"+tc.lines+wsHeaders+"\r\n")
			resp, err := http.ReadResponse(bufio.NewReader(c), nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := resp.StatusCode == http.StatusSwitchingProtocols; got != tc.upgrade {
				t.Fatalf("status %d, want an upgrade: %v", resp.StatusCode, tc.upgrade)
			}
			if tc.status != 0 && resp.StatusCode != tc.status {
				t.Errorf("status %d, want %d", resp.StatusCode, tc.status)
			}
			ext := resp.Header.Get("Sec-WebSocket-Extensions")
			if got := strings.HasPrefix(ext, "permessage-deflate"); got != tc.deflate {
				t.Errorf("Sec-WebSocket-Extensions %q, want deflate: %v", ext, tc.deflate)
			}
		})
	}
}

// Every Cookie line is read. RFC 6265 §5.4 has a user agent send one, but
// an intermediary may split them, and net/http reads them all.
func TestCookiesFromEveryLine(t *testing.T) {
	s := NewServer()
	s.Get("/", func(ctx Context) error {
		var out []string
		for _, name := range []string{"a", "b", "c"} {
			v, err := ctx.GetCookie(name)
			if err != nil {
				v = "-"
			}
			out = append(out, name+"="+v)
		}
		return ctx.WriteString(strings.Join(out, " "))
	})
	res := s.Request("GET", "/", []Header{{Key: "Cookie", Value: "a=1"}, {Key: "cookie", Value: "b=2; c=3"}}, nil)
	if got := string(res.Body()); got != "a=1 b=2 c=3" {
		t.Fatalf("cookies %q, want \"a=1 b=2 c=3\"", got)
	}
}
