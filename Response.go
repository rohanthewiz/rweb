package rweb

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/rohanthewiz/rweb/consts"
)

// Response is the interface for an HTTP response.
type Response interface {
	io.Writer
	io.StringWriter
	Body() []byte
	// Header returns the first value set for the header name, matched
	// case-insensitively ("content-type" finds "Content-Type").
	Header(string) string
	// SetHeader sets a header, replacing every value already set under the
	// same name, matched case-insensitively.
	SetHeader(key string, value string)
	// AddHeader appends a header without replacing existing values for the
	// same key — required for headers that legally repeat, like Set-Cookie.
	AddHeader(key string, value string)
	SetBody([]byte)
	SetStatus(int)
	Status() int
}

// response represents the HTTP response used in the given context.
type response struct {
	body    []byte
	headers []Header
	status  uint16

	// bodyStream, when set, is the tail of the body not yet read: the
	// response body is body followed by bodyStream, which is either exactly
	// bodyStreamSize bytes or, when bodyStreamSize is negative, everything
	// up to EOF. writeResponse copies it straight to the connection instead
	// of the handler reading it into memory first, so a large file or a
	// generated download (a database dump, an export) costs a copy buffer,
	// not its own size.
	//
	//	known size (>= 0)  Content-Length: len(body)+size, then body, then
	//	                   the stream. An *os.File goes out by sendfile(2)
	//	                   on plain TCP.
	//	unknown size (< 0) Transfer-Encoding: chunked, body and stream sent
	//	                   as chunks, ended by the zero-length chunk.
	//
	// The stream is pending, not hidden: anything that reads or changes the
	// body through this type (Body, Write, SetBody, ctx.Bytes, ...) first
	// pulls it into body with materializeBody, so a middleware that
	// rewrites the response after Next() sees the same bytes it always did
	// and only that request pays for the read. Whoever clears the field
	// closes the stream (when it is an io.Closer); Clean is the backstop.
	bodyStream     io.Reader
	bodyStreamSize int64

	// log is the server's Logger, set once when the pooled context is
	// built (newContext) and never cleared, as it is config, not request
	// state. Kept here rather than reached through the context because
	// response methods (SetHeader, materializeBody) have no way back to it.
	// Nil for a response built outside NewServer; logger() covers that.
	log Logger
}

// logger returns the server's Logger, or the default for a response not
// built by a server.
func (res *response) logger() Logger {
	return orDefaultLogger(res.log)
}

// Body returns the response body.
func (res *response) Body() []byte {
	res.materializeBody()
	return res.body
}

// setBodyStream makes r the tail of the body, to be streamed when the
// response is written: exactly size bytes of it, or all of it up to EOF
// when size is negative. The response owns r from here on and closes it
// if it is an io.Closer. A stream already pending is closed and replaced,
// as SetBody would replace an in-memory body.
func (res *response) setBodyStream(r io.Reader, size int64) {
	res.closeBodyStream()
	if size < 0 {
		size = -1 // one spelling of "unknown", so checks can compare to it
	}
	res.bodyStream = r
	res.bodyStreamSize = size
}

// bodyChunked reports whether the response goes out with chunked transfer
// encoding: only when a stream of unknown length is still pending.
func (res *response) bodyChunked() bool {
	return res.bodyStream != nil && res.bodyStreamSize < 0
}

// materializeBody reads a pending body stream into body, after whatever
// body already holds, and releases the stream. It is a nil check when
// nothing is pending, so every body accessor can call it unconditionally.
//
// If a sized stream comes up short (a file that shrank after it was
// opened) body keeps what was read, so Content-Length still matches the
// bytes sent. A read error is logged rather than returned because Body has
// no error result.
func (res *response) materializeBody() {
	if res.bodyStream == nil {
		return
	}
	r, size := res.bodyStream, res.bodyStreamSize
	res.bodyStream, res.bodyStreamSize = nil, 0
	defer closeStream(r)

	var err error
	if size < 0 {
		// Unknown length: grow as needed. bytes.Buffer starts with body's
		// bytes as its unread content and ReadFrom appends after them.
		buf := bytes.NewBuffer(res.body)
		_, err = buf.ReadFrom(r)
		res.body = buf.Bytes()
	} else {
		// Known length: never read past size, even if the source has more.
		// The size is not reserved at once: it is the app's word, or through
		// Proxy an upstream's Content-Length, and a stream that falls short
		// of it would leave the rest allocated for nothing. The buffer grows
		// with the bytes read (readFullGrow, declared_length.go), so a body
		// up to 64 KB is still one allocation (R-01).
		res.body, err = readFullGrow(r, res.body, size)
	}
	if err != nil {
		// The body is now short of what the stream promised and nothing
		// returns an error from here, so the line is the only trace.
		res.logger().Error("rweb: reading response body stream; body is short",
			"stream", streamName(r), "error", err)
	}
}

// closeBodyStream drops a pending body stream without reading it.
func (res *response) closeBodyStream() {
	if res.bodyStream != nil {
		closeStream(res.bodyStream)
		res.bodyStream, res.bodyStreamSize = nil, 0
	}
}

