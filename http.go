package rweb

import (
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rohanthewiz/rweb/consts"
)

// isValidRequestMethod returns true if the given string is a valid HTTP request method.
func isValidRequestMethod(method string) bool {
	switch method {
	case consts.MethodGet, consts.MethodHead, consts.MethodPost, consts.MethodPut,
		consts.MethodDelete, consts.MethodConnect, consts.MethodOptions, consts.MethodTrace, consts.MethodPatch:
		return true
	default:
		return false
	}
}

// parseURL parses a request target and returns the scheme, host, path and query.
// Though we could have used the standard URL package we wanted to maintain fine control.
//
// The target arrives in one of the forms of RFC 9112 §3.2:
//
//	origin-form     /path?query                   nearly every request
//	absolute-form   scheme://host/path?query      proxies, some clients
//	                scheme://host?query           (empty path: "/")
//	authority-form  host:port                     CONNECT; kept as the path
//	asterisk-form   *                             OPTIONS *; kept as the path
//
// Only an absolute-form target yields a scheme and host, and they are looked
// for only before the first "?". The query is data: a target such as
// "/redirect?url=http://evil.com/admin" used to be split at the "://" inside
// the query, which routed it to /admin with host "evil.com" — a different
// route from the one any proxy in front, applying path rules, had seen.
func parseURL(url string, urlOpts URLOptions) (scheme string, host string, path string, query string) {
	// A target starting with "/" is origin-form and cannot carry a scheme or
	// host, so the scan for "://" is skipped altogether. This is the hot
	// path, and also the one the misrouting above came through.
	if !strings.HasPrefix(url, "/") {
		beforeQuery := url
		if q := strings.IndexByte(url, consts.RuneQuestion); q != -1 {
			beforeQuery = url[:q]
		}

		if schemeEndPos := strings.Index(beforeQuery, consts.SchemeDelimiter); schemeEndPos != -1 {
			scheme = url[:schemeEndPos]
			url = url[schemeEndPos+len(consts.SchemeDelimiter):]

			// The authority runs to the first "/" or "?", whichever comes
			// first. Stopping only at "/" would read
			// "http://a.com?u=http://b/c" as host "a.com?u=http:".
			// With neither, the whole rest is the host and the path is
			// empty (fixed up to "/" below).
			if authEnd := strings.IndexAny(url, "/?"); authEnd != -1 {
				host = url[:authEnd]
				url = url[authEnd:]
			} else {
				host = url
				url = ""
			}
		}
		// No scheme: authority-form ("host:port") or asterisk-form ("*"), or a
		// malformed target. None of these names a host for routing purposes,
		// so the target is left whole as the path. In particular a target
		// such as "evil.com/admin" is not split into host and path: a host
		// is taken only from an absolute-form target.
	}

	queryPos := strings.IndexByte(url, consts.RuneQuestion)
	if queryPos != -1 {
		path = url[:queryPos]
		query = url[queryPos+1:] // safe even when '?' is the last char (yields "")
	} else {
		path = url
	}

	// FIXUPS

	if lnPath := len(path); lnPath == 0 {
		path = "/"
	} else { // Trailing slash removal
		if !urlOpts.KeepTrailingSlashes && lnPath > 1 && strings.HasSuffix(path, "/") {
			path = path[:lnPath-1]
		}
	}

	// host is left empty when the URL has none, which is the usual case: a
	// browser sends the origin-form target ("GET /path") and names the host
	// in the Host header instead. The caller resolves that (see
	// Server.handleRequest); defaulting here would hide the difference
	// between "the request line said localhost" and "it said nothing".

	return
}

// hasToken reports whether the comma-separated header value v lists token,
// compared case-insensitively ("keep-alive, Upgrade" lists "upgrade"). It
// is for list-valued headers such as Connection (RFC 9110 §5.6.1), whose
// tokens may come in any case and with optional whitespace around commas.
// A substring test would also find "close" in "x-close-later"; this walks the
// list without allocating.
func hasToken(v, token string) bool {
	for v != "" {
		var item string
		item, v, _ = strings.Cut(v, ",")
		if strings.EqualFold(strings.TrimSpace(item), token) {
			return true
		}
	}
	return false
}

