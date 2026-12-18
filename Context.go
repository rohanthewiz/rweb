package rweb

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/textproto"
	"strings"

	"github.com/rohanthewiz/rweb/consts"
	"github.com/rohanthewiz/rweb/core/rtr"
)

// Context is the interface for a request and its response.
// It provides a unified API for handling HTTP requests and responses,
// and is the central abstraction in the rweb framework.
// Every handler function receives a Context which contains all the
// information about the current request and provides methods to
// construct the response.
type Context interface {
	// Bytes writes raw bytes to the response body.
	// This is useful for binary data like images or files.
	Bytes([]byte) error

	// Error combines multiple error messages into a single error.
	// Accepts both error types and strings, converting strings to errors.
	Error(...any) error

	// Next calls the next handler in the middleware chain.
	// This is how middleware passes control to subsequent handlers.
	Next() error

	// Redirect sends an HTTP redirect response to the client.
	// Common status codes: 301 (permanent), 302 (temporary), 303 (see other).
	Redirect(int, string) error

	// Request returns the HTTP request object for accessing
	// request data like headers, parameters, and body.
	Request() ItfRequest

	// Response returns the HTTP response object for setting
	// response headers and other low-level operations.
	Response() Response

	// SetStatus sets the HTTP status code and returns the context
	// for method chaining (e.g., ctx.SetStatus(404).WriteString("Not Found")).
	SetStatus(int) Context

	// Status sets the HTTP status code and returns the context
	// for method chaining (e.g., ctx.SetStatus(404).WriteString("Not Found")).
	// This method is deprecated. Use SetStatus instead as it is more consistent
	// as Status() normally means "get status".
	Status(int) Context

	// Server returns the server instance, useful for accessing
	// server-wide configuration or state.
	Server() *Server

	// WriteString writes a plain string to the response body.
	// No content-type header is set automatically.
	WriteString(string) error

	// WriteError writes an error message with a specific HTTP status code.
	// This is a convenience method for error responses.
	WriteError(error, int) error

	// WriteJSON serializes the given value to JSON and writes it
	// to the response with appropriate content-type header.
	WriteJSON(interface{}) error

	// WriteHTML writes HTML content to the response with
	// the "text/html; charset=utf-8" content-type header.
	WriteHTML(string) error

	// WriteText writes plain text to the response with
	// the "text/plain; charset=utf-8" content-type header.
	WriteText(string) error

	// WriteHTMLBytes writes HTML content from bytes to the response with
	// the "text/html; charset=utf-8" content-type header.
	WriteHTMLBytes([]byte) error

	// WriteTextBytes writes plain text from bytes to the response with
	// the "text/plain; charset=utf-8" content-type header.
	WriteTextBytes([]byte) error

	// SetSSE configures Server-Sent Events for real-time data streaming.
	// Takes a channel for events and an event name for the SSE protocol.
	SetSSE(<-chan any, string) error

	// Custom data storage methods for request-scoped data.
	// Useful for authentication state, user info, or passing data between middleware.

	// Get retrieves a value by key from request-scoped storage.
	// Returns nil if the key doesn't exist.
	Get(key string) any

	// Set stores a key-value pair in request-scoped storage.
	// The storage is lazily initialized on first use.
	Set(key string, value any)

	// Has checks if a key exists in request-scoped storage.
	Has(key string) bool

	// Delete removes a key-value pair from request-scoped storage.
	Delete(key string)

	// Cookie operations for managing HTTP cookies.
	// These methods provide a simple, secure API for cookie handling.

	// SetCookie sets a cookie with the given name and value using secure defaults.
	// The cookie will have HttpOnly=true, SameSite=Lax, and Path="/" by default.
	// For session cookies that expire when the browser closes, this is the simplest method.
	SetCookie(name, value string) error

	// SetCookieWithOptions sets a cookie with custom options.
	// Use this when you need fine-grained control over cookie attributes
	// like expiration time, domain, or stricter SameSite settings.
	SetCookieWithOptions(cookie *Cookie) error

	// GetCookie retrieves a cookie value by name.
	// Returns an error if the cookie doesn't exist.
	GetCookie(name string) (string, error)

	// GetCookieAndClear retrieves a cookie value and immediately deletes it.
	// This is useful for flash messages that should only be read once.
	// Returns an error if the cookie doesn't exist.
	GetCookieAndClear(name string) (string, error)

	// DeleteCookie removes a cookie by setting MaxAge=-1 and expired time.
	// The cookie is removed on the client side when the response is sent.
	DeleteCookie(name string) error

	// HasCookie checks if a cookie exists without retrieving its value.
	// Useful for conditional logic based on cookie presence.
	HasCookie(name string) bool

	// WebSocket operations for upgrading HTTP connections to WebSocket protocol.
	// These methods enable real-time bidirectional communication.

	// UpgradeWebSocket upgrades the HTTP connection to WebSocket protocol.
	// Returns a WebSocket connection that can be used for bidirectional communication.
	// The upgrade performs the WebSocket handshake and returns an error if it fails.
	UpgradeWebSocket() (*WSConn, error)

	// IsWebSocketUpgrade checks if the request is a WebSocket upgrade request.
	// Returns true if the required WebSocket headers are present.
	IsWebSocketUpgrade() bool

	// GetConn returns the underlying network connection.
	// This is useful for advanced operations like protocol upgrades.
	// Use with caution as it bypasses the framework's abstractions.
	GetConn() net.Conn

	// UserAgent returns the User-Agent header value from the request.
	// Returns an empty string if the User-Agent header is not present.
	UserAgent() string

	// NoContent writes a 204 No Content response with no body.
	// Common for successful DELETE / PATCH operations that have nothing
	// meaningful to return. The Content-Type header is intentionally not
	// set, since 204 responses MUST NOT carry a body per RFC 7230.
	NoContent() error

	// ClientIP returns the client's IP address. When the connection's peer
	// is a trusted proxy (ServerOptions.TrustedProxies; by default loopback
	// and the private ranges), it is read from X-Forwarded-For, right to
	// left past the trusted proxies, then X-Real-IP; otherwise, or when
	// those give none, it is the peer's address without the port. A peer
	// outside the list cannot choose the answer by sending the headers.
	// Returns "" only for a synthetic request with no usable header.
	ClientIP() string

	// BasicAuth parses the Authorization header for HTTP Basic credentials
	// per RFC 7617. Returns the decoded username and password and ok=true
	// only when the header is present, well-formed, base64-decodes, and
	// contains a `:` separator.
	BasicAuth() (user, pass string, ok bool)
}

