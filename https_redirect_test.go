package rweb

// Tests for the plain-HTTP side of a TLS site (https_redirect.go):
// HTTPSRedirectHandler, ACMEWebrootHandler, and RunWithHttpsRedirect built on
// them. The handler tests run through httptest (they are net/http handlers);
// the RunWithHttpsRedirect test uses real loopback listeners, plain and TLS,
// and follows the redirect to the TLS side to prove the target is reachable.

import (
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	stdctx "context"
)

// writeChallenge drops a token file where certbot --webroot would.
func writeChallenge(t *testing.T, webroot, token, body string) {
	t.Helper()
	dir := filepath.Join(webroot, ".well-known", "acme-challenge")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, token), []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
}

// A realistic token: 43 base64url characters.
const testACMEToken = "Xk3_Zl-9aBcDeFgHiJkLmNoPqRsTuVwXyZ01234567"

// The redirect drops the port the request came in on, carries a non-default
// HTTPS port, keeps IPv6 literals bracketed, and builds the path from the
// parsed URL rather than the raw request-target.
func TestHTTPSRedirectHandler(t *testing.T) {
	cases := []struct {
		name, tlsPort, host, target, want string
	}{
		{"explicit :80 dropped", "443", "example.org:80", "/a?b=1", "https://example.org/a?b=1"},
		{"empty port is 443", "", "example.org", "/a", "https://example.org/a"},
		{"non-default port carried", "8443", "example.org", "/a?b=1", "https://example.org:8443/a?b=1"},
		{"request port replaced", "8443", "example.org:8080", "/", "https://example.org:8443/"},
		{"ipv6 with port", "443", "[2001:db8::1]:80", "/x", "https://[2001:db8::1]/x"},
		{"ipv6 without port", "443", "[2001:db8::1]", "/x", "https://[2001:db8::1]/x"},
		{"ipv6 to non-default port", "8443", "[2001:db8::1]:80", "/x", "https://[2001:db8::1]:8443/x"},
		{"root", "443", "example.org", "/", "https://example.org/"},
		{"escaped path kept escaped", "443", "example.org", "/a%2Fb?q=%20", "https://example.org/a%2Fb?q=%20"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			req.Host = tc.host
			rec := httptest.NewRecorder()
			HTTPSRedirectHandler(tc.tlsPort).ServeHTTP(rec, req)
			if rec.Code != http.StatusMovedPermanently {
				t.Fatalf("code = %d, want 301", rec.Code)
			}
			if got := rec.Header().Get("Location"); got != tc.want {
				t.Fatalf("Location = %q, want %q", got, tc.want)
			}
		})
	}
}

// An absolute-form request-target ("GET http://host/path HTTP/1.1") must
// redirect to the path, not to the target glued onto the host. The old
// RunWithHttpsRedirect built the URL from r.RequestURI and got this wrong.
func TestHTTPSRedirectHandlerAbsoluteForm(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://example.org/a?b=1", nil)
	req.RequestURI = "http://example.org/a?b=1" // as net/http leaves it for absolute form
	rec := httptest.NewRecorder()
	HTTPSRedirectHandler("443").ServeHTTP(rec, req)
	if got, want := rec.Header().Get("Location"), "https://example.org/a?b=1"; got != want {
		t.Fatalf("Location = %q, want %q", got, want)
	}
}

// HTTP/1.0 may omit Host. With nowhere to send the client, the answer is 400,
// not a redirect to "https:///path".
func TestHTTPSRedirectHandlerNoHost(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/a", nil)
	req.Host = ""
	rec := httptest.NewRecorder()
	HTTPSRedirectHandler("443").ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Fatalf("Location = %q, want none", loc)
	}
}