// headerHasToken reports whether any line of the header named name lists
// token, by hasToken's rule (comma list, case-insensitive, whole tokens).
//
// A list header may be sent over several lines, which mean the same as one
// line with the values joined by commas (RFC 9110 §5.3), so every line is
// looked at, not only the first, as Header(name) would. Joining them first
// would cost an allocation for nothing: a token never spans two lines.
//
//	Connection: keep-alive      headerHasToken(h, "Connection", "upgrade") = true
//	Connection: Upgrade
//	Connection: x-upgrade       = false (a token is matched whole)
func headerHasToken(headers []Header, name, token string) bool {
	for _, h := range headers {
		if strings.EqualFold(h.Key, name) && hasToken(h.Value, token) {
			return true
		}
	}
	return false
}

// isValidHeaderKey reports whether k is a legal header field name:
//
//	field-name = token                                     (RFC 9110 §5.1)
//	token      = 1*tchar
//	tchar      = "!" / "#" / "$" / "%" / "&" / "'" / "*" / "+" / "-" / "." /
//	             "^" / "_" / "`" / "|" / "~" / DIGIT / ALPHA
//
// Anything else — space, ":", CR, LF, NUL, a non-ASCII byte, an empty name —
// either breaks the "Name: value" line it is written into or makes a client
// read it differently from the server. Like isValidHostHeader it is a byte
// loop rather than a regexp or net/http's validator, so it allocates nothing.
func isValidHeaderKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) != -1:
		default:
			return false
		}
	}
	return true
}

// isValidHeaderValue reports whether v, a request header value with its line
// ending removed (optional whitespace still on), holds no control byte other
// than HTAB:
//
//	field-value   = *field-content                        (RFC 9110 §5.5)
//	field-content = field-vchar [ 1*( SP / HTAB / field-vchar ) field-vchar ]
//	field-vchar   = VCHAR / obs-text          (0x21-0x7E, 0x80-0xFF)
//
// So 0x00-0x08, 0x0A-0x1F and 0x7F are refused: NUL, a bare CR, VT, FF, ESC
// and the rest. RFC 9110 lets a recipient either reject such a value or (for
// CR, LF and NUL) replace the bytes with SP. rweb rejects, with 400, as
// net/http does (httpguts.ValidHeaderFieldValue), for the reason the framing
// checks refuse rather than resolve (request_framing.go): a proxy in front
// that strips or replaces the bytes, and a handler here that sees them,
// would be reading two different heads; and a value that reaches a handler
// with an ESC or a NUL in it is a log-injection or truncation hazard for
// whatever the handler passes it on to. obs-text (bytes 0x80 and up) is
// kept: UTF-8 in header values is common and harmless to framing.
//
// A byte loop, like isValidHeaderKey, so it allocates nothing.
func isValidHeaderValue(v string) bool {
	for i := 0; i < len(v); i++ {
		if c := v[i]; c < ' ' && c != '\t' || c == 0x7f {
			return false
		}
	}
	return true
}

// isBlankLine reports whether line, as lineReader returns it (ending
// included), is the empty line that ends a request head or a chunked body's
// trailers: CRLF, or a bare LF.
//
// RFC 9112 §2.2 lets a recipient take a lone LF as a line ending, and rweb
// does for the request line, header lines and chunk-size lines; it took
// only CRLF for the empty line, though, which made a head written with LF
// throughout a 400 and, worse, left a chunked body's trailers open after a
// bare-LF empty line: the next pipelined request was then read as more
// trailer lines and swallowed, where a proxy in front that takes LF saw
// two requests (N-077). Accepting LF here as well keeps every line ending
// read the same way. Nothing becomes ambiguous by it: a parser that refuses
// bare LF refuses such a head as a whole, and one that accepts it ends the
// head (or the trailers) on the same line rweb now does.
func isBlankLine(line string) bool {
	return line == "\r\n" || line == "\n"
}