// context is the concrete implementation of the Context interface.
// It embeds both request and response structs to inherit their methods
// and adds additional fields for middleware chain management,
// Server-Sent Events, and request-scoped data storage.
type context struct {
	// Embedded request struct provides all request-related functionality
	request
	// Embedded response struct provides all response-related functionality
	response
	// Reference to the server instance for accessing global state
	server *Server
	// Current position in the middleware chain (used by Next())
	handlerIndex uint8
	// Channel for Server-Sent Events data streaming
	sseEventsChan <-chan any
	// Event name used in SSE protocol (e.g., "message", "update")
	sseEventName string
	// Cleanup callback invoked when sendSSE exits (used by SSEHub for auto-unregister)
	sseCleanup func()
	// Request-scoped key-value storage for passing data between handlers
	data map[string]any
	// Parsed cookies from request (lazy-loaded)
	parsedCookies map[string]string
	// Whether cookies have been parsed from the request
	cookiesParsed bool
	// Underlying network connection (for WebSocket upgrades)
	conn net.Conn
	// WebSocket connection (set after successful upgrade)
	wsConn *WSConn
	// Flag indicating if connection was upgraded to WebSocket
	wsUpgraded bool
	// tracked is this connection's entry in the server's registry (see
	// shutdown.go); nil for a synthetic request. Set for the life of the
	// connection by serveConn, so Clean, which runs between its requests,
	// leaves it alone.
	tracked *trackedConn
	// Scratch buffer reused by writeResponse to assemble the status line
	// and headers, avoiding a per-request allocation
	respBuf bytes.Buffer
	// synthetic marks a context made by Server.Request, whose response is
	// returned in memory rather than written to a connection. writeResponse
	// reads a pending body stream into the body for it instead of streaming
	// it to a writer that discards it.
	synthetic bool
}

// maxRetainedBuf caps the capacity a pooled context keeps in each of its
// request body, response body and header scratch buffers between requests.
//
// Truncating a buffer keeps its backing array, which is the point for the
// common case: the next request on the connection fills the same memory
// without allocating. But the array is as large as the largest request it
// ever served, so a single 100 MB upload would pin 100 MB for the rest of a
// keep-alive connection, and then in the context pool for as long as the
// pool keeps that context. 256 KB covers typical form posts, JSON bodies and
// HTML pages with room to spare; anything larger is let go and the next
// request starts from newContext's initial sizes (same pattern as
// maxRetainedWriteBuf for WebSocket frames).
const maxRetainedBuf = 256 << 10

// maxRetainedHeaders caps the capacity, in entries, that a pooled context
// keeps in each of its request and response header slices between requests:
// the same idea as maxRetainedBuf, for the header lists (N-069).
//
// The request's list is the one a client controls. A Header is two strings,
// 32 bytes on 64-bit, so a 1 MB head (MaxHeaderBytes) of minimal "a:" lines
// is about 260,000 entries, and append's doubling leaves a backing array of
// about 8 MB, which a plain [:0] would keep for the rest of the keep-alive
// connection and then in the pool. Real requests carry tens of headers; 256
// entries (8 KB) leaves ample room, so the common case still reuses the
// array without allocating.
const maxRetainedHeaders = 256

// maxRetainedMapEntries is the most entries a pooled context's request maps
// (ctx.data, parsedCookies) may have held and still be kept for the next
// request.
//
// A Go map never shrinks: neither delete nor clear gives back its buckets,
// so an emptied map is as large as the most it ever held. A Cookie header can
// carry hundreds of thousands of cookies inside MaxHeaderBytes, and a map
// that took them would stay that size in the pool. Past this many entries
// Clean drops the map instead (its accessors make it again on first use);
// within it, the map is emptied and reused. Real requests carry tens of
// cookies and handlers store tens of values; 256 entries is a few KB.
//
// The count is taken at Clean, so it is the peak only for a map nothing
// deletes from. True of parsedCookies (filled once, from the header); for
// ctx.data, a handler that stores many values and Deletes them before
// returning leaves a large empty map behind. That is the app's own doing
// with its own keys, not a client's.
const maxRetainedMapEntries = 256