// closeStream closes r if it can be closed. Closing is how the producer
// behind a stream learns it is no longer wanted: the writer side of an
// io.Pipe gets io.ErrClosedPipe, an *os.File releases its descriptor.
func closeStream(r io.Reader) {
	if c, ok := r.(io.Closer); ok {
		_ = c.Close()
	}
}

// streamName names a stream in log lines: the file name for an *os.File
// (or anything else with a Name method), otherwise its type.
func streamName(r io.Reader) string {
	if n, ok := r.(interface{ Name() string }); ok {
		return n.Name()
	}
	return fmt.Sprintf("%T", r)
}

// Header returns the value of the first header named key, compared
// case-insensitively, as header names are (RFC 9110 §5.1).
func (res *response) Header(key string) (value string) {
	for _, header := range res.headers {
		if headerKeyEqual(header.Key, key) {
			return header.Value
		}
	}
	return
}

// headerKeyEqual reports whether two header names are the same name.
//
// Names are compared case-insensitively. The length check comes first: a
// stored name is an RFC 9110 token (acceptHeaderKey), so pure ASCII, and two
// ASCII names that differ in length cannot be equal. It also rejects most
// mismatches before EqualFold's per-byte loop, and stops EqualFold's Unicode
// folding from matching a non-ASCII lookup key to an ASCII name (the Kelvin
// sign U+212A folds to "k", but is three bytes long).
func headerKeyEqual(a, b string) bool {
	return len(a) == len(b) && strings.EqualFold(a, b)
}

// SetHeader sets a header
//
// SetHeader and AddHeader are the only ways into res.headers, which
// writeResponse copies to the wire verbatim as "Key: Value\r\n". So both
// enforce the header grammar here, on the way in, rather than at write
// time: Header() then reads back exactly what will be sent, and the write
// path stays a plain copy.
//
//   - A value with CR, LF or NUL has each replaced by a space. Values often
//     come from the request (ctx.Redirect(302, QueryParam("to"))), and a
//     decoded "%0d%0a" would otherwise end the line and let the client
//     append headers of its own, a Set-Cookie for instance.
//   - A key that is not an RFC 9110 token is dropped, with a log line. A bad
//     key is a programming error rather than client input, but there is no
//     safe way to send it, and no error result to report it through.
//
// Names match case-insensitively (headerKeyEqual), so
// SetHeader("content-type", ...) after WriteJSON replaces the Content-Type
// WriteJSON set rather than sending a second one. The replaced entry takes
// the new call's spelling of the name, so the last writer decides how it
// is sent, as it decides the value.
//
// "Set" replaces every value under the name, as net/http's Header.Set does:
// after AddHeader("X-A", "1"), AddHeader("x-a", "2"), a SetHeader("X-A", "3")
// leaves the one line "X-A: 3". The first match keeps its position (header
// order on the wire stays stable) and later ones are removed in place, with
// no allocation. Most calls find no match or one, so the compaction loop
// rarely does any work.
func (res *response) SetHeader(key string, value string) {
	if !res.acceptHeaderKey(key) {
		return
	}
	value = sanitizeHeaderValue(value)

	found := false
	kept := res.headers[:0]
	for _, header := range res.headers {
		if headerKeyEqual(header.Key, key) {
			if found {
				continue // a later duplicate: drop it
			}
			found = true
			header = Header{Key: key, Value: value}
		}
		kept = append(kept, header)
	}
	if !found {
		res.headers = append(res.headers, Header{Key: key, Value: value})
		return
	}
	// Zero the tail left behind by dropped duplicates, so the backing array
	// does not hold their strings past len (Clean relies on the same). With
	// a match nothing was appended, so kept is never longer than headers.
	clear(res.headers[len(kept):])
	res.headers = kept
}

// declaredContentLength returns the length in the first Content-Length
// header the handler set, or -1 when there is none or its value is not a
// valid length (surrounding spaces and tabs are allowed, as optional
// whitespace around a field value is; RFC 9110 §5.5).
//
// writeResponse uses it for a HEAD reply with nothing in the body and no
// stream, where only the handler can know the length GET would send (an
// explicit s.Head route). The header itself is never copied to the wire:
// the server writes Content-Length from this number, so even a value set
// twice with AddHeader leaves exactly one line.
func (res *response) declaredContentLength() int64 {
	for _, h := range res.headers {
		if headerKeyEqual(h.Key, consts.HeaderContentLength) {
			if n, ok := parseContentLength(strings.Trim(h.Value, " \t")); ok {
				return n
			}
			return -1
		}
	}
	return -1
}

// AddHeader adds a header (allows multiple values for the same key, like Set-Cookie)
// The key and value are checked as in SetHeader.
func (res *response) AddHeader(key string, value string) {
	if !res.acceptHeaderKey(key) {
		return
	}
	res.headers = append(res.headers, Header{Key: key, Value: sanitizeHeaderValue(value)})
}

// acceptHeaderKey reports whether key may be stored as a response header,
// logging the ones refused. A dropped header is a bug in the caller that
// should not pass silently, so it is a warning, logged whatever the Debug
// option says. The key is quoted (%q) so one with CR or LF in it stays on
// one line in a text log and cannot forge a line of its own.
func (res *response) acceptHeaderKey(key string) bool {
	if isValidHeaderKey(key) {
		return true
	}
	res.logger().Warn("rweb: dropping response header with invalid name", "name", strconv.Quote(key))
	return false
}