// isValidRequestLine reports whether line, a request line with its ending
// removed, has the shape serveConn accepts:
//
//	request-line = method SP request-target SP HTTP-version   (RFC 9112 §3)
//	             | method SP request-target           (no version: served as 1.1)
//
// that is, one or two single spaces, the last field non-empty, and no control
// byte anywhere (HTAB, VT, FF and a bare CR included: RFC 9112 §3 notes that
// some parsers split on those as if they were SP). The fields themselves are
// checked by the caller (method, empty target).
//
// Why strict: serveConn splits at the first and the last space, so a third
// space used to stay inside the target ("GET /a b HTTP/1.1" reached a "/a b"
// route) or start it (two spaces after the method looked up " /x"). RFC 9112
// §3 says a recipient SHOULD NOT autocorrect an invalid request line and
// then process it, since such a line may be crafted to get past a filter in
// front that splits it differently, and §3.2 allows no whitespace in the
// target. net/http refuses the same lines, with 400.
func isValidRequestLine(line string) bool {
	spaces := 0
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case c == ' ':
			if spaces++; spaces > 2 {
				return false
			}
		case c < ' ' || c == 0x7f:
			return false
		}
	}
	// "GET /x " would otherwise be a request with an empty version field.
	return spaces > 0 && line[len(line)-1] != ' '
}

// headerValueBreakers are the bytes that must not reach the wire inside a
// header value: CR and LF end the line (and so let the value start a header
// of its own), and NUL truncates the line in some C-based parsers.
const headerValueBreakers = "\r\n\x00"

// sanitizeHeaderValue returns v with each CR, LF and NUL replaced by a space,
// which is what net/http does to response header values. Replacing rather
// than rejecting keeps the header (a redirect still redirects, to a URL that
// no longer smuggles a second header) and keeps the byte count, so offsets a
// caller computed still hold.
//
// The value is almost always clean, so the common path is one IndexAny scan
// that returns v itself: no allocation. Only a dirty value is copied.
func sanitizeHeaderValue(v string) string {
	i := strings.IndexAny(v, headerValueBreakers)
	if i == -1 {
		return v
	}
	b := []byte(v)
	for ; i < len(b); i++ {
		if c := b[i]; c == '\r' || c == '\n' || c == 0 {
			b[i] = ' '
		}
	}
	return string(b)
}

// isValidHostHeader reports whether v is an acceptable Host header value:
//
//	Host = uri-host [ ":" port ]        (RFC 9110 §7.2, RFC 3986 §3.2.2)
//
//	example.com          reg-name
//	example.com:8080     reg-name + port
//	127.0.0.1:8080       IPv4 (a subset of the reg-name alphabet)
//	[::1]:8080           IP-literal + port
//	""                   legal: the target URI has no authority
//
// This is a character-class check, not a resolver: it does not decide whether
// the name is a plausible DNS name, only that it cannot carry anything that
// would change meaning when echoed — whitespace, control bytes, "/", "\",
// "?", "#", "@", or a stray ":" or bracket. It is hand-rolled rather than
// delegated to net/url because it runs on every request and allocates nothing.
func isValidHostHeader(v string) bool {
	if v == "" {
		return true
	}

	host, port := v, ""
	if v[0] == '[' {
		// IP-literal: everything up to the closing bracket is the address;
		// what follows may only be ":port". The address alphabet is hex
		// digits, ":" and "." (for an embedded IPv4 tail). Zone IDs ("%eth0")
		// are not valid in a Host header and so are not admitted.
		end := strings.IndexByte(v, ']')
		if end < 2 { // no "]" at all, or the empty literal "[]"
			return false
		}
		for i := 1; i < end; i++ {
			c := v[i]
			isHex := c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
			if !isHex && c != ':' && c != '.' {
				return false
			}
		}
		rest := v[end+1:]
		if rest == "" {
			return true
		}
		if rest[0] != ':' {
			return false
		}
		host, port = "", rest[1:]
	} else if colon := strings.IndexByte(v, ':'); colon != -1 {
		// Outside brackets the first ":" must be the port delimiter, so any
		// further ":" ends up in the port and fails the digit check below.
		host, port = v[:colon], v[colon+1:]
		if host == "" {
			return false // ":8080" — a port with no host
		}
	}

	// port = *DIGIT — an empty port ("example.com:") is legal per the grammar.
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}

	// reg-name = *( unreserved / pct-encoded / sub-delims )
	for i := 0; i < len(host); i++ {
		c := host[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("-._~%!$&'()*+,;=", c) != -1:
		default:
			return false
		}
	}
	return true
}