// Clean resets the context for reuse in the next request.
// This is called between requests to avoid allocating new context objects.
// It clears all request/response data while preserving the underlying
// slice capacities for performance, up to maxRetainedBuf per buffer and
// maxRetainedHeaders per header list.
func (ctx *context) Clean() {
	// Zero the header entries before truncating. Truncation alone leaves
	// them in the backing array past len, where the GC still sees them, so
	// the previous request's keys and values (a 1 MB header value, say)
	// would stay reachable from an idle connection or a pooled context
	// until a later request happened to overwrite the same slots. This
	// costs a memclr of len×32 bytes, a few hundred bytes for a typical
	// request; every slot written is zeroed here, so the array past len
	// stays zero.
	clear(ctx.request.headers)
	clear(ctx.response.headers)

	// Reset slices to zero length but keep capacity for reuse
	ctx.request.headers = ctx.request.headers[:0]
	ctx.request.body = ctx.request.body[:0]
	ctx.response.headers = ctx.response.headers[:0]
	ctx.response.body = ctx.response.body[:0]

	// ...unless a buffer grew past the retention cap: then drop it and start
	// over at newContext's sizes. The replacement allocations happen only
	// after an oversized request, so the steady state stays allocation-free.
	if cap(ctx.request.body) > maxRetainedBuf {
		ctx.request.body = make([]byte, 0)
	}
	// A body buffer lent to Proxy's upstream request is let go whatever its
	// size. The Transport may still be reading it (an upstream that answered
	// before taking the whole upload), and nothing says when it stops: the
	// body's Close is no proof, since a failed round trip closes the body
	// itself whether or not the write goroutine is done reading it (net/http
	// transport.go, issue 49621). Kept, the buffer would take the
	// next request's body, this connection's or, through the context pool,
	// another client's, and the Transport would send those bytes upstream as
	// the rest of this upload. Let go, it stays alive as long as the Transport
	// holds it, and the next request starts from newContext's size. The cost
	// is that one allocation, only after a proxied request with a body.
	if ctx.request.bodyLent {
		ctx.request.body = make([]byte, 0)
		ctx.request.bodyLent = false
	}
	if cap(ctx.response.body) > maxRetainedBuf {
		ctx.response.body = make([]byte, 0, 1024)
	}
	if ctx.respBuf.Cap() > maxRetainedBuf {
		ctx.respBuf = bytes.Buffer{}
	}
	// Same for the header lists, back to newContext's capacity of 8.
	if cap(ctx.request.headers) > maxRetainedHeaders {
		ctx.request.headers = make([]Header, 0, 8)
	}
	if cap(ctx.response.headers) > maxRetainedHeaders {
		ctx.response.headers = make([]Header, 0, 8)
	}
	// The body's reading state is the request's alone: the next request on
	// the connection starts with nothing to read until serveConn says
	// otherwise. A lease (Proxy still reading the body from another
	// goroutine) is ended first, so nothing else is writing these fields.
	ctx.request.endBodyLease()
	ctx.request.lazy = lazyBody{}

	// A body stream still pending here was never sent (an error path, or a
	// synthetic request whose caller never read Body); release it.
	ctx.response.closeBodyStream()

	// Zero the params the request wrote, up to where they end rather than
	// to len: unlike the header lists, values are written past len. A
	// lookup that misses or falls back has appended the values it captured
	// on the way and then cut the slice back (rtr's walk), and the 405
	// probe uses this array as scratch (allowedMethods). Left there, those
	// strings would keep the request's path reachable from a pooled context.
	//
	// What was written is a prefix of the array: every lookup appends from
	// index 0 (a request starts with no params), and each slot it fills has
	// a non-empty Value (a :param never takes an empty segment, a wildcard
	// never an empty remainder). Past it, every slot is zero: never written,
	// or zeroed by an earlier Clean. So the loop stops at the first zero
	// slot, after one or two for most requests:
	//
	//	before: [id=42][x=7][  0  ][  0  ]...   (len 0 after a miss)
	//	after:  [  0  ][  0 ][  0  ][  0  ]...   two slots zeroed, one tested
	//
	// clear of the whole capacity (8 slots, 256 bytes) measured 30 ns in
	// BenchmarkClean on arm64, more than the rest of Clean together; a
	// store per slot is about 1.5 ns.
	//
	// The capacity needs no cap of its own: a lookup appends at most one
	// value per :param of a route the app registered, so no request can grow
	// it past the widest route (8 for every route but rare ones).
	for i, all := 0, ctx.params[:cap(ctx.params)]; i < len(all) && all[i] != (rtr.Parameter{}); i++ {
		all[i] = rtr.Parameter{}
	}
	ctx.params = ctx.params[:0]

	// ContentType is a cached []byte shortcut populated when the
	// "Content-Type" header is read. It must be cleared between requests
	// because the next request on the same connection may not send a
	// Content-Type header at all (e.g. a GET); without this reset, a
	// prior POST's Content-Type leaks through and silently steers
	// parsePostArgs / FormValue / ParseMultipartForm down the wrong path.
	ctx.request.ContentType = nil

	// Reset request state flags AND the parsed-args slice itself.
	// Resetting only the flag is not enough: parsePostArgs early-returns
	// when Content-Type isn't urlencoded, so the next request (e.g. a GET)
	// would see the previous request's args via GetPostValue → PostArgs,
	// which returns &req.postArgs unconditionally. resetCapped, not Reset:
	// it also lets go of what a large form grew (see resetCapped).
	ctx.parsedPostArgs = false
	ctx.request.postArgs.resetCapped()

	// Same treatment for the cached query args (parsed lazily by QueryParam)
	ctx.parsedQueryArgs = false
	ctx.request.queryArgs.resetCapped()

	// Reset middleware chain position
	ctx.handlerIndex = 0

	// Reset to default HTTP status
	ctx.status = 200

	// Cleanup any multipart form data (releases file handles)
	ctx.request.CleanupMultipartForm()

	// Clear custom data map but keep it allocated for reuse, unless it held
	// more than maxRetainedMapEntries: a map keeps the buckets of the most it
	// ever held, so that one is dropped instead (Set makes it again).
	if len(ctx.data) > maxRetainedMapEntries {
		ctx.data = nil
	} else if ctx.data != nil {
		for k := range ctx.data {
			delete(ctx.data, k)
		}
	}

	// Reset cookie state
	ctx.cookiesParsed = false
	if len(ctx.parsedCookies) > maxRetainedMapEntries {
		// A Cookie header of many cookies grew it; see maxRetainedMapEntries.
		// parseCookies makes it again on first use.
		ctx.parsedCookies = nil
	} else if ctx.parsedCookies != nil {
		// clear the map but keep it allocated for reuse
		for k := range ctx.parsedCookies {
			delete(ctx.parsedCookies, k)
		}
	}

	// Reset SSE state
	ctx.sseCleanup = nil
	ctx.sseEventsChan = nil
	ctx.sseEventName = ""

	// Reset WebSocket state
	ctx.wsUpgraded = false
	ctx.wsConn = nil
	ctx.conn = nil

	// handleRequest already finished the request context; repeating it here
	// guarantees no pooled context carries a live watch or an unfinished
	// context into its next use, whatever path led here.
	ctx.request.finishContext()
}