// The port-80 handler must serve certbot's challenge files (so renewals work
// with the site up), refuse to be a general file server, and hand the rest on.
func TestACMEWebrootHandler(t *testing.T) {
	webroot := t.TempDir()
	writeChallenge(t, webroot, testACMEToken, testACMEToken+".keyauth")
	// Secrets beside the challenge dir and in the webroot itself must stay
	// unreachable.
	if err := os.WriteFile(filepath.Join(webroot, "secret.txt"), []byte("nope"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(webroot, ".well-known", "acme-challenge", ".hidden"), []byte("nope"), 0644); err != nil {
		t.Fatal(err)
	}

	h := ACMEWebrootHandler(webroot, HTTPSRedirectHandler("443"))

	cases := []struct {
		name, target string
		wantCode     int
		wantBody     string // checked when non-empty
		wantLocation string // checked when non-empty
	}{
		{"valid token is served", acmeChallengePath + testACMEToken, http.StatusOK, testACMEToken + ".keyauth", ""},
		{"unknown token is 404", acmeChallengePath + "missingToken123", http.StatusNotFound, "", ""},
		{"empty token is 404", acmeChallengePath, http.StatusNotFound, "", ""},
		{"encoded traversal is 404", acmeChallengePath + "..%2F..%2Fsecret.txt", http.StatusNotFound, "", ""},
		{"nested path is 404", acmeChallengePath + "a/b", http.StatusNotFound, "", ""},
		{"dotted name is 404", acmeChallengePath + "secret.txt", http.StatusNotFound, "", ""},
		{"dotfile is 404", acmeChallengePath + ".hidden", http.StatusNotFound, "", ""},
		{"other paths go to next", "/sermons?page=2", http.StatusMovedPermanently, "", "https://example.org/sermons?page=2"},
		{"challenge dir without slash goes to next", "/.well-known/acme-challenge", http.StatusMovedPermanently, "", "https://example.org/.well-known/acme-challenge"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://example.org"+tc.target, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != tc.wantCode {
				t.Fatalf("code = %d, want %d", rec.Code, tc.wantCode)
			}
			if tc.wantBody != "" && rec.Body.String() != tc.wantBody {
				t.Fatalf("body = %q, want %q", rec.Body.String(), tc.wantBody)
			}
			if tc.wantLocation != "" && rec.Header().Get("Location") != tc.wantLocation {
				t.Fatalf("Location = %q, want %q", rec.Header().Get("Location"), tc.wantLocation)
			}
		})
	}
}

// validACMEToken accepts the base64url alphabet only, up to 256 bytes.
func TestValidACMEToken(t *testing.T) {
	for _, ok := range []string{"abc", "A-Z_0-9", testACMEToken, strings.Repeat("a", 256)} {
		if !validACMEToken(ok) {
			t.Errorf("validACMEToken(%q) = false, want true", ok)
		}
	}
	for _, bad := range []string{"", ".", "..", "a/b", "a.b", "a b", "a%2F", "a\\b", "é", strings.Repeat("a", 257)} {
		if validACMEToken(bad) {
			t.Errorf("validACMEToken(%q) = true, want false", bad)
		}
	}
}

// RunWithHttpsRedirect's handler takes its port from TLS.RedirectPort when
// set, else from the TLS listener's bound port, and adds the ACME webroot
// only when one is configured.
func TestRedirectorHandlerPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	_, boundPort, _ := net.SplitHostPort(ln.Addr().String())

	cases := []struct {
		name         string
		tls          TLSCfg
		wantLocation string
	}{
		{"bound port", TLSCfg{TLSAddr: "127.0.0.1:0"}, "https://example.org:" + boundPort + "/a"},
		{"RedirectPort 443 wins", TLSCfg{TLSAddr: "127.0.0.1:0", RedirectPort: "443"}, "https://example.org/a"},
		{"RedirectPort other wins", TLSCfg{TLSAddr: "127.0.0.1:0", RedirectPort: "9443"}, "https://example.org:9443/a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewServer(ServerOptions{TLS: tc.tls})
			req := httptest.NewRequest(http.MethodGet, "http://example.org:80/a", nil)
			rec := httptest.NewRecorder()
			s.redirectorHandler(ln).ServeHTTP(rec, req)
			if got := rec.Header().Get("Location"); got != tc.wantLocation {
				t.Fatalf("Location = %q, want %q", got, tc.wantLocation)
			}
		})
	}

	// No webroot: a challenge path is redirected like anything else
	s := NewServer(ServerOptions{TLS: TLSCfg{RedirectPort: "443"}})
	req := httptest.NewRequest(http.MethodGet, "http://example.org"+acmeChallengePath+testACMEToken, nil)
	rec := httptest.NewRecorder()
	s.redirectorHandler(ln).ServeHTTP(rec, req)
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("challenge without webroot: code = %d, want 301", rec.Code)
	}
}