// statusText is the reason phrase for code: consts.StatusTextFromCode, which
// keeps RFC 9110's names (416 "Range Not Satisfiable", where net/http still
// says "Requested Range Not Satisfiable"), then http.StatusText for the many
// codes that table lacks (413, 422, 429, ...), then "" for a code nobody
// names (a handler's 299, say).
func statusText(code int) string {
	if st, ok := consts.StatusTextFromCode[code]; ok {
		return st
	}
	return http.StatusText(code)
}

// appendStatusLine appends a response's status line to b:
//
//	status-line = HTTP-version SP status-code SP [ reason-phrase ] CRLF   (RFC 9112 §4)
//
// The space after the code is there even when the reason is empty: it is
// part of the grammar, and "HTTP/1.1 299\r\n" (what rweb used to send for a
// code missing from its table, 429 included) is a malformed line that
// clients merely tolerate. The code goes in through strconv.AppendInt, so
// writing it allocates nothing; strconv.Itoa allocated a string for every
// code of 100 or more, i.e. once per response.
func appendStatusLine(b []byte, code int) []byte {
	b = append(b, consts.HTTP1...)
	b = append(b, ' ')
	b = strconv.AppendInt(b, int64(code), 10)
	b = append(b, ' ')
	b = append(b, statusText(code)...)
	return append(b, consts.CRLF...)
}

// dateLine is a complete "Date: <IMF-fixdate>\r\n" header line and the Unix
// second it was formatted for.
type dateLine struct {
	unix int64
	line []byte
	// value is the date alone, for code that sets Date as a header rather
	// than appending the line (file responses, which a synthetic
	// s.Request reads back from the header list). Formatted with line,
	// once a second, so setting it costs no allocation.
	value string
}

// cachedDateLine is the most recently formatted Date line, shared by every
// connection (see appendDateLine).
var cachedDateLine atomic.Pointer[dateLine]

// appendDateLine appends the Date header line for now to b.
//
// RFC 9110 §6.6.1: an origin server with a clock MUST send Date on its 2xx,
// 3xx and 4xx responses (and may on the others); caches use it to compute a
// response's age. rweb used to send it only on file responses.
//
// The value only changes once a second, so formatting it for every response
// would be wasted work: the line is formatted once per second and the same
// bytes are copied in for every response in that second. The cache is one
// atomic pointer to an immutable value, read lock-free on every response;
// when the second has moved on, whichever goroutine notices formats the new
// line and swaps it in (two that race both store a correct line, and the
// later store simply wins). No timer goroutine keeps it fresh: a server
// with no traffic does no work for it. Costs one time.Now per response and
// one small allocation per second under load.
//
// IMF-fixdate (http.TimeFormat) is fixed-width, so every response's head
// keeps the same length from one second to the next.
func appendDateLine(b []byte, now time.Time) []byte {
	return append(b, currentDate(now).line...)
}

// cachedDateValue is the Date header's value for now (IMF-fixdate), from
// the same per-second cache as appendDateLine: what setFileHeaders and a
// file's 304 send, which used to format the time (and allocate a string)
// for every response.
func cachedDateValue(now time.Time) string {
	return currentDate(now).value
}

// currentDate returns the cached Date for now's second, formatting and
// storing a new one when the second has moved on (see appendDateLine for
// why a race here is harmless).
func currentDate(now time.Time) *dateLine {
	sec := now.Unix()
	if d := cachedDateLine.Load(); d != nil && d.unix == sec {
		return d
	}
	prefix := len(consts.HeaderDate) + len(consts.ColonSpace)
	line := make([]byte, 0, prefix+len(http.TimeFormat)+len(consts.CRLF))
	line = append(line, consts.HeaderDate...)
	line = append(line, consts.ColonSpace...)
	line = now.UTC().AppendFormat(line, http.TimeFormat)
	line = append(line, consts.CRLF...)
	d := &dateLine{unix: sec, line: line, value: string(line[prefix : len(line)-len(consts.CRLF)])}
	cachedDateLine.Store(d)
	return d
}