// SetSSE configures the context for Server-Sent Events streaming.
// It stores the event channel and name, then sets appropriate HTTP headers
// for SSE (Content-Type: text/event-stream, Cache-Control: no-cache, etc.).
func (ctx *context) SetSSE(ch <-chan any, eventName string) error {
	ctx.sseEventsChan = ch
	ctx.sseEventName = eventName
	// SetSSEHeaders() sets Content-Type, Cache-Control, and Connection headers
	ctx.SetSSEHeaders()
	ctx.setSSECORS()
	return nil
}

// setSSECORS adds Access-Control-Allow-Origin to an event stream when the
// server's SSECfg.AllowedOrigins admits the request's origin:
//
//	list empty (default)          -> nothing (a header the app set stays)
//	"*" listed                    -> Access-Control-Allow-Origin: *
//	Origin header names a listed  -> Access-Control-Allow-Origin: <Origin>
//	  origin or host                 Vary: Origin
//	otherwise                     -> Vary: Origin only
//
// Echoing the one matching origin, rather than sending the whole list, is the
// only form CORS has for more than one origin: the header holds a single
// origin or "*". Vary: Origin goes on every response the list decides for, so
// a cache never hands one origin's answer to another. A request with no
// Origin is same-origin or not from a browser, and needs no header.
func (ctx *context) setSSECORS() {
	if ctx.server == nil {
		return // a context built outside NewServer (tests)
	}
	allowed := ctx.server.options.SSECfg.AllowedOrigins
	if len(allowed) == 0 {
		return
	}

	origin := ctx.request.Header(consts.HeaderOrigin)
	listed, wildcard := originListed(origin, originHostOf(origin), allowed)
	switch {
	case wildcard:
		ctx.response.SetHeader(consts.HeaderAccessControlAllowOrigin, "*")
		return
	case listed:
		ctx.response.SetHeader(consts.HeaderAccessControlAllowOrigin, origin)
	}
	ctx.response.AddHeader(consts.HeaderVary, consts.HeaderOrigin)
}

// Server returns the server instance associated with this context.
// This allows handlers to access server-wide configuration,
// such as debug settings or shared resources.
func (ctx *context) Server() *Server {
	return ctx.server
}

// Bytes adds the raw byte slice to the response body.
// This is the low-level method used by other write methods.
// The bytes are appended to any existing response body content.
func (ctx *context) Bytes(body []byte) error {
	ctx.response.materializeBody()
	ctx.response.body = append(ctx.response.body, body...)
	return nil
}

// Error provides a convenient way to wrap multiple errors.
// It accepts both error values and strings, converting strings to errors.
// All errors are combined using errors.Join (Go 1.20+).
// Example: ctx.Error(err1, "additional context", err2)
func (ctx *context) Error(messages ...any) error {
	var combined []error

	// Convert each message to an error
	for _, msg := range messages {
		switch err := msg.(type) {
		case error:
			// Already an error, add directly
			combined = append(combined, err)
		case string:
			// Convert string to error
			combined = append(combined, errors.New(err))
		}
	}

	// Combine all errors into a single error value
	return errors.Join(combined...)
}

// Next executes the next handler in the middleware chain.
// Middleware functions call this to pass control to the next handler.
// The handler chain includes both middleware and the final route handler.
// Returns any error from the executed handler.
func (ctx *context) Next() error {
	// Move to next handler in the chain
	ctx.handlerIndex++
	// Execute the handler at the current index
	return ctx.server.handlers[ctx.handlerIndex](ctx)
}

