package rweb

// The plain-HTTP side of a TLS site: what port 80 does once the site itself
// is served over HTTPS. Two jobs, in this order:
//
//	           plain HTTP (Address, usually :80)
//	┌───────────────────────────────────────────────────────┐
//	│ GET /.well-known/acme-challenge/<token>               │
//	│   ACMEWebrootHandler: <webroot>/.well-known/          │
//	│   acme-challenge/<token> → 200 text/plain, else 404   │
//	│ anything else                                         │
//	│   HTTPSRedirectHandler: 301 https://<host>[:port]<uri>├──▶ TLS listener
//	└───────────────────────────────────────────────────────┘
//
// Both are net/http handlers, not rweb routes. Port 80 is served by a
// net/http server (RunWithHttpsRedirect's redirector, or one the app runs
// itself), so the handlers compose with other net/http wrappers, most
// usefully autocert.Manager.HTTPHandler, which answers its own in-memory
// HTTP-01 tokens and passes everything else to the handler it wraps:
//
//	go http.ListenAndServe(":80", m.HTTPHandler(rweb.HTTPSRedirectHandler("8443")))
//
// Unattended certbot renewal with the site up (cert files, not autocert):
//
//	certbot.timer → certbot renew --webroot -w <webroot>
//	  → writes <webroot>/.well-known/acme-challenge/<token>
//	  → Let's Encrypt fetches it over port 80 (ACMEWebrootHandler)
//	  → certbot writes new files; a TLS.Config whose GetCertificate
//	    reloads them on change serves the new pair, no restart
//
// These came from the church CMS (github.com/rohanthewiz/church, tls.go),
// which ran them on its own port-80 listener before rweb had them.

import (
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// acmeChallengePath is the URL path prefix under which an ACME CA fetches
// HTTP-01 challenge responses (RFC 8555 §8.3).
const acmeChallengePath = "/.well-known/acme-challenge/"

// HTTPSRedirectHandler returns a net/http handler that answers every request
// with a 301 to the same host, path and query over https, on tlsPort.
//
// tlsPort is the port browsers should use for HTTPS. "" or "443" leaves the
// port out of the URL; any other value is written into it
// (https://example.org:8443/...). The port the request came in on is always
// dropped, so a client that sent Host: example.org:80 is not sent to
// https://example.org:80, where nothing speaks TLS.
//
// The host comes from the request's Host header, which net/http has already
// checked for well-formedness. Sending a client to the host it asked for is
// not an open redirect: an attacker who can set a victim's Host header can
// already choose where that request goes. A request with no Host at all
// (HTTP/1.0 allows it) gets 400, since there is nowhere to send it.
//
// 301, not 308: browsers repeat a 301 as GET, which is what a plain-HTTP
// form post on a site that moved to HTTPS should do anyway, and it is what
// sites and search engines have long expected of the http → https hop.
func HTTPSRedirectHandler(tlsPort string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := redirectHostname(r.Host)
		if host == "" {
			http.Error(w, "missing Host header", http.StatusBadRequest)
			return
		}

		authority := host
		switch {
		case tlsPort != "" && tlsPort != "443":
			// JoinHostPort brackets an IPv6 literal: [2001:db8::1]:8443
			authority = net.JoinHostPort(host, tlsPort)
		case strings.Contains(host, ":"):
			// IPv6 literal on the default port still needs its brackets
			authority = "[" + host + "]"
		}

		// r.URL.RequestURI(), not r.RequestURI: the raw request-target may be
		// in absolute form ("GET http://host/path HTTP/1.1", legal and sent by
		// some proxies), which would otherwise produce
		// https://hosthttp://host/path.
		http.Redirect(w, r, "https://"+authority+r.URL.RequestURI(), http.StatusMovedPermanently)
	})
}

// redirectHostname returns the Host header's host without its port and
// without IPv6 brackets:
//
//	"example.org"        → "example.org"
//	"example.org:80"     → "example.org"
//	"[2001:db8::1]:80"   → "2001:db8::1"
//	"[2001:db8::1]"      → "2001:db8::1"   (no port: SplitHostPort fails)
//	""                   → ""
func redirectHostname(hostHeader string) string {
	if h, _, err := net.SplitHostPort(hostHeader); err == nil {
		return h
	}
	return strings.TrimSuffix(strings.TrimPrefix(hostHeader, "["), "]")
}

// ACMEWebrootHandler answers ACME HTTP-01 challenges from a certbot --webroot
// directory and hands every other request to next.
//
// certbot writes the key authorization to
// <webroot>/.well-known/acme-challenge/<token> just before it asks the CA to
// validate, and deletes it afterwards; this handler reads only that one file.
// It is deliberately not a general static file server: the token is checked
// against the ACME alphabet (base64url, RFC 8555 §8.3), which rules out "..",
// slashes and dotfiles, so nothing else under the webroot, or outside it,
// can be read through port 80. Anything that is not a valid, present token
// is a plain 404, which is also what the CA expects for a stale token.
//
// The check runs on r.URL.Path, which net/http has already percent-decoded,
// so an encoded slash ("..%2Fsecret") is refused as a slash, not passed on.
func ACMEWebrootHandler(webroot string, next http.Handler) http.Handler {
	challengeDir := filepath.Join(webroot, ".well-known", "acme-challenge")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, isChallenge := strings.CutPrefix(r.URL.Path, acmeChallengePath)
		if !isChallenge {
			next.ServeHTTP(w, r)
			return
		}
		if !validACMEToken(token) {
			http.NotFound(w, r)
			return
		}
		body, err := os.ReadFile(filepath.Join(challengeDir, token))
		if err != nil {
			// Missing (never written, or already cleaned up) or unreadable:
			// either way there is no answer to give.
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write(body)
	})
}

// validACMEToken reports whether token is a non-empty base64url string of
// sane length. Real tokens are ~43 characters; 256 is generous headroom.
func validACMEToken(token string) bool {
	if token == "" || len(token) > 256 {
		return false
	}
	for i := 0; i < len(token); i++ {
		switch c := token[i]; {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}