// SetBody replaces the response body with the new contents.
// A pending body stream is part of the body being replaced, so it is dropped.
func (res *response) SetBody(body []byte) {
	res.closeBodyStream()
	res.body = body
}

// SetStatus sets the HTTP status code.
func (res *response) SetStatus(status int) {
	res.status = uint16(status)
}

// Status returns the HTTP status code.
func (res *response) Status() int {
	return int(res.status)
}

// Write implements the io.Writer interface.
func (res *response) Write(body []byte) (int, error) {
	res.materializeBody() // appended bytes go after a pending stream, not before it
	res.body = append(res.body, body...)
	return len(body), nil
}

// WriteString implements the io.StringWriter interface.
func (res *response) WriteString(body string) (int, error) {
	res.materializeBody()
	res.body = append(res.body, body...)
	return len(body), nil
}

// ------ Convenience functions ------

// WriteJSON writes the given JSON to the response body
// also setting the content type to application/json.
func (res *response) WriteJSON(obj any) (int, error) {
	byts, err := json.Marshal(obj)
	if err != nil {
		return 0, err
	}
	res.SetHeader(consts.HeaderContentType, consts.MIMEJSON)
	return res.Write(byts)
}

// WriteHTML writes the given HTML to the response body
// also setting the content type to "text/html; charset=utf-8".
//
// The charset is stated because a Go string holds UTF-8, and without it a
// browser guesses (see consts.MIMEHTMLUTF8). A handler sending another
// encoding sets Content-Type itself and writes with Write or WriteString,
// which leave the header alone; calling WriteHTML after such a SetHeader
// would replace it.
func (res *response) WriteHTML(body string) (int, error) {
	return res.writeResponse(body, consts.MIMEHTMLUTF8)
}

// WriteText writes the given text to the response body
// also setting the content type to "text/plain; charset=utf-8".
// See WriteHTML for why the charset is sent and how to send another.
func (res *response) WriteText(body string) (int, error) {
	return res.writeResponse(body, consts.MIMETextPlainUTF8)
}

// WriteHTMLBytes writes the given HTML bytes to the response body
// also setting the content type to "text/html; charset=utf-8".
// The bytes are taken to be UTF-8; see WriteHTML for other encodings.
func (res *response) WriteHTMLBytes(body []byte) (int, error) {
	return res.writeResponseBytes(body, consts.MIMEHTMLUTF8)
}

// WriteTextBytes writes the given text bytes to the response body
// also setting the content type to "text/plain; charset=utf-8".
// The bytes are taken to be UTF-8; see WriteHTML for other encodings.
func (res *response) WriteTextBytes(body []byte) (int, error) {
	return res.writeResponseBytes(body, consts.MIMETextPlainUTF8)
}

// writeResponse writes the given body and sets the content type header
func (res *response) writeResponse(body string, contentType string) (int, error) {
	res.SetHeader(consts.HeaderContentType, contentType)
	return res.WriteString(body)
}

// writeResponseBytes writes the given body bytes and sets the content type header
func (res *response) writeResponseBytes(body []byte, contentType string) (int, error) {
	res.SetHeader(consts.HeaderContentType, contentType)
	return res.Write(body)
}

// SetSSEHeaders writes the header set an event stream needs: the event-stream
// media type, no caching, a connection the proxy chain must keep open, and
// X-Accel-Buffering to stop nginx (and friends) from buffering the stream into
// silence.
//
// Deliberately absent: Content-Encoding. That header names a *content coding*
// (gzip, br, zstd) applied to the body, not a media type, and rweb never
// compresses a response, so the correct signal for "this body is not encoded"
// is to omit the header entirely — RFC 9110 §8.4 defines no token for it
// ("identity" exists only as an Accept-Encoding value).
//
// This once sent `Content-Encoding: text/plain`, which is a media type in a
// content-coding slot. Go's http client ignores the header (it only ever
// auto-decodes gzip), so Go clients saw nothing wrong — but browsers and curl
// discard a body whose coding they cannot recognise, so an SSE stream read by
// a real browser connected and then delivered nothing. Hence the header
// assertion in TestSSEHeadersCarryNoContentEncoding: no Go client behaviour
// can catch a regression here, only the header itself.
//
// Also absent since N-054: Access-Control-Allow-Origin, once "*" on every
// stream. Whether other origins may read a stream is the server's setting
// (SSECfg.AllowedOrigins), applied by context.SetSSE, which can see both
// that setting and the request's Origin; a response sees neither.
func (res *response) SetSSEHeaders() {
	res.SetHeader(consts.HeaderContentType, consts.MIMETextEventStream+"; charset=utf-8")
	res.SetHeader(consts.HeaderCacheControl, consts.HeaderNoCache)
	res.SetHeader(consts.HeaderConnection, consts.HeaderKeepAlive)
	res.SetHeader(consts.HeaderXAccelBuffering, "no")
}