// Redirect redirects the client to a different location
// with the specified status code.
func (ctx *context) Redirect(status int, location string) error {
	ctx.response.SetStatus(status)
	ctx.response.SetHeader("Location", location)
	return nil
}

// Request returns the HTTP request.
func (ctx *context) Request() ItfRequest {
	return &ctx.request
}

// Response returns the HTTP response.
func (ctx *context) Response() Response {
	return &ctx.response
}

// Status sets the HTTP status of the response
// and returns the context for method chaining.
func (ctx *context) Status(status int) Context {
	ctx.response.SetStatus(status)
	return ctx
}

// SetStatus sets the HTTP status of the response
// and returns the context for method chaining.
func (ctx *context) SetStatus(status int) Context {
	ctx.response.SetStatus(status)
	return ctx
}

// WriteString adds the given string to the response body.
// Unlike WriteText, this doesn't set any Content-Type header,
// allowing you to set custom headers before writing.
// The string is appended to any existing response body content.
func (ctx *context) WriteString(body string) error {
	ctx.response.materializeBody()
	ctx.response.body = append(ctx.response.body, body...)
	return nil
}

// WriteError is a convenience method for sending error responses.
// It sets the HTTP status code and writes the error message as the response body.
// Common usage: ctx.WriteError(errors.New("Not Found"), 404)
func (ctx *context) WriteError(err error, code int) error {
	ctx.response.SetStatus(code)
	_, er := ctx.response.WriteString(err.Error())
	return er
}

// WriteJSON serializes the given value to JSON and writes it to the response.
// It automatically sets the Content-Type header to "application/json".
// Returns an error if JSON marshaling fails.
func (ctx *context) WriteJSON(body interface{}) error {
	_, er := ctx.response.WriteJSON(body)
	return er
}

// WriteHTML writes HTML content to the response.
// It automatically sets the Content-Type header to "text/html; charset=utf-8".
// Use this for returning rendered HTML pages.
func (ctx *context) WriteHTML(body string) error {
	_, er := ctx.response.WriteHTML(body)
	return er
}

// WriteText writes plain text to the response.
// It automatically sets the Content-Type header to "text/plain; charset=utf-8".
// Use this for returning simple text responses.
func (ctx *context) WriteText(body string) error {
	_, er := ctx.response.WriteText(body)
	return er
}

// WriteHTMLBytes writes HTML content from bytes to the response.
// It automatically sets the Content-Type header to "text/html; charset=utf-8".
// Use this for returning HTML from []byte to avoid string conversion overhead.
func (ctx *context) WriteHTMLBytes(body []byte) error {
	_, er := ctx.response.WriteHTMLBytes(body)
	return er
}

// WriteTextBytes writes plain text from bytes to the response.
// It automatically sets the Content-Type header to "text/plain; charset=utf-8".
// Use this for returning text from []byte to avoid string conversion overhead.
func (ctx *context) WriteTextBytes(body []byte) error {
	_, er := ctx.response.WriteTextBytes(body)
	return er
}

// Get retrieves a value from the context's custom data storage.
// Returns nil if the key doesn't exist or if no data has been set.
// Common usage: userId := ctx.Get("userId").(string)
// Always type-assert the result since it returns any.
func (ctx *context) Get(key string) any {
	if ctx.data == nil {
		return nil
	}
	return ctx.data[key]
}

// Set stores a value in the context's custom data storage.
// The storage is lazily initialized on first use to save memory.
// Common usage: ctx.Set("userId", "123") or ctx.Set("isAdmin", true)
// Data persists for the lifetime of the request.
func (ctx *context) Set(key string, value any) {
	// Lazy initialization of data map
	if ctx.data == nil {
		ctx.data = make(map[string]any)
	}
	ctx.data[key] = value
}

// Has checks if a key exists in the context's custom data storage.
// Returns false if the data map hasn't been initialized.
// Useful for checking optional values: if ctx.Has("userId") { ... }
func (ctx *context) Has(key string) bool {
	if ctx.data == nil {
		return false
	}
	_, exists := ctx.data[key]
	return exists
}

// Delete removes a key-value pair from the context's custom data storage.
// Safe to call even if the key doesn't exist or data map is nil.
// Use this to clean up sensitive data before passing context to untrusted code.
func (ctx *context) Delete(key string) {
	if ctx.data != nil {
		delete(ctx.data, key)
	}
}