// End to end: RunWithHttpsRedirect on an ephemeral TLS port answers a
// challenge from the webroot, redirects the rest to that TLS port (dropping
// the :80 the client sent), and the redirect target serves the site.
func TestRunWithHttpsRedirectEndToEnd(t *testing.T) {
	webroot := t.TempDir()
	writeChallenge(t, webroot, testACMEToken, "keyauth")

	ready := make(chan struct{}, 1)
	redirectAddr := freeAddr(t)
	s := NewServer(ServerOptions{
		Address:   redirectAddr,
		ReadyChan: ready,
		TLS: TLSCfg{
			UseTLS:      true,
			TLSAddr:     "127.0.0.1:0",
			Config:      &tls.Config{Certificates: []tls.Certificate{testCert(t)}},
			ACMEWebroot: webroot,
		},
	})
	s.Get("/a", func(ctx Context) error { return ctx.WriteString("over tls") })

	done := make(chan error, 1)
	go func() { done <- s.RunWithHttpsRedirect() }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("RunWithHttpsRedirect returned early: %v", err)
	case <-time.After(waitFor):
		t.Fatal("RunWithHttpsRedirect not ready")
	}
	t.Cleanup(func() {
		ctx, cancel := stdctx.WithTimeout(stdctx.Background(), waitFor)
		defer cancel()
		_ = s.Shutdown(ctx)
		if err := recv(t, done, "RunWithHttpsRedirect to return"); err != nil {
			t.Errorf("RunWithHttpsRedirect: %v", err)
		}
	})
	_, tlsPort, _ := net.SplitHostPort(s.GetListenAddr())

	client := &http.Client{
		Timeout:       waitFor,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, // self-signed test cert
		},
	}
	get := func(host, path string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "http://"+redirectAddr+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	// Challenge answered from the webroot
	resp := get("example.org", acmeChallengePath+testACMEToken)
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "keyauth" {
		t.Fatalf("challenge: %d %q, want 200 \"keyauth\"", resp.StatusCode, body)
	}

	// Redirect: the client's :80 is dropped and the TLS listener's port added
	resp = get("example.org:80", "/a?b=1")
	if want := "https://example.org:" + tlsPort + "/a?b=1"; resp.StatusCode != http.StatusMovedPermanently ||
		resp.Header.Get("Location") != want {
		t.Fatalf("redirect: %d Location %q, want 301 %q", resp.StatusCode, resp.Header.Get("Location"), want)
	}

	// The same redirect for a loopback host is one the client can follow
	resp = get("127.0.0.1", "/a")
	loc := resp.Header.Get("Location")
	if want := "https://127.0.0.1:" + tlsPort + "/a"; loc != want {
		t.Fatalf("Location = %q, want %q", loc, want)
	}
	final, err := client.Get(loc)
	if err != nil {
		t.Fatalf("following the redirect: %v", err)
	}
	defer final.Body.Close()
	body, _ = io.ReadAll(final.Body)
	if final.StatusCode != http.StatusOK || string(body) != "over tls" {
		t.Fatalf("redirect target: %d %q, want 200 \"over tls\"", final.StatusCode, body)
	}
}