// parseCookies lazily parses cookies from the request headers.
// This is called automatically by cookie getter methods.
func (ctx *context) parseCookies() {
	if ctx.cookiesParsed {
		return
	}

	ctx.cookiesParsed = true

	// Every Cookie line, not only the first (R-06). RFC 6265 §5.4 has a user
	// agent send one, but an intermediary may split them, and net/http reads
	// every line. First a count, as net/http makes it: a request with more
	// than maxRequestCookies (counting one per ";" plus one, per line) has
	// none at all. A request without the header (most API calls) stops here
	// with no allocation: the map is made only for a cookie found.
	lines, count := 0, 0
	for _, h := range ctx.request.headers {
		if h.Value != "" && strings.EqualFold(h.Key, "Cookie") {
			lines++
			count += strings.Count(h.Value, ";") + 1
		}
	}
	if lines == 0 || count > maxRequestCookies {
		return
	}

	// net/http's readCookies (Go 1.26), step for step, into the map. It
	// used to be called through an http.Request built for the purpose,
	// which cost an http.Header, the Request, a *http.Cookie per cookie and
	// a *Cookie per cookie to convert it into (P-03). A request cookie is a
	// name and a value only (RFC 6265 §4.2.1), so the map holds the value:
	//
	//	Cookie: a=1; b="x"; =z; c d=2; e="3 4"
	//	        a=1 ✓   b=x ✓ (quotes off)   =z ✗ (empty name)
	//	        "c d" ✗ (not a token)   e="3 4" → 3 4 ✓ (a space is allowed)
	//
	// Pairs are cut at ";" and trimmed (textproto.TrimString: space, tab,
	// CR, LF), the name is cut at the first "=" and trimmed and must be a
	// token (isValidHeaderKey is the same tchar rule as httpguts'), and the
	// value, untrimmed, loses one pair of surrounding quotes and must then
	// be cookie-octets only (requestCookieValue). A pair that fails is
	// skipped, as net/http skips it. A later pair of the same name replaces
	// an earlier one, as the map built from net/http's slice did.
	for _, h := range ctx.request.headers {
		if h.Value == "" || !strings.EqualFold(h.Key, "Cookie") {
			continue
		}
		line := textproto.TrimString(h.Value)
		var part string
		for len(line) > 0 {
			part, line, _ = strings.Cut(line, ";")
			part = textproto.TrimString(part)
			if part == "" {
				continue
			}
			name, val, _ := strings.Cut(part, "=")
			name = textproto.TrimString(name)
			if !isValidHeaderKey(name) {
				continue
			}
			val, ok := requestCookieValue(val)
			if !ok {
				continue
			}
			if ctx.parsedCookies == nil {
				ctx.parsedCookies = make(map[string]string)
			}
			ctx.parsedCookies[name] = val
		}
	}
}

// maxRequestCookies is net/http's default limit on the cookies of one
// request (defaultCookieMaxNum): past it a request has no cookies, so a
// head stuffed with thousands cannot make the server build thousands of
// map entries. net/http lets GODEBUG=httpcookiemaxnum change it; rweb
// keeps the default.
const maxRequestCookies = 3000

// requestCookieValue is net/http's parseCookieValue(raw, true): one pair of
// surrounding double quotes is removed, and what is left must be all
// cookie-octets (validCookieValueByte: 0x20-0x7E except '"', ';' and the
// backslash). The space is allowed, as net/http allows it.
func requestCookieValue(raw string) (string, bool) {
	if len(raw) > 1 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		raw = raw[1 : len(raw)-1]
	}
	for i := 0; i < len(raw); i++ {
		if b := raw[i]; b < 0x20 || b >= 0x7f || b == '"' || b == ';' || b == '\\' {
			return "", false
		}
	}
	return raw, true
}

// SetCookie sets a cookie with the given name and value using secure defaults.
// The cookie will have HttpOnly=true, SameSite=Lax, and Path="/" by default.
func (ctx *context) SetCookie(name, value string) error {
	cookie := &Cookie{
		Name:     name,
		Value:    value,
		HttpOnly: true,
		// Path and SameSite will be set by SetCookieWithOptions based on server config
	}
	return ctx.SetCookieWithOptions(cookie)
}

// SetCookieWithOptions sets a cookie with custom options.
func (ctx *context) SetCookieWithOptions(cookie *Cookie) error {
	if cookie.Name == "" {
		return errors.New("cookie name cannot be empty")
	}

	// The defaults below go into a copy: the caller's *Cookie is only read.
	// An app may keep one as a template shared by its handlers, and writing
	// into it from concurrent requests was a data race, as well as a
	// surprise (the struct came back with the server's Path, Secure and
	// SameSite filled in). The copy is shallow; nothing below changes what
	// its fields point to.
	c := *cookie
	cookie = &c

	// apply server defaults
	useTLS := ctx.server != nil && ctx.server.options.TLS.UseTLS

	// apply defaults based on server configuration
	if cookie.Path == "" {
		if ctx.server != nil && ctx.server.options.Cookie.Path != "" {
			cookie.Path = ctx.server.options.Cookie.Path
		} else {
			cookie.Path = "/"
		}
	}

	// only set secure if not already set and we're using TLS or config says so
	if !cookie.Secure && ctx.server != nil && (ctx.server.options.Cookie.Secure || useTLS) {
		cookie.Secure = true
	}

	// set SameSite default only if not specified
	if cookie.SameSite == 0 {
		if ctx.server != nil && ctx.server.options.Cookie.SameSite != 0 {
			cookie.SameSite = ctx.server.options.Cookie.SameSite
		} else {
			cookie.SameSite = SameSiteLaxMode
		}
	}

	// apply HttpOnly from server config if set
	// NOTE: HttpOnly in server config is a preference, not a requirement
	// Individual cookies can still explicitly set HttpOnly=false

	// samesite=none requires secure=true
	if cookie.SameSite == SameSiteNoneMode && !cookie.Secure {
		cookie.Secure = true
	}

	// convert to standard cookie and add header (multiple Set-Cookie headers are allowed)
	stdCookie := cookie.ToStdCookie()

	// Encrypt the value when CookieConfig.EncryptionKey is set. Only the wire
	// copy (stdCookie) is sealed; the caller's *Cookie keeps its plaintext so
	// a struct reused across calls is never sealed twice. Deletion cookies
	// (MaxAge < 0) are left alone: the browser drops them without storing the
	// value, so there is nothing to protect.
	if ctx.server != nil && cookie.MaxAge >= 0 {
		if ctx.server.cookieAEADErr != nil {
			return ctx.server.cookieAEADErr // fail closed: never send plaintext
		}
		if aead := ctx.server.cookieAEAD; aead != nil {
			sealed, err := sealCookieValue(aead, cookie.Name, cookie.Value)
			if err != nil {
				return err
			}
			stdCookie.Value = sealed
		}
	}

	ctx.response.AddHeader("Set-Cookie", stdCookie.String())

	return nil
}

// GetCookie retrieves a cookie value by name.
func (ctx *context) GetCookie(name string) (string, error) {
	ctx.parseCookies()

	if ctx.parsedCookies == nil {
		return "", errors.New("cookie not found")
	}

	value, exists := ctx.parsedCookies[name]
	if !exists {
		return "", errors.New("cookie not found")
	}

	// Open the value when CookieConfig.EncryptionKey is set. parsedCookies
	// keeps the sealed form, so decryption happens per call; it is cheap next
	// to the request, and caching plaintext would need its own invalidation.
	if ctx.server != nil {
		if ctx.server.cookieAEADErr != nil {
			return "", ctx.server.cookieAEADErr
		}
		if aead := ctx.server.cookieAEAD; aead != nil {
			return openCookieValue(aead, name, value)
		}
	}

	return value, nil
}

// GetCookieAndClear retrieves a cookie value and immediately deletes it.
func (ctx *context) GetCookieAndClear(name string) (string, error) {
	value, err := ctx.GetCookie(name)
	if err != nil {
		return "", err
	}

	// delete the cookie
	err = ctx.DeleteCookie(name)
	if err != nil {
		// still return the value even if delete fails
		return value, err
	}

	return value, nil
}

// DeleteCookie removes a cookie by setting MaxAge=-1.
//
// The deletion goes out with Path "/" and no Domain. It used to copy them
// from the request's cookie of that name, but a request cookie has neither
// (RFC 6265 §4.2.1: name and value only; net/http's parser never set
// them), so that was always "/" and "" too. A cookie set with another Path
// or a Domain is deleted with SetCookieWithOptions, MaxAge -1 and the same
// Path and Domain.
func (ctx *context) DeleteCookie(name string) error {
	path, domain := "/", ""

	// create a deletion cookie
	cookie := &Cookie{
		Name:   name,
		Value:  "",
		Path:   path,
		Domain: domain,
		MaxAge: -1,
	}

	return ctx.SetCookieWithOptions(cookie)
}

// HasCookie checks if a cookie exists without retrieving its value.
func (ctx *context) HasCookie(name string) bool {
	ctx.parseCookies()

	if ctx.parsedCookies == nil {
		return false
	}

	_, exists := ctx.parsedCookies[name]
	return exists
}

// UpgradeWebSocket upgrades the HTTP connection to WebSocket protocol.
// This performs the WebSocket handshake and returns a WebSocket connection.
func (ctx *context) UpgradeWebSocket() (*WSConn, error) {
	return ctx.upgradeWebSocket(WSOptions{})
}

// upgradeWebSocket is UpgradeWebSocket with route options (compression), the
// form Server.WebSocketWithOptions uses. Kept off the Context interface so
// adding options never breaks a type that implements it.
func (ctx *context) upgradeWebSocket(opts WSOptions) (*WSConn, error) {
	// Check if already upgraded
	if ctx.wsUpgraded {
		return ctx.wsConn, nil
	}

	// Check if this is a WebSocket upgrade request
	if !ctx.IsWebSocketUpgrade() {
		return nil, ErrWebSocketNotUpgraded
	}

	// Refuse a cross-origin handshake before anything is written (see
	// originAllowed). Done here rather than in the route helpers so a
	// manual ctx.UpgradeWebSocket() in an app's own handler is covered by
	// the same default; its signature takes no options, so it gets exactly
	// the default (same host or no Origin). The 403 is set on the response
	// here, so that every caller only has to return nil to send it.
	if !originAllowed(ctx, opts) {
		ctx.SetStatus(consts.StatusForbidden)
		_ = ctx.WriteString("Forbidden: cross-origin WebSocket handshake")
		return nil, ErrWebSocketOriginNotAllowed
	}

	// Perform the WebSocket handshake
	deflate, subprotocol, err := performHandshake(ctx, opts)
	if err != nil {
		return nil, err
	}

	// A handshake is a GET and carries no body, but one that does must not
	// have its body bytes read as the first WebSocket frames: whatever is
	// still unread is buffered first (as it always was, when every body was
	// read before the handler), which leaves the connection at the first
	// byte after the request. A body that cannot be read fails the upgrade;
	// the server then answers for it (settleBody).
	if err := ctx.request.bufferBody(); err != nil {
		return nil, err
	}

	// From here on the connection's reads belong to the WebSocket. Stop the
	// disconnect watch (if Request().Context() started one) before anything
	// else: left running, it would race WSConn for the first frame byte. The
	// request context itself stays live until the WebSocket handler returns;
	// a peer closing mid-session surfaces as a ReadMessage error instead.
	ctx.request.releaseConn()

	// Write the upgrade response immediately
	// This must happen before any WebSocket frames are sent
	ctx.server.writeWebSocketUpgradeResponse(ctx, ctx.conn)

	// Create WebSocket connection
	ctx.wsConn = NewWSConn(ctx.conn, true)
	// Bytes that arrived behind the upgrade request were already read off the
	// conn — into ctx.reader's buffer, or by the watch — and belong to the
	// WebSocket stream, not to HTTP. Feed them to WSConn ahead of the conn so
	// no frame loses its first bytes. (RFC 6455 has the client wait for the
	// 101 before sending, so this is normally empty and costs nothing.)
	if lead := ctx.request.readAhead(); len(lead) > 0 {
		ctx.wsConn.r = io.MultiReader(bytes.NewReader(lead), ctx.conn)
	}
	ctx.wsConn.deflate = deflate
	ctx.wsConn.subprotocol = subprotocol
	// Route options with their defaults (write timeout, pings); a manual
	// UpgradeWebSocket gets the defaults through its zero WSOptions. The
	// keepalive starts last, once ws.r is final, since it wraps it; its
	// goroutine is stopped by finish when the handler returns
	// (handleRequest).
	ctx.wsConn.applyOptions(opts)
	ctx.wsConn.startKeepalive()
	ctx.wsUpgraded = true
	// Let Shutdown find the socket, to send it a close frame (1001).
	if ctx.tracked != nil {
		ctx.server.trackWebSocket(ctx.tracked, ctx.wsConn)
	}

	return ctx.wsConn, nil
}

// IsWebSocketUpgrade checks if the request is a WebSocket upgrade request.
// It verifies the presence and values of required WebSocket headers.
func (ctx *context) IsWebSocketUpgrade() bool {
	// The opening handshake is a GET (RFC 6455 §4.1), and nothing else is
	// one, whatever headers it carries. A HEAD reaches GET routes,
	// s.WebSocket's included, and must not take the connection over: it is
	// answered like any GET-route HEAD, with headers and no body. A POST
	// with the handshake headers used to pass here (only HEAD was
	// excluded), so Proxy took it for a handshake: it kept the upgrade for
	// the upstream and buffered the body whole, whatever its size, instead
	// of streaming it (R-06).
	if ctx.request.method != consts.MethodGet {
		return false
	}

	// Upgrade and Connection are lists, possibly over several lines, of
	// case-insensitive tokens (RFC 9110 §7.6.1, §7.8; RFC 6455 §4.2.1):
	// "Connection: keep-alive" then "Connection: Upgrade" is a handshake,
	// "Connection: x-upgrade" is not. Both used to be read from the first
	// line only, Connection with a substring test (headerHasToken).
	if !headerHasToken(ctx.request.headers, "Upgrade", "websocket") ||
		!headerHasToken(ctx.request.headers, "Connection", "upgrade") {
		return false
	}

	// Check for WebSocket key
	if ctx.request.Header("Sec-WebSocket-Key") == "" {
		return false
	}

	// Check WebSocket version
	if ctx.request.Header("Sec-WebSocket-Version") != "13" {
		return false
	}

	return true
}

// GetConn returns the underlying network connection.
// This should be used with caution as it bypasses the framework's abstractions.
//
// Calling it hands the connection's reads to the caller for the rest of the
// request: the disconnect watch behind Request().Context() is stopped (it
// would otherwise read concurrently with the caller and take a byte of
// theirs), so that context is then cancelled only when the request finishes.
// For the peer's address, ClientIP needs no connection hand-off.
//
// A request body not yet read is read into memory first (it stays available
// from Body()), so the connection is handed over at the first byte after the
// request, as it was when bodies were read before the handler ran. If that
// read fails the connection is returned all the same; the server refuses
// the request and closes it once the handler returns.
//
// In a middleware around a Proxy route that is streaming the body upstream
// (after ctx.Next(), a body over 256 KB), the body is the Transport's and is
// not read (bufferBody returns ErrBodyProxied at once): the connection is
// returned with the upload still going through it, and is closed after the
// response if the upload has not finished. Reading from it then meets the
// body's bytes; its address and the like are fine. See "A body Proxy is
// streaming upstream" in request_body.go for why the upload is not stopped.
func (ctx *context) GetConn() net.Conn {
	_ = ctx.request.bufferBody()
	ctx.request.releaseConn()
	return ctx.conn
}

// UserAgent returns the User-Agent header value from the request.
// Header matching is case-insensitive ("user-agent", "USER-AGENT", ...).
// Returns an empty string if the User-Agent header is not present.
func (ctx *context) UserAgent() string {
	return ctx.request.Header("User-Agent")
}

// NoContent writes a 204 No Content response. Body is intentionally empty —
// per RFC 7230 a 204 response MUST NOT include a message body.
func (ctx *context) NoContent() error {
	ctx.response.SetStatus(consts.StatusNoContent)
	return nil
}

// ClientIP is in client_ip.go, with the trusted-proxy rules it applies.

// BasicAuth parses an `Authorization: Basic <b64>` header per RFC 7617.
// Returns ok=true only when the header is present, well-formed, decodes
// cleanly as base64, and contains a `:` separator. Empty username or
// empty password are still valid per the RFC.
func (ctx *context) BasicAuth() (user, pass string, ok bool) {
	const prefix = "Basic "
	h := ctx.request.Header("Authorization")
	if len(h) < len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return
	}
	raw, err := base64.StdEncoding.DecodeString(h[len(prefix):])
	if err != nil {
		return
	}
	s := string(raw)
	i := strings.IndexByte(s, ':')
	if i < 0 {
		return
	}
	return s[:i], s[i+1:], true
}
