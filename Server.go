package rweb

import (
	"bufio"
	"bytes"
	stdctx "context"
	"crypto/cipher"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/rohanthewiz/element"
	"github.com/rohanthewiz/rweb/consts"
	"github.com/rohanthewiz/rweb/core/rtr"
)

type ServerOptions struct {
	// Address is the non-TLS  listen address. When UseTLS is true,
	// this is the address for the HTTP server which will redirect to the HTTPS server.
	// TCP addresses can be port only or address only in which case a high port is chosen. See: https://pkg.go.dev/net#Listen
	Address string
	TLS     TLSCfg
	// Verbose has the server log, at info level, what it sets up and
	// serves: its listening address, proxy routes and targets, and SSE
	// streams starting and ending. See Logger for the full policy.
	Verbose bool
	// Debug has the server log, at debug level, a trace of each request
	// (routing decisions, bodies) and the failures that are the client's
	// doing (it left mid-response, a stream was cut short). The logger's own
	// level must let debug through as well: with the default logger, call
	// logger.InitLog (its default level is debug) or logger.SetLogLevel.
	Debug bool
	// DebugRequestContext logs each request's whole context (%#v) at debug
	// level after it is handled. Very verbose; for working on rweb itself.
	DebugRequestContext bool
	URLOptions          URLOptions
	// ReadyChan is a channel signalling that the server is about to enter its listen loop -- effectively running.
	// It should be a buffered chan (cap 1 is all that is needed), so there is no chance the server will hang
	ReadyChan chan struct{}
	// Cookie holds server-wide default settings for cookies
	Cookie CookieConfig
	SSECfg SSECfg

	// MultipartMaxMemory is the in-memory cap (in bytes) used when parsing
	// multipart/form-data bodies. The form is parsed only when a handler first
	// reads it (GetFormFile, GetFormFiles, FormValue). Form parts beyond this
	// cap spill to temp files (which Cleanup removes after each request). When zero, the
	// framework default (32 MB, matching net/http) is used. Set this lower
	// for endpoints that do not expect uploads, or higher for upload-heavy
	// services where temp-file spillover is undesirable.
	MultipartMaxMemory int64

	// MaxRequestBodySize caps the request body size in bytes, for both
	// Content-Length and chunked bodies. Requests over the cap receive 413
	// Request Entity Too Large and the connection is closed: a
	// Content-Length over it before any handler runs, a chunked body when
	// the read of it passes the cap. 0 selects the default (100 MB); a
	// negative value disables the cap entirely.
	//
	// The body is read only when a handler asks for it (Body, BodyReader,
	// the form accessors), so the cap bounds what Body() may hold in memory
	// and what any reader may be made to process; a body nobody reads costs
	// nothing whatever its size. rweb.MaxBody lowers the cap for the routes
	// it is put in front of.
	MaxRequestBodySize int64

	// StaticContainSymlinks makes StaticFiles / StaticFilesAbs refuse (404) a
	// file whose *resolved* location is outside the served root — that is, a
	// symlink inside the root pointing out of it. Symlinks that stay within
	// the root keep working, as does a root that is itself a symlink.
	//
	// The default (false) follows symlinks wherever they lead, as nginx and
	// net/http's FileServer do: whoever can create a link in the served
	// directory is normally the operator, and linking shared assets in is a
	// common deployment layout. Turn this on when that assumption does not
	// hold — the root is writable by less-trusted parties (upload or
	// extraction directories, per-user content), where a planted link would
	// otherwise expose any file the process can read.
	//
	// The file is opened through an os.Root on the served directory, so the
	// check and the open are one step: a link swapped in mid-request cannot
	// redirect it (see openContained).
	StaticContainSymlinks bool

	// Connection limits. For each one, zero selects the default and a
	// negative value disables it. See conn_limits.go for how the deadlines
	// follow a connection from one request to the next.

	// MaxHeaderBytes caps the request line plus all header lines of one
	// request, in bytes. A request over it gets 431 Request Header Fields
	// Too Large and the connection is closed. Default 1 MB.
	MaxHeaderBytes int

	// ReadHeaderTimeout bounds reading a request's head: from its first byte
	// to the end of its headers. On a new connection it also bounds the wait
	// for that first byte, which covers the TLS handshake. A head that does
	// not arrive in time gets 408 Request Timeout. Default 30 s.
	ReadHeaderTimeout time.Duration

	// IdleTimeout bounds the wait for the next request on a keep-alive
	// connection. When it runs out the connection is closed without a
	// response. Default 120 s.
	IdleTimeout time.Duration

	// ReadTimeout bounds reading a request's body: the whole body must have
	// arrived within it, counted from the handler's first read of the body
	// (the body is read on demand, so time the handler spends before asking
	// for it is not charged to the client; time it spends between reads
	// is). A body that does not arrive in time gets 408. Off by default:
	// large uploads on slow links are legitimate, and MaxRequestBodySize
	// already bounds the size.
	ReadTimeout time.Duration

	// WriteTimeout bounds any single stalled write of a response: each piece
	// of at most 1 MB (headers, body, a chunk, a slice of a streamed file)
	// must be taken by the client within it. It is not a cap on the whole
	// response, so a long download that keeps moving is unaffected. A write
	// that times out ends the response and closes the connection. Off by
	// default; SSE streams have their own, see SSECfg.WriteTimeout.
	WriteTimeout time.Duration

	// ShutdownTimeout is how long Run waits, after SIGINT or SIGTERM, for
	// requests in progress to finish before it closes their connections
	// (see Shutdown, which Run calls with this timeout). Zero selects the
	// default (10 s); a negative value closes every connection at once.
	// It does not apply to Shutdown called directly, which takes a context.
	ShutdownTimeout time.Duration

	// ProxyResponseHeaderTimeout bounds how long a Proxy route waits for the
	// upstream's response headers, from the end of sending it the request.
	// An upstream that has not answered in time gets the client a 504
	// Gateway Timeout. It does not bound the response body, which streams
	// for as long as it takes. Zero selects the default (60 s, nginx's
	// proxy_read_timeout); a negative value waits as long as the client
	// stays connected.
	ProxyResponseHeaderTimeout time.Duration

	// ProxyReadTimeout bounds each read of a Proxy route's upstream response
	// body, once its headers are in: an upstream that sends nothing for
	// this long mid-body has its request cancelled, and the client's
	// connection is closed, so the client sees a truncated body. It times
	// the wait for the upstream only, not the writes to the client, so a
	// slow client does not trip it. Off by default (zero or negative), as
	// ReadTimeout is: a proxied event stream or long poll may rightly go
	// quiet for minutes, and nginx's 60 s proxy_read_timeout default is
	// known for cutting those off. Set it above the longest silence an
	// upstream may keep (an SSE upstream's heartbeat interval, say).
	ProxyReadTimeout time.Duration

	// Logger receives the server's own log lines. Nil selects the default,
	// which writes through github.com/rohanthewiz/logger (configure it with
	// logger.InitLog). A *slog.Logger fits as it is. Errors and warnings
	// are always logged; info and debug lines only with Verbose and Debug.
	// See the Logger type for which line goes out at which level.
	Logger Logger

	// TrustedProxies lists the peers (by address prefix) whose forwarding
	// headers are believed: ClientIP reads X-Forwarded-For and X-Real-IP
	// only from them, and a Proxy route passes on their X-Forwarded-Proto
	// and X-Forwarded-Host instead of replacing them with this hop's.
	//
	//	nil (default)        DefaultTrustedProxies(): loopback and private
	//	                     ranges, so nginx on the host or a Docker/VPC
	//	                     network works unconfigured
	//	NoTrustedProxies()   none: ClientIP is always the peer's address
	//	TrustAllProxies()    every peer: ClientIP as before N-055 (leftmost
	//	                     X-Forwarded-For entry); only safe when every
	//	                     path to the server goes through proxies that
	//	                     overwrite the header
	//	your own list        e.g. append(rweb.DefaultTrustedProxies(),
	//	                     netip.MustParsePrefix("203.0.113.0/24"))
	//
	// A single address is a full-length prefix ("203.0.113.7/32"). The
	// list is copied when the server is created. See client_ip.go for how
	// X-Forwarded-For is walked.
	TrustedProxies []netip.Prefix
}

// defaultMaxRequestBodySize is the request-body cap used when
// ServerOptions.MaxRequestBodySize is zero. Generous enough for large
// uploads while still bounding what a single request can make us allocate.
const defaultMaxRequestBodySize int64 = 100 << 20 // 100 MB

type SSECfg struct {
	SendConnectedEvent bool // Whether to send "Connected" event to clients

	// WriteTimeout bounds each flush of an event stream. It is what lets go
	// of a client that stays connected but has stopped reading: without it
	// that stream's goroutine (and its SSEHub registration) would live as
	// long as the TCP connection. It applies whether or not
	// ServerOptions.WriteTimeout is set, since an event stream has no end of
	// its own to bound it. Zero selects the default (30 s); negative disables.
	WriteTimeout time.Duration

	// AllowedOrigins lists the other origins whose pages may read an event
	// stream (CORS). Empty, the default, sends no Access-Control-Allow-Origin,
	// so only the server's own pages can read a stream; an app that sets the
	// header itself (in middleware, before SetSSE) keeps its own value.
	//
	//	"*"                        -> Access-Control-Allow-Origin: *
	//	"https://app.example.com"  -> that origin exactly (scheme, host, port)
	//	"app.example.com[:port]"   -> that host under any scheme
	//	"null"                     -> the opaque origin (sandboxed frames, file:)
	//
	// A listed origin is echoed back with Vary: Origin. The rules are those
	// of WSOptions.AllowedOrigins. EventSource sends no preflight, so nothing
	// else is needed for a stream read without credentials; one opened with
	// withCredentials also needs Access-Control-Allow-Credentials: true, which
	// is left to the app (middleware) since it exposes cookie-authenticated
	// data, and browsers refuse it alongside "*".
	//
	// This was "*" on every stream before: any website could then read a
	// stream through its visitor's browser, which reaches localhost and the
	// intranet as well as the internet.
	AllowedOrigins []string
}

type URLOptions struct {
	// KeepTrailingSlashes is used to determine if trailing slashes should be kept in the URL path
	KeepTrailingSlashes bool
}

// ServerOption is a functional option for configuring a Server.
type ServerOption func(*ServerOptions)

// WithAddress sets the non-TLS listen address for the server.
// When UseTLS is true, this is the address for the HTTP server which will redirect to the HTTPS server.
// TCP addresses can be port only or address only in which case a high port is chosen.
// Example: WithAddress(":8080")
func WithAddress(addr string) ServerOption {
	return func(opts *ServerOptions) {
		opts.Address = addr
	}
}

// WithTLS configures TLS/HTTPS for the server.
// Example: WithTLS(":8443", "cert.pem", "key.pem")
func WithTLS(tlsAddr, certFile, keyFile string) ServerOption {
	return func(opts *ServerOptions) {
		opts.TLS = TLSCfg{
			UseTLS:   true,
			TLSAddr:  tlsAddr,
			CertFile: certFile,
			KeyFile:  keyFile,
		}
	}
}

// WithTLSConfig sets a custom TLS configuration.
func WithTLSConfig(cfg TLSCfg) ServerOption {
	return func(opts *ServerOptions) {
		opts.TLS = cfg
	}
}

// WithVerbose enables verbose logging for the server.
func WithVerbose() ServerOption {
	return func(opts *ServerOptions) {
		opts.Verbose = true
	}
}

// WithDebug enables debug mode for the server.
func WithDebug() ServerOption {
	return func(opts *ServerOptions) {
		opts.Debug = true
	}
}

// WithLogger sets the Logger the server writes its own log lines to. nil
// keeps the default (github.com/rohanthewiz/logger).
// Example: WithLogger(slog.Default())
func WithLogger(l Logger) ServerOption {
	return func(opts *ServerOptions) {
		opts.Logger = l
	}
}

// WithDebugRequestContext enables debug logging for request context.
func WithDebugRequestContext() ServerOption {
	return func(opts *ServerOptions) {
		opts.DebugRequestContext = true
	}
}

// WithKeepTrailingSlashes configures whether to keep trailing slashes in URL paths.
func WithKeepTrailingSlashes() ServerOption {
	return func(opts *ServerOptions) {
		opts.URLOptions.KeepTrailingSlashes = true
	}
}

// WithReadyChan sets a channel that will receive a signal when the server is ready to accept connections.
// The channel should be buffered with capacity of at least 1 to avoid blocking.
// Example: readyCh := make(chan struct{}, 1); WithReadyChan(readyCh)
func WithReadyChan(ch chan struct{}) ServerOption {
	return func(opts *ServerOptions) {
		opts.ReadyChan = ch
	}
}

// WithCookie sets server-wide default cookie configuration.
// Example: WithCookie(rweb.CookieConfig{HttpOnly: true, SameSite: rweb.SameSiteLaxMode})
func WithCookie(cfg CookieConfig) ServerOption {
	return func(opts *ServerOptions) {
		opts.Cookie = cfg
	}
}

// WithSSEConfig sets the SSE (Server-Sent Events) configuration.
func WithSSEConfig(cfg SSECfg) ServerOption {
	return func(opts *ServerOptions) {
		opts.SSECfg = cfg
	}
}

// WithSSESendConnectedEvent configures whether to send a "Connected" event to SSE clients.
func WithSSESendConnectedEvent() ServerOption {
	return func(opts *ServerOptions) {
		opts.SSECfg.SendConnectedEvent = true
	}
}

// WithMultipartMaxMemory sets the in-memory cap (in bytes) used when parsing
// multipart/form-data bodies. A value of 0 (or negative) selects the default
// of 32 MB. Bytes beyond the cap spill to temporary files which the framework
// cleans up automatically at the end of each request.
//
// Example: WithMultipartMaxMemory(8 << 20) // 8 MB cap
func WithMultipartMaxMemory(n int64) ServerOption {
	return func(opts *ServerOptions) {
		opts.MultipartMaxMemory = n
	}
}

// WithMaxRequestBodySize caps the request body size in bytes (both
// Content-Length and chunked bodies). Requests over the cap receive
// 413 Request Entity Too Large. 0 selects the default (100 MB); a negative
// value disables the cap.
//
// Example: WithMaxRequestBodySize(10 << 20) // 10 MB cap
func WithMaxRequestBodySize(n int64) ServerOption {
	return func(opts *ServerOptions) {
		opts.MaxRequestBodySize = n
	}
}

// WithStaticContainSymlinks makes static file routes refuse files that
// resolve, through a symlink, to somewhere outside the served root.
// See ServerOptions.StaticContainSymlinks for when to want it.
func WithStaticContainSymlinks() ServerOption {
	return func(opts *ServerOptions) {
		opts.StaticContainSymlinks = true
	}
}

// WithMaxHeaderBytes caps the request line plus headers of one request, in
// bytes; a request over it gets 431. 0 selects the default (1 MB); a
// negative value disables the cap.
func WithMaxHeaderBytes(n int) ServerOption {
	return func(opts *ServerOptions) {
		opts.MaxHeaderBytes = n
	}
}

// WithReadHeaderTimeout bounds reading a request's head (and, on a new
// connection, the TLS handshake and the wait for the first byte). 0 selects
// the default (30 s); a negative value disables it.
func WithReadHeaderTimeout(d time.Duration) ServerOption {
	return func(opts *ServerOptions) {
		opts.ReadHeaderTimeout = d
	}
}

// WithIdleTimeout bounds the wait for the next request on a keep-alive
// connection. 0 selects the default (120 s); a negative value disables it.
func WithIdleTimeout(d time.Duration) ServerOption {
	return func(opts *ServerOptions) {
		opts.IdleTimeout = d
	}
}

// WithReadTimeout bounds reading a request's body, from the handler's first
// read of it. Off by default (0 or negative).
func WithReadTimeout(d time.Duration) ServerOption {
	return func(opts *ServerOptions) {
		opts.ReadTimeout = d
	}
}

// WithWriteTimeout bounds any single stalled write of a response (not the
// whole response). Off by default (0 or negative).
func WithWriteTimeout(d time.Duration) ServerOption {
	return func(opts *ServerOptions) {
		opts.WriteTimeout = d
	}
}

// WithSSEWriteTimeout bounds each flush of an event stream, freeing a client
// that stopped reading. 0 selects the default (30 s); a negative value
// disables it.
func WithSSEWriteTimeout(d time.Duration) ServerOption {
	return func(opts *ServerOptions) {
		opts.SSECfg.WriteTimeout = d
	}
}

// WithSSEAllowedOrigins lets pages on the given origins read event streams;
// see SSECfg.AllowedOrigins. "*" allows every origin.
func WithSSEAllowedOrigins(origins ...string) ServerOption {
	return func(opts *ServerOptions) {
		opts.SSECfg.AllowedOrigins = slices.Clone(origins)
	}
}

// WithTrustedProxies sets the peers whose forwarding headers are believed;
// see ServerOptions.TrustedProxies. With no arguments no peer is trusted
// (the empty list, not the default): the list is always non-nil here, since
// a nil one would select DefaultTrustedProxies.
func WithTrustedProxies(prefixes ...netip.Prefix) ServerOption {
	return func(opts *ServerOptions) {
		opts.TrustedProxies = append([]netip.Prefix{}, prefixes...)
	}
}

// WithProxyResponseHeaderTimeout bounds the wait of a Proxy route for the
// upstream's response headers; past it the client gets a 504. 0 selects the
// default (60 s); a negative value disables it.
func WithProxyResponseHeaderTimeout(d time.Duration) ServerOption {
	return func(opts *ServerOptions) {
		opts.ProxyResponseHeaderTimeout = d
	}
}

// WithProxyReadTimeout bounds each read of a Proxy route's upstream body;
// an upstream that stalls longer mid-body is cut off and the client's
// connection closed. Off by default; 0 or a negative value keeps it off.
func WithProxyReadTimeout(d time.Duration) ServerOption {
	return func(opts *ServerOptions) {
		opts.ProxyReadTimeout = d
	}
}

// WithOptions creates a ServerOption from a ServerOptions struct.
// This is provided for backwards compatibility with the old configuration style.
// Example: WithOptions(ServerOptions{Address: ":8080", Verbose: true})
func WithOptions(serverOpts ServerOptions) ServerOption {
	return func(opts *ServerOptions) {
		// Copy fields individually to avoid issues with channel copying
		opts.Address = serverOpts.Address
		opts.TLS = serverOpts.TLS
		opts.Verbose = serverOpts.Verbose
		opts.Debug = serverOpts.Debug
		opts.DebugRequestContext = serverOpts.DebugRequestContext
		opts.URLOptions = serverOpts.URLOptions
		opts.ReadyChan = serverOpts.ReadyChan
		opts.Cookie = serverOpts.Cookie
		opts.SSECfg = serverOpts.SSECfg
		opts.MultipartMaxMemory = serverOpts.MultipartMaxMemory
		opts.MaxRequestBodySize = serverOpts.MaxRequestBodySize
		opts.StaticContainSymlinks = serverOpts.StaticContainSymlinks
		opts.MaxHeaderBytes = serverOpts.MaxHeaderBytes
		opts.ReadHeaderTimeout = serverOpts.ReadHeaderTimeout
		opts.IdleTimeout = serverOpts.IdleTimeout
		opts.ReadTimeout = serverOpts.ReadTimeout
		opts.WriteTimeout = serverOpts.WriteTimeout
		opts.ShutdownTimeout = serverOpts.ShutdownTimeout
		opts.ProxyResponseHeaderTimeout = serverOpts.ProxyResponseHeaderTimeout
		opts.ProxyReadTimeout = serverOpts.ProxyReadTimeout
		opts.Logger = serverOpts.Logger
		opts.TrustedProxies = serverOpts.TrustedProxies
	}
}

// SSEvent when received from a source channel will set the Type into the event return to the client,
// otherwise the Type will be set from whatever is in the context, set by SetupSSE() or SSEHandler()
//
// On the wire (fields left empty are not written):
//
//	event: <Type>
//	id: <ID>
//	retry: <Retry in whole milliseconds>
//	data: <Data's text, one data: line per line>
//	<blank line>
type SSEvent struct {
	Type string // or event name
	Data interface{}

	// ID sets the browser's last event ID. After a dropped connection,
	// EventSource reconnects with it in the Last-Event-ID request header
	// (consts.HeaderLastEventID), so the handler can resume from there. CR,
	// LF and NUL are removed: a line break would start a forged field, and a
	// browser ignores an id containing NUL. Empty: no id: line, and the
	// browser keeps the last ID it had.
	ID string

	// Retry sets how long EventSource waits before reconnecting after the
	// stream drops. Sent in whole milliseconds, rounded up; zero or
	// negative: no retry: line, and the browser keeps its delay (a few
	// seconds by default).
	Retry time.Duration
}

// sseKeepalive is a sentinel type sent by SSEHub's heartbeat goroutine.
// When sendSSE encounters this value, it writes an SSE comment (`:keepalive\n\n`)
// which keeps the connection alive without triggering EventSource's onmessage.
type sseKeepalive struct{}

// SSEClose, sent on an SSE events channel, ends that client's stream: the
// sender flushes what it has written and returns, the connection is closed,
// and nothing is sent for the sentinel itself. Prefer it to closing the
// channel when the channel is shared or will be reused.
//
// The bare string "close" still ends a stream too, for compatibility. That
// older sentinel means a payload whose text is "close" cannot be sent as a
// bare string; wrap it in an SSEvent (SSEvent{Type: "message", Data: "close"}),
// which is always sent as an event. SSEClose has its own unexported type, so
// no payload can be mistaken for it.
var SSEClose = sseCloseSignal{}

// sseCloseSignal is the type of SSEClose. An empty struct is comparable, so
// sendSSE can test for it with ==.
type sseCloseSignal struct{}

type TLSCfg struct {
	TLSAddr  string // [Port] to listen on for TLS
	CertFile string // Path to certificate file
	KeyFile  string // Path to private key file
	UseTLS   bool   // Whether to use TLS

	// Config, when non-nil, is used for the TLS listener instead of loading
	// CertFile/KeyFile once at startup. This is the extension point for dynamic
	// certificate sources: an autocert.Manager's TLSConfig() (in-process
	// Let's Encrypt issuance/renewal via its GetCertificate callback) or a
	// hot-reloading file store that picks up certbot-renewed certs without a
	// restart. The static-file path can't do either, since LoadX509KeyPair
	// pins whatever was on disk at boot for the life of the process.
	// A zero MinVersion is raised to TLS 1.2 to match the static path.
	Config *tls.Config

	// The two fields below are read only by RunWithHttpsRedirect, for its
	// plain-HTTP listener on Address (see https_redirect.go).

	// ACMEWebroot, when set, makes that listener answer ACME HTTP-01
	// challenges from this certbot --webroot directory before redirecting
	// everything else (ACMEWebrootHandler), so `certbot renew --webroot -w
	// <dir>` can renew the certificate with the site up. Pair it with a
	// Config whose GetCertificate reloads the renewed files.
	ACMEWebroot string

	// RedirectPort is the HTTPS port the redirect sends browsers to. Empty
	// means the port the TLS listener is bound to (TLSAddr's). Set it when a
	// port mapping publishes HTTPS on another port: a container listening on
	// :8443 behind a published 443 sets "443".
	RedirectPort string
}

// Server is the HTTP Server.
type Server struct {
	handlers     []Handler
	contextPool  sync.Pool
	radixRouter  *rtr.RadixRouter[Handler]
	hashRouter   *rtr.HashRouter[Handler]
	errorHandler func(Context, error)
	options      ServerOptions

	// log is options.Logger, or the default when that is nil, resolved once
	// in NewServer so every call site can use it without a nil check. See
	// logging.go for which lines go out at which level.
	log Logger

	// trustedProxies is options.TrustedProxies resolved once in NewServer
	// (nil → the default list; otherwise a masked copy). Never nil-vs-empty
	// ambiguous after that: empty means no peer is trusted. See client_ip.go.
	trustedProxies []netip.Prefix

	// notFoundHandler and methodNotAllowedHandler, when set, write the
	// response for a request no route matched (404) or one whose path is
	// routed under other methods only (405). Nil keeps the default: the
	// status alone, with an empty body. See SetNotFoundHandler.
	notFoundHandler         Handler
	methodNotAllowedHandler Handler

	// radixRoutes records each :param / *wildcard route as it is added, so
	// Routes and ListRoutes can show them. The radix tree keeps no list of
	// its routes and cannot give back a pattern from its compressed nodes;
	// recording at Add is far simpler than walking the tree to rebuild one.
	// Exact routes need no such record: the hash router's maps are the list.
	radixRoutes []rtr.RouteList
	// listenAddr is the address of the listener most recently served
	// (GetListenAddr). Guarded by lifeMu: Serve sets it from its own
	// goroutine while the caller may already be reading it.
	listenAddr string

	// limits is options' connection limits with defaults applied, resolved
	// once in NewServer so the per-request path reads plain values.
	limits connLimits

	// cookieAEAD seals and opens cookie values when
	// options.Cookie.EncryptionKey is set; nil means encryption is off.
	// cookieAEADErr holds a bad-key error so cookie operations can fail
	// closed instead of quietly writing plaintext.
	cookieAEAD    cipher.AEAD
	cookieAEADErr error

	// baseCtx is the parent of every request context (Request().Context()),
	// and Shutdown cancels it, so in-flight handlers, SSE producers and
	// outbound calls tied to their request learn the server is going away.
	// It reaches handlers blocked on something other than the conn, which
	// the connection registry below cannot. Each connection snapshots it
	// when it starts (request.baseCtx), so the lock is taken once per
	// connection, not per request. Serve and Run renew it if a previous
	// Shutdown cancelled it, so a server can be run again. Guarded by baseMu.
	baseMu     sync.Mutex
	baseCtx    stdctx.Context
	baseCancel stdctx.CancelFunc

	// Lifecycle: the listeners being served and the connections open on
	// them, so Shutdown can close the former, wake idle connections, wait
	// for the rest and, at its deadline, close them. The design (and why a
	// registry after all) is in shutdown.go. lifeMu guards everything here
	// but inShutdown, which the request loop reads once per request without
	// the lock.
	lifeMu    sync.Mutex
	listeners map[net.Listener]struct{}
	conns     map[*trackedConn]struct{}
	// connsGone is closed when conns becomes empty while a Shutdown waits.
	connsGone chan struct{}
	// shutdowns counts Shutdown calls in progress; beginServing does not
	// re-arm the server while one runs.
	shutdowns int
	// inShutdown is set when a Shutdown starts and cleared by the next
	// Serve or Run once no Shutdown is running.
	inShutdown atomic.Bool

	// proxyClient is the HTTP client Proxy routes send upstream requests
	// with, built by the first Proxy registration (proxyHTTPClient, in
	// proxy.go) and shared by every Proxy route of this server. An atomic
	// pointer because Shutdown reads it from whatever goroutine calls it,
	// with no other ordering against a registration.
	proxyClientOnce sync.Once
	proxyClient     atomic.Pointer[http.Client]
}

// NewServer creates a new HTTP server with an optional ServerOptions struct.
// Example:
//
//	s := rweb.NewServer(rweb.ServerOptions{
//	    Address: ":8080",
//	    Verbose: true,
//	})
//
// Or without options for defaults:
//
//	s := rweb.NewServer()
func NewServer(options ...ServerOptions) *Server {
	radRtr := &rtr.RadixRouter[Handler]{}
	hashRtr := rtr.NewHashRouter[Handler]()

	// Initialize with default options
	opts := ServerOptions{}

	// Apply options if provided
	if len(options) > 0 {
		opts = options[0]
	}

	s := &Server{
		radixRouter:  radRtr,
		hashRouter:   hashRtr,
		options:      opts,
		log:          orDefaultLogger(opts.Logger),
		limits:       resolveConnLimits(opts),
		errorHandler: defaultErrorHandler,
	}

	// After s.log, which reports an invalid entry.
	s.trustedProxies = resolveTrustedProxies(opts.TrustedProxies, s.log)

	// Validate ready channel capacity. Serve's send on it does not block
	// (see Serve), so with no buffer the signal is lost unless the caller
	// is already waiting at that instant, and a caller that waits after
	// will hang. A misconfiguration, so a warning whatever Verbose says.
	if opts.ReadyChan != nil && cap(opts.ReadyChan) < 1 {
		s.log.Warn("rweb: ReadyChan has no buffer; the ready signal may be missed and a waiting caller hang",
			"capacity", cap(opts.ReadyChan))
	}

	s.handlers = []Handler{
		func(c Context) error { // default handler
			ctx := c.(*context)
			var hdlr Handler

			if s.options.Debug {
				s.log.Debug("rweb: routing", "method", ctx.request.method, "path", ctx.request.path)
			}

			// Try exact match first
			hdlr = s.hashRouter.Lookup(ctx.request.method, ctx.request.path)
			if hdlr == nil {
				// The wire path already answers unknown methods with 501
				// before any handler runs; this catches the synthetic
				// s.Request(...), which has no such gate. Checked on the
				// hash-miss path only, so exact-route hits pay nothing.
				if !isValidRequestMethod(ctx.request.method) {
					if s.options.Debug {
						s.log.Debug("rweb: unknown method, returning 501", "method", ctx.request.method)
					}
					ctx.SetStatus(consts.StatusNotImplemented)
					return nil
				}
				if s.options.Debug {
					s.log.Debug("rweb: no exact route, trying the radix router", "path", ctx.request.path)
				}
				hdlr = s.lookupRadix(ctx, ctx.request.method)
			}

			// HEAD is served by the GET handler when no HEAD route matches
			// (RFC 9110 §9.3.2: HEAD is GET without the body). The handler
			// runs as for GET and sees Method() == "HEAD"; writeResponse
			// sends its headers, Content-Length included, and drops the
			// body. An explicit s.Head(...) route still takes precedence.
			if hdlr == nil && ctx.request.method == consts.MethodHead {
				hdlr = s.lookupGetForHead(ctx)
			}

			if hdlr == nil {
				// No route for this method. If the path is routed under some
				// other method the resource exists, so the answer is 405 with
				// an Allow header listing what is accepted (RFC 9110 §15.5.6),
				// not 404. The probe runs only on this miss path, so matched
				// requests pay nothing for it.
				if allow := s.allowedMethods(ctx.request.path, ctx.request.params[:0]); allow != "" {
					if s.options.Debug {
						s.log.Debug("rweb: path routed for other methods only, returning 405",
							"path", ctx.request.path, "allow", allow)
					}
					ctx.response.SetHeader(consts.HeaderAllow, allow)
					ctx.SetStatus(consts.StatusMethodNotAllowed)
					// The hook runs with the status and Allow header already
					// set, so a handler that only writes a body still sends
					// a correct 405. It may change either.
					if s.methodNotAllowedHandler != nil {
						return s.methodNotAllowedHandler(c)
					}
					return nil
				}
				if s.options.Debug {
					s.log.Debug("rweb: no route, returning 404", "path", ctx.request.path)
				}
				ctx.SetStatus(consts.StatusNotFound)
				// As for 405: status first, so a body-only hook is enough.
				if s.notFoundHandler != nil {
					return s.notFoundHandler(c)
				}
				return nil
			}

			return hdlr(c)
		},
	}

	// Build the cookie cipher once, up front. A bad key is logged here
	// rather than panicking (NewServer has no error return), and is also
	// returned by every cookie set/get, so it cannot go unnoticed.
	s.cookieAEAD, s.cookieAEADErr = newCookieAEAD(opts.Cookie.EncryptionKey)
	if s.cookieAEADErr != nil {
		s.log.Error("rweb: bad cookie encryption key; cookie operations will fail until it is fixed",
			"error", s.cookieAEADErr)
	}

	s.baseCtx, s.baseCancel = stdctx.WithCancel(stdctx.Background())

	s.contextPool.New = func() any { return s.newContext() }
	return s
}

// defaultErrorHandler is the error handler a new Server starts with, and
// what SetErrorHandler(nil) restores. It logs the error under a random code
// and sends a small HTML page carrying the same code, so a user's report can
// be matched to the log line without the page leaking the error itself.
//
// A status the handler already chose (anything but 0 or 200) is kept: a
// handler that set 403 and then returned an error still sends a 403. The
// page's heading uses that status's own reason phrase, so the proxy's 502
// reads "502 Bad Gateway" rather than "502 Internal Server Error".
// http.StatusText rather than consts.StatusTextFromCode: the latter lists
// only the statuses rweb itself sends, and a handler may pick any.
func defaultErrorHandler(ctx Context, err error) {
	errCode := GenRandString(8, true)
	// The code is the key that joins this line to the page the client got.
	ctxLogger(ctx).Error("rweb: request failed", "code", errCode,
		"method", ctx.Request().Method(), "path", ctx.Request().Path(), "error", err)

	if ctx.Response().Status() == 0 || ctx.Response().Status() == consts.StatusOK {
		ctx.SetStatus(consts.StatusInternalServerError)
	}
	status := ctx.Response().Status()
	text := http.StatusText(status)
	if text == "" {
		text = "Error"
	}
	_ = ctx.WriteHTML(fmt.Sprintf("<h3>%d %s</h3>\n<p>Error code: %s</p>",
		status, text, errCode))
}

// SetErrorHandler replaces the handler that answers a request whose handler
// chain returned an error or panicked. It is called after any stream the
// handler attached has been dropped, with whatever status and headers the
// handler had set, and writes the response through ctx as a handler would.
// It is not called for a WebSocket after its upgrade (the 101 is out, so
// there is no response to write) or for a client that went away mid-proxy.
// nil restores the default (defaultErrorHandler: log under a random code,
// send a short HTML page with that code).
//
// Like route registration, call it before serving: the request path reads
// it without a lock.
func (s *Server) SetErrorHandler(h func(Context, error)) {
	if h == nil {
		h = defaultErrorHandler
	}
	s.errorHandler = h
}

// SetNotFoundHandler sets a handler for requests that match no route under
// any method. It runs at the end of the middleware chain, in place of a
// route handler, with the status already set to 404; it typically just
// writes a body, and may change the status. An error it returns goes to the
// error handler as any handler's would. nil restores the default: a 404 with
// an empty body.
//
// Only unrouted requests reach it. A route's own 404 (a missing file under
// StaticFiles, or a handler that sets 404 itself) is that route's response.
//
// Call it before serving.
func (s *Server) SetNotFoundHandler(h Handler) {
	s.notFoundHandler = h
}

// SetMethodNotAllowedHandler sets a handler for requests whose path is routed
// under other methods but not this one. It runs with the status already set
// to 405 and the Allow header listing the accepted methods (RFC 9110
// §15.5.6), and otherwise behaves as SetNotFoundHandler's hook. nil restores
// the default: the 405 and Allow header with an empty body.
//
// A method rweb does not route at all is answered 501 before any handler
// runs and never reaches this hook.
//
// Call it before serving.
func (s *Server) SetMethodNotAllowedHandler(h Handler) {
	s.methodNotAllowedHandler = h
}

// baseContext returns the context request contexts currently derive from.
func (s *Server) baseContext() stdctx.Context {
	s.baseMu.Lock()
	defer s.baseMu.Unlock()
	if s.baseCtx == nil { // a Server not built by NewServer
		return stdctx.Background()
	}
	return s.baseCtx
}

// renewBaseContext replaces a base context that an earlier shutdown
// cancelled, so a Run (or Serve) after a Shutdown serves live request
// contexts again; beginServing calls it. Connections still open from before
// keep the cancelled one they took.
func (s *Server) renewBaseContext() {
	s.baseMu.Lock()
	defer s.baseMu.Unlock()
	if s.baseCtx == nil || s.baseCtx.Err() != nil {
		s.baseCtx, s.baseCancel = stdctx.WithCancel(stdctx.Background())
	}
}

// cancelBaseContext cancels every request context derived from the current
// base: step 2 of Shutdown.
func (s *Server) cancelBaseContext() {
	s.baseMu.Lock()
	defer s.baseMu.Unlock()
	if s.baseCancel != nil {
		s.baseCancel()
	}
}

// routableMethods is the probe order for allowedMethods, and so the order
// methods appear in an Allow header. It is every method the routers keep a
// table for; a method outside this list can never be routed.
var routableMethods = [...]string{
	consts.MethodGet, consts.MethodHead, consts.MethodPost, consts.MethodPut,
	consts.MethodPatch, consts.MethodDelete, consts.MethodOptions,
	consts.MethodConnect, consts.MethodTrace,
}

// allowedMethods returns the methods with a route for path, comma-separated
// for an Allow header, or "" if the path is not routed under any method.
//
// The routers keep one table per method and nothing per path, so rather than
// maintain a second path→methods index (which would have to mirror both
// routers' matching rules, :params and *wildcards included), this asks each
// method's table the same question the request just asked. That is at most
// nine lookups, and only for requests that were about to 404 anyway.
//
// Matching is the same as for dispatch: hash router for exact paths, then
// the radix router for :param and *wildcard routes. One consequence is that a
// catch-all wildcard (e.g. GET "/*path") makes every path "exist" for GET, so
// a POST anywhere under it is a 405 rather than a 404. That is correct: the
// server would serve a GET there.
//
// HEAD is listed wherever GET is, since dispatch serves HEAD with the GET
// handler. routableMethods puts GET first, so getRouted is known by the time
// HEAD is probed.
//
// scratch is room for the radix probes' :params, which are thrown away: a
// probe only asks "is there a route?", and recording them on the request
// would leak them into whatever runs next. Dispatch passes the request's own
// params slice cut to length 0 (it is empty on this path, the lookup having
// missed), whose array the probes may write past its length but never
// lengthen. Not LookupNoAlloc: its stack buffer is zeroed on every call, nine
// times per probe here, which put ~30 ns on every 404.
func (s *Server) allowedMethods(path string, scratch []rtr.Parameter) string {
	var allow []string
	getRouted := false
	for _, m := range routableMethods {
		routed := s.hashRouter.Lookup(m, path) != nil
		if !routed {
			h, _ := s.radixRouter.LookupAppend(m, path, scratch)
			routed = h != nil
		}
		if m == consts.MethodGet {
			getRouted = routed
		} else if m == consts.MethodHead {
			routed = routed || getRouted
		}
		if routed {
			allow = append(allow, m)
		}
	}
	return strings.Join(allow, ", ")
}

// lookupGetForHead finds the GET handler for a HEAD request that matched no
// HEAD route, with the same hash-then-radix order as dispatch.
//
// A failed radix lookup leaves no :params behind (the tree cuts them back
// before it reports a miss), so the reset below has nothing to drop today.
// It stays as the statement of what the GET handler must see: the params of
// its own route only, never a HEAD route's that did not match.
func (s *Server) lookupGetForHead(ctx *context) Handler {
	ctx.request.params = ctx.request.params[:0]
	if h := s.hashRouter.Lookup(consts.MethodGet, ctx.request.path); h != nil {
		return h
	}
	return s.lookupRadix(ctx, consts.MethodGet)
}

// lookupRadix finds the radix route for method and the request's path, and
// appends its :params to the request's own slice.
//
// LookupAppend rather than LookupNoAlloc with a callback: the request keeps
// a params slice on the pooled context (capacity 8, cut to 0 by Clean), so
// the tree can append straight into it, with no stack buffer to fill and no
// call per param. The tree appends only the params of the route it returns
// (a miss appends none), and the values arrive raw; decodeParams decodes the
// new ones afterwards (decodeParam has the rule).
func (s *Server) lookupRadix(ctx *context, method string) Handler {
	from := len(ctx.request.params)
	hdlr, params := s.radixRouter.LookupAppend(method, ctx.request.path, ctx.request.params)
	ctx.request.params = params
	ctx.request.decodeParams(from)
	return hdlr
}

// NewServerWithOptions creates a new HTTP server with functional options.
// This allows for a more flexible configuration style using option functions.
// Example:
//
//	s := rweb.NewServerWithOptions(
//	    rweb.WithAddress(":8080"),
//	    rweb.WithVerbose(),
//	    rweb.WithTLS(":8443", "cert.pem", "key.pem"),
//	)
func NewServerWithOptions(options ...ServerOption) *Server {
	// Initialize with default options
	opts := ServerOptions{}

	// Apply functional options
	for _, option := range options {
		option(&opts)
	}

	// Use NewServer with the built options
	return NewServer(opts)
}

// AddMethod registers handler for method and path. A path with no :param or
// *wildcard segment goes to the hash router (one map lookup per request);
// any other goes to the radix router, and is also recorded for Routes.
func (s *Server) AddMethod(method string, path string, handler Handler) {
	if strings.IndexByte(path, consts.RuneColon) < 0 && strings.IndexByte(path, consts.RuneAsterisk) < 0 {
		s.hashRouter.Add(method, path, handler)
	} else {
		s.radixRouter.Add(method, path, handler)
		s.recordRadixRoute(method, path, handler)
	}
}

// recordRadixRoute adds a radix route to radixRoutes, replacing the entry for
// the same method and path if there is one, since a second Add of that pair
// replaces the handler in the tree too (as a second Add does in the hash
// router's map). A linear scan: registration is a startup cost, done once
// per route.
func (s *Server) recordRadixRoute(method, path string, handler Handler) {
	rt := rtr.RouteList{Method: method, Path: path, HandlerRef: fmt.Sprintf("%v", handler)}
	for i := range s.radixRoutes {
		if s.radixRoutes[i].Method == method && s.radixRoutes[i].Path == path {
			s.radixRoutes[i] = rt
			return
		}
	}
	s.radixRoutes = append(s.radixRoutes, rt)
}

// Get registers your function to be called when the given GET path has been requested.
func (s *Server) Get(path string, handler Handler) {
	s.AddMethod(consts.MethodGet, path, handler)
}

// Post registers your function to be called when the given POST path has been requested.
func (s *Server) Post(path string, handler Handler) {
	s.AddMethod(consts.MethodPost, path, handler)
}

// Put registers your function to be called when the given PUT path has been requested.
func (s *Server) Put(path string, handler Handler) {
	s.AddMethod(consts.MethodPut, path, handler)
}

func (s *Server) Patch(path string, handler Handler) {
	s.AddMethod(consts.MethodPatch, path, handler)
}

func (s *Server) Delete(path string, handler Handler) {
	s.AddMethod(consts.MethodDelete, path, handler)
}

func (s *Server) Head(path string, handler Handler) {
	s.AddMethod(consts.MethodHead, path, handler)
}

func (s *Server) Options(path string, handler Handler) {
	s.AddMethod(consts.MethodOptions, path, handler)
}

func (s *Server) Connect(path string, handler Handler) {
	s.AddMethod(consts.MethodConnect, path, handler)
}

func (s *Server) Trace(path string, handler Handler) {
	s.AddMethod(consts.MethodTrace, path, handler)
}

// SetupSSE sets the source channel for SSE events and allows you to either
// send the event to the source channel as an rweb.SSEvent from which the event type will be pulled,
// or explicitly state the (single) eventType here -- not flexible, but here if you need it.
// So if you are sending from the source rweb.SSEvent(s), you don't need to set eventTypeOption here
func (s *Server) SetupSSE(ctx Context, eventChan <-chan any, eventTypeOption ...string) error {
	evtType := ""
	if len(eventTypeOption) > 0 {
		evtType = eventTypeOption[0]
	}
	return ctx.SetSSE(eventChan, evtType)
}

// SSEHandler is a convenience method that creates a handler function for Server-Sent Events of a certain type.
// Note: SSEvent data from the source will override the event type set here.
// The eventsChan parameter is the channel from which events will be sourced.
// The optional eventType parameter specifies the event type (defaults to "message").
// Usage: s.Get("/events", s.SSEHandler(eventsChan, "update"))
//
// Every client of the route reads from the same eventsChan, and a value
// received from a channel goes to one receiver only: with several clients
// connected, each event reaches one of them, whichever stream's goroutine
// takes it, not all of them. That suits one client per route (or a work
// queue). To send every event to every connected client, use SSEHub, which
// gives each client its own channel and copies each broadcast into all of
// them.
func (s *Server) SSEHandler(eventsChan <-chan any, eventType ...string) Handler {
	// Default to "message" event type if not specified
	name := "message" // default event name
	if len(eventType) > 0 && eventType[0] != "" {
		name = eventType[0]
	}

	// Return a handler that sets up SSE for the given context
	return func(ctx Context) error {
		return s.SetupSSE(ctx, eventsChan, name)
	}
}

// WebSocketHandler is a type that handles WebSocket connections
// The handler receives a WebSocket connection for bidirectional communication
type WebSocketHandler func(*WSConn) error

// WebSocket registers a WebSocket handler for the given path
// The handler function receives a WebSocket connection after successful upgrade
// Usage: s.WebSocket("/ws", func(ws *WSConn) error { ... })
func (s *Server) WebSocket(path string, handler WebSocketHandler) {
	s.Get(path, func(ctx Context) error {
		if !ctx.IsWebSocketUpgrade() {
			return rejectWebSocketRequest(ctx)
		}

		// Upgrade the connection to WebSocket
		ws, err := ctx.UpgradeWebSocket()
		if errors.Is(err, ErrWebSocketOriginNotAllowed) {
			// A cross-origin handshake: refused with the 403 the upgrade
			// already set. The client's doing, not a server failure, so it
			// is neither logged nor handed to the error handler.
			return nil
		}
		if err != nil {
			// The error goes on to the error handler, which logs it (the
			// default one at error level), so here it is only a trace.
			if s.options.Debug {
				s.log.Debug("rweb: WebSocket upgrade failed", "path", ctx.Request().Path(), "error", err)
			}
			// If upgrade fails, return error (will send appropriate HTTP error response)
			return err
		}

		// Call the WebSocket handler with the upgraded connection
		// The handler is responsible for managing the WebSocket communication
		return handler(ws)
	})
}

// WebSocketWithOptions is WebSocket with per-route options: permessage-deflate
// compression (WSOptions.Compression, negotiated with clients that offer it),
// the origin check (AllowedOrigins, CheckOrigin), server pings
// (PingInterval, PongTimeout) and the write timeout (WriteTimeout). Zero
// fields keep the defaults s.WebSocket uses.
// Usage: s.WebSocketWithOptions("/ws", rweb.WSOptions{Compression: true}, handler)
func (s *Server) WebSocketWithOptions(path string, opts WSOptions, handler WebSocketHandler) {
	s.Get(path, func(ctx Context) error {
		c, ok := ctx.(*context)
		if !ok {
			return errors.New("rweb: WebSocketWithOptions needs the server's own context")
		}
		if !c.IsWebSocketUpgrade() {
			return rejectWebSocketRequest(ctx)
		}
		ws, err := c.upgradeWebSocket(opts)
		if errors.Is(err, ErrWebSocketOriginNotAllowed) {
			return nil // the 403 is set; see WebSocket
		}
		if err != nil {
			if s.options.Debug { // logged by the error handler; see WebSocket
				s.log.Debug("rweb: WebSocket upgrade failed", "path", ctx.Request().Path(), "error", err)
			}
			return err
		}
		return handler(ws)
	})
}

// Proxy sets up a reverse proxy for the provided path prefix to the specified target URL (targetURL can include a path)
// The pathPrefix can help us to distinguish between different proxy targets, from which we can strip any unneeded tokens (from the left)  in the handler
// If there is any prefix left after stripping, it is added to the leftmost of the target URL.
// If there is a path specified in the target URL, it is appended after the stripped prefix.
//
// How a request goes through (v0.3.0+; see proxy.go for the details):
//   - The upstream path is the target's path after the prefix tokens kept,
//     then the request path below pathPrefix ("/api", "api" and "/api/"
//     are one prefix). Dot segments in that part ("." and "..", also spelled
//     with %2e) are resolved inside it; a request whose ".." would climb
//     above pathPrefix ("/api/../admin") is answered 400 and never reaches
//     the upstream, so a route cannot be used to reach the upstream outside
//     its base path (v0.5.1+).
//   - The upstream's status, headers and body go to the client as sent, a
//     3xx included: redirects are not followed by the proxy. An absolute
//     Location or Content-Location on the target's own host is mapped under
//     pathPrefix; relative ones pass through (see proxyRedirect in proxy.go).
//   - The response body is streamed (rweb.Stream), not read into memory.
//   - A request body up to 256 KB is read first and sent to the upstream
//     with a Content-Length. A larger one is streamed to the upstream as
//     the client sends it, never held in memory: with the client's
//     Content-Length, or chunked if the client sent it chunked. For a
//     streamed upload the client's "Expect: 100-continue" is passed on, so
//     an upstream that refuses on the headers stops the upload at the
//     client. If the upstream answers before it has read the whole upload,
//     the client gets that answer and its connection is closed after it.
//     A streamed request cannot be replayed, so it is not retried when the
//     upstream closes a kept-alive connection under it (a 502); buffered
//     ones are.
//   - Hop-by-hop headers (Connection and the headers it names, Keep-Alive,
//     TE, Trailer, Transfer-Encoding, Upgrade, Proxy-*) are dropped in both
//     directions. X-Forwarded-For gets the client's IP appended;
//     X-Forwarded-Proto and X-Forwarded-Host are set to this hop's values.
//     The upstream sees its own host in Host.
//   - A WebSocket handshake keeps its upgrade; when the upstream answers 101
//     the client's connection is relayed to the upstream's as a tunnel
//     until either side closes, or Shutdown closes both. The upstream sees
//     the target's Host, so its origin check must admit the public origin.
//     An rweb upstream does so through X-Forwarded-Host when it trusts this
//     server (ServerOptions.TrustedProxies, by default loopback and private
//     ranges); otherwise list the origin in its WSOptions.AllowedOrigins.
//   - No response headers within ServerOptions.ProxyResponseHeaderTimeout
//     (default 60 s) is a 504; an unreachable or failing upstream is a 502.
//     Both go through the error handler. A client that leaves mid-call
//     cancels the upstream request and is recorded as 502 without it.
//   - With ServerOptions.ProxyReadTimeout set (off by default), an
//     upstream body that stalls longer than that mid-stream is cut off and
//     the client's connection closed (the client sees a truncated body).
//   - Every Proxy route of a server shares one HTTP client and connection
//     pool, whose idle connections Shutdown closes.
func (s *Server) Proxy(pathPrefix string, targetURL string, prefixTokensToRemove int) (err error) {
	return s.proxy(pathPrefix, targetURL, prefixTokensToRemove, nil)
}

// proxy is Proxy with an optional wrap applied to the proxy handler before it
// is registered. A Group passes its middleware chain (Group.wrap), so a proxy
// mounted on a group is behind the group's middleware; nil registers the
// handler bare.
func (s *Server) proxy(pathPrefix string, targetURL string, prefixTokensToRemove int, wrap func(Handler) Handler) (err error) {
	tURL, err := url.Parse(targetURL)
	if err != nil {
		return err
	}

	urlWithoutPath := tURL.Scheme + "://" + tURL.Host
	// We will not map to the level of the query string // qry := tURL.RawQuery

	// The prefix in the form the routes below are registered under (they
	// go through path.Join), without the slashes at either end: "/api/",
	// "api" and "/api" all become "api", the root "". Only a leading slash
	// used to be taken off, so "/api/" was looked for in the request path as
	// "api/" and "GET /api" went upstream as "<base>/api" (R-04).
	pathPrefix = strings.Trim(path.Clean("/"+pathPrefix), "/")

	// Strip off the left (most significant tokens as those can act as a switch between targets) -- keep the right side tokens here
	strippedPrefix := pathPrefix
	if prefixTokensToRemove > 0 {
		tokens := strings.Split(pathPrefix, "/")
		if len(tokens) >= prefixTokensToRemove {
			strippedPrefix = strings.Join(tokens[prefixTokensToRemove:], "/")
		}
	}

	// The server's own upstream client (proxy.go), built on the first Proxy
	// registration and shared by all of them. It replaces
	// http.DefaultClient, which had no timeout at all, followed redirects
	// itself, and kept its idle connections in a process-wide pool nothing
	// here could close.
	client := s.proxyHTTPClient()

	// Maps an upstream Location / Content-Location that points at the
	// target back under this route's prefix (proxyRedirect, proxy.go).
	redirect := newProxyRedirect(tURL, pathPrefix, strippedPrefix)

	// The per-read bound on the upstream body (proxyBodyReader, proxy.go);
	// 0 when off. Options are fixed before serving, so read once here.
	readTimeout := max(s.options.ProxyReadTimeout, 0)

	hdlr := func(ctx Context) (err error) {
		ctxReq := ctx.Request()

		// The request path minus the prefix, with its dot segments resolved
		// inside it (proxyRestPath, proxy.go), goes after the prefix tokens
		// kept and the target's own path. A path whose ".." would climb
		// above the prefix is refused here and never reaches the upstream:
		// joined as it was, it could name anything on the upstream, outside
		// the base path this route maps to (R-04).
		pathWoPrefix, ok := proxyRestPath(ctxReq.Path(), pathPrefix)
		if !ok {
			if s.options.Debug {
				s.log.Debug("rweb: proxy path climbs above its prefix", "path", ctxReq.Path())
			}
			ctx.SetStatus(consts.StatusBadRequest)
			return nil
		}

		proxyURL := urlWithoutPath + path.Join("/", strippedPrefix, tURL.Path, pathWoPrefix)

		if qry := ctxReq.Query(); qry != "" {
			proxyURL = proxyURL + "?" + qry
		}

		if s.options.Verbose {
			s.log.Info("rweb: proxy", "path", ctxReq.Path(), "target", proxyURL)
		}

		var req *http.Request

		// Tie the upstream call to the client's request context, so a client
		// that disconnects mid-proxy cancels the upstream request instead of
		// leaving it to run (and be read in full) for nobody.
		reqCtx := ctxReq.Context()

		// With a read timeout, the upstream request gets a context of its
		// own, a child of reqCtx, so the timer in proxyBodyReader can cancel
		// this one upstream call (and so fail a stalled body read) without
		// touching the client's request context. upCtx is reqCtx otherwise.
		// cancelUp is released by proxyBodyReader.Close once the body has
		// been streamed, or below when no body reader takes it over.
		upCtx, cancelUp := reqCtx, stdctx.CancelFunc(func() {})
		if readTimeout > 0 {
			upCtx, cancelUp = stdctx.WithCancel(reqCtx)
		}
		bodyOwnsCancel := false
		defer func() {
			if !bodyOwnsCancel {
				cancelUp()
			}
		}()

		// A WebSocket handshake is told apart here, ahead of the body: it
		// decides how the body is passed (below) as well as which headers
		// are put back (further down).
		wsUpgrade := ctx.IsWebSocketUpgrade()

		// The request body (N-057). Small bodies are buffered and sent as
		// before; large ones are streamed from the client's connection:
		//
		//	Content-Length ≤ 256 KB       buffered (Body), replayable
		//	chunked, ends within 256 KB   buffered, sent with a Content-Length
		//	Content-Length > 256 KB       streamed, same Content-Length
		//	chunked, longer               first 256 KB from memory, the rest
		//	                              streamed; sent chunked
		//	WebSocket handshake           buffered, whatever its size, so the
		//	                              tunnel starts at the right byte
		//
		// proxyBufferBodyMax (proxy.go) says why small bodies stay buffered.
		// A body that fails while being buffered ends the handler quietly:
		// the server answers such a request itself (settleBody).
		rq, _ := ctxReq.(*request) // nil only for a foreign ItfRequest, which is buffered as before
		wholeBody := true
		if rq != nil && wsUpgrade {
			// Body() below would return nil for a body that failed, and the
			// handshake would go upstream as if it had none.
			if rq.bufferBody() != nil {
				return nil
			}
		} else if rq != nil {
			if rq.lazy.kind == bodySized && rq.lazy.err == nil && rq.lazy.remain > proxyBufferBodyMax {
				wholeBody = false // known to be large: not a byte is buffered
			} else {
				whole, err := rq.bufferBodyUpTo(proxyBufferBodyMax)
				if err != nil {
					return nil
				}
				wholeBody = whole
			}
		}

		// The buffered bytes below go to the Transport as they are, from the
		// context's own request.body, and are not copied: the Transport
		// writes them on a goroutine of its own and may still be reading
		// them after the response has been relayed (an upstream that answers
		// before it has taken the whole upload). So request.body is marked
		// lent, and Clean lets its array go instead of filling it with the
		// next request's body. Three ways were weighed:
		//
		//	lend (this)     no copy; Body() still readable by middleware after
		//	                the proxy; the Transport sees a *bytes.Buffer or
		//	                *bytes.Reader, so writes head and body together.
		//	                Costs the next request on this context a fresh buffer.
		//	bytes.Clone     the same allocation, plus a copy, every time.
		//	reader that     no allocation, but the Transport only coalesces
		//	stops reading   head and body for the bytes/strings readers it
		//	at request end  knows (isKnownInMemoryReader): any other type has
		//	                its head flushed on its own, one more write and
		//	                packet per proxied request.
		//
		// An empty body is not lent: net/http sends http.NoBody in its place
		// and never touches the buffer, so a proxied GET keeps the pooled
		// buffer. rq is nil only for a foreign ItfRequest, whose body is not
		// pooled.
		lend := func(body []byte) {
			if rq != nil && len(body) > 0 {
				rq.bodyLent = true
			}
		}

		// upBody is the streaming body, nil when the body is buffered.
		var upBody *proxyRequestBody
		if wholeBody {
			if ctxReq.Body() != nil {
				buf := bytes.NewBuffer(ctxReq.Body())
				lend(ctxReq.Body())
				req, err = http.NewRequestWithContext(upCtx, ctx.Request().Method(), proxyURL, buf)
			} else {
				req, err = http.NewRequestWithContext(upCtx, ctx.Request().Method(), proxyURL, nil)
			}
			if err != nil {
				return err
			}
		} else {
			// What bufferBodyUpTo read (a chunked body's first 256 KB) goes
			// first, from memory; the rest comes off the connection through
			// proxyRequestBody, which the Transport reads on its own
			// goroutine. The length is passed on when the client gave one;
			// otherwise the Transport sends the body chunked.
			upBody = newProxyRequestBody(rq)
			var upstream io.Reader = upBody
			length := int64(-1)
			if rq.lazy.kind == bodySized {
				length = int64(len(rq.body)) + rq.lazy.remain
			}
			if len(rq.body) > 0 {
				// Lent like a buffered body (above). The lease does not
				// cover this part: detach stops reads of the connection,
				// not of this reader, which the MultiReader may still be
				// in when the request ends.
				upstream = io.MultiReader(bytes.NewReader(rq.body), upBody)
				lend(rq.body)
			}
			req, err = http.NewRequestWithContext(upCtx, ctx.Request().Method(), proxyURL, upstream)
			if err != nil {
				return err
			}
			req.ContentLength = length
			// From here until the lease ends (settleBody, or below on an
			// error), the body's reading state belongs to the Transport.
			rq.lazy.lease = upBody
		}

		// Take the original headers too. Add, not Set: a header the client
		// sent on several lines (Accept, Cookie, X-Forwarded-For from
		// earlier proxies) keeps every line, where Set kept only the last.
		// Host, Content-Length and Transfer-Encoding in req.Header are
		// ignored by net/http, which writes them from req.Host (the
		// target's) and the body.
		for _, hdr := range ctxReq.Headers() {
			req.Header.Add(hdr.Key, hdr.Value)
		}
		removeHopByHop(req.Header)
		// The client's 100-continue expectation. For a buffered body it
		// has been answered by this server (100 Continue went out when the
		// body was read) and the body is in memory: passing it on would only
		// hold the upload back for a round trip, or for the transport's
		// ExpectContinueTimeout (1 s) on an upstream that ignores it.
		//
		// For a streamed body that nobody has started reading, the client
		// is still waiting, and the expectation is passed on: the Transport
		// then reads the body (which is what sends the client its 100
		// Continue) only once the upstream has said 100 Continue itself, or
		// let that 1 s pass. An upstream that turns the request down on its
		// headers (401, 413) thus stops the upload at the client, which is
		// what the expectation is for.
		if upBody == nil || !rq.lazy.continueOwed {
			req.Header.Del(consts.HeaderExpect)
		}
		setForwardedHeaders(req.Header, ctx)

		// A WebSocket handshake keeps its upgrade (N-066). removeHopByHop
		// took Connection and Upgrade off like any hop-by-hop header, which
		// is right for this hop's own options; the upgrade itself is put
		// back, so the upstream sees a handshake. Go's Transport sends such
		// a request over HTTP/1.1 even to an HTTP/2-capable upstream, and on
		// a 101 hands back the upstream connection as resp.Body (an
		// io.ReadWriteCloser), which relayProxiedUpgrade (proxy.go) ties to
		// the client's. Sec-WebSocket-Key, -Version, -Protocol and
		// -Extensions pass as they are: the handshake, subprotocol and
		// compression are agreed between the client and the upstream, and
		// this hop only copies bytes.
		if wsUpgrade {
			req.Header.Set(consts.HeaderConnection, consts.HeaderUpgrade)
			req.Header.Set(consts.HeaderUpgrade, "websocket")
		}

		resp, err := client.Do(req)
		if upBody != nil {
			// The handler is answering from here on: no 100 Continue and
			// no disconnect watch may start from the upload any more.
			upBody.responded()
		}
		if err != nil {
			if upBody != nil {
				// The upstream call is over, but the Transport may still
				// be inside a read of the client's body; take the body
				// back before looking at it. If reading it is what failed
				// (malformed chunk, over the cap, timed out, client gone),
				// that is the client's request failing, not the upstream:
				// no 502 and no error log, the server answers it as it
				// does for any unreadable body (settleBody).
				rq.endBodyLease()
				if rq.bodyFailed() {
					return nil
				}
			}
			if reqCtx.Err() != nil {
				return clientGone(ctx)
			}
			// The upstream failed, not this server, so the status says so:
			// 504 when it did not answer in time (ResponseHeaderTimeout,
			// or a dial that timed out), 502 for anything else (refused,
			// reset, a malformed response). The error still goes to the
			// error handler, which logs it and, by default, keeps a status
			// already set to something other than 200. RFC 9110 §15.6.3
			// and §15.6.5; nginx and httputil.ReverseProxy answer the
			// same way.
			if isTimeout(err) {
				ctx.SetStatus(consts.StatusGatewayTimeout)
			} else {
				ctx.SetStatus(consts.StatusBadGateway)
			}
			return err
		}

		// The upstream agreed to the upgrade: from here the request is a
		// tunnel, not a response. Any other answer to a handshake (a 403
		// from the upstream's origin check, a 400, a redirect) goes to the
		// client below like any response.
		if resp.StatusCode == http.StatusSwitchingProtocols {
			// A handshake's body is buffered, so there is no lease here
			// unless the upstream switched protocols unasked, which
			// relayProxiedUpgrade answers with 502.
			if upBody != nil {
				rq.endBodyLease()
			}
			return s.relayProxiedUpgrade(ctx, resp, wsUpgrade)
		}

		ctx.Response().SetStatus(resp.StatusCode)

		removeHopByHop(resp.Header)
		for hdr, vals := range resp.Header {
			// Content-Length is written by writeResponse from the stream's
			// size below, which is the upstream's Content-Length (also for
			// a HEAD, where net/http reports it without a body). Sending
			// the upstream's header as well would state it twice.
			if strings.EqualFold(consts.HeaderContentLength, hdr) {
				continue
			}
			// An absolute Location or Content-Location on the target's own
			// host is mapped to the address the client reaches it at
			// through this route, as nginx's "proxy_redirect default" does;
			// anything else passes through as sent (see proxyRedirect for
			// what is left alone, relative references included, and why).
			// resp.Header keys are canonical, so == is exact here.
			rewrite := hdr == consts.HeaderLocation || hdr == consts.HeaderContentLocation
			// One header line per value — joining with commas corrupts
			// headers that legally repeat, most notably Set-Cookie.
			for _, val := range vals {
				if rewrite {
					val = redirect.rewrite(val)
				}
				ctx.Response().AddHeader(hdr, val)
			}
		}

		// Stream the body instead of reading it into memory first: the
		// response takes resp.Body, and writeResponse copies it to the
		// client after the handler returns, closing it when done (which
		// returns the upstream connection to the pool, or closes it if
		// the body was not read to the end).
		//
		//	resp.ContentLength >= 0  Content-Length, copied as it arrives;
		//	                         an upstream that ends short closes the
		//	                         client's connection (truncated, never
		//	                         a short body that looks whole)
		//	resp.ContentLength <  0  chunked to an HTTP/1.1 client, unframed
		//	                         (ended by close) to an HTTP/1.0 one
		//	HEAD, 204, 304           headers only; the body is closed unread
		//
		// The upstream request is tied to the request context, which stays
		// live until the response has been written (it is cancelled after
		// writeResponse, in handleRequest's deferred finishContext), so
		// the body read is not cut off when the handler returns. Shutdown
		// cancelling it does cut off a body still streaming, as it ends
		// every other request-bound operation.
		//
		// With ProxyReadTimeout, the body goes out through proxyBodyReader,
		// which times each read and cancels upCtx when one stalls; its Close
		// (writeBodyStream's, writeChunkedBody's or closeBodyStream's, which
		// every path through writeResponse ends in) releases upCtx.
		var body io.Reader = resp.Body
		if readTimeout > 0 {
			body = newProxyBodyReader(resp.Body, readTimeout, cancelUp)
			bodyOwnsCancel = true
		}
		return Stream(ctx, body, resp.ContentLength)
	}

	var routeHdlr Handler = hdlr
	if wrap != nil {
		routeHdlr = wrap(routeHdlr)
	}

	s.setMethodProxyHandler(path.Join("/", pathPrefix, "*path"), routeHdlr)
	// The wildcard route does not handle the root of the prefix, so have to handle that separately
	s.setMethodProxyHandler(path.Join("/", pathPrefix), routeHdlr)
	return nil
}

// clientGone ends a proxy request whose client disconnected while the
// upstream call was in flight. The upstream error is then just the
// cancellation we caused (context.Canceled, wrapped in a *url.Error), so it
// is not handed to the error handler: the default one would log an [ERR] line
// for every abandoned request and write a 500 page to a dead connection.
// httputil.ReverseProxy likewise stays quiet on a cancelled client. 502 is
// recorded for middleware and logging; nobody is left to receive it.
//
// Callers check the request context rather than errors.Is(err,
// context.Canceled). The context ends when the client leaves, when the
// server shuts down, or when the request is answered, and the last cannot
// happen while the handler runs. So a done context means the client left or
// the server is going away, and in neither case is the error worth a log
// line. A genuine upstream failure with the client still connected keeps its
// error and goes to the error handler.
func clientGone(ctx Context) error {
	ctx.SetStatus(consts.StatusBadGateway)
	return nil
}

func (s *Server) setMethodProxyHandler(proxyPath string, hdlr func(ctx Context) (err error)) {
	if s.options.Verbose {
		s.log.Info("rweb: proxy route", "path", proxyPath)
	}

	s.Get(proxyPath, hdlr)
	s.Post(proxyPath, hdlr)
	s.Put(proxyPath, hdlr)
	s.Patch(proxyPath, hdlr)
	s.Delete(proxyPath, hdlr)
	s.Head(proxyPath, hdlr)
	s.Options(proxyPath, hdlr)
	s.Connect(proxyPath, hdlr)
	s.Trace(proxyPath, hdlr)
}

// StaticFiles maps a route to serve static files from a specified directory after optionally stripping route tokens.
// If tokens are stripped, the leftmost tokens are removed from the request path before building the file path.
//
// targetDir is always taken relative to the process's working directory, and a
// leading "/" does not change that: "/assets/images" and "assets/images" both
// mean ./assets/images, and "/" means the working directory itself. To serve a
// directory by its absolute filesystem path, use StaticFilesAbs.
//
// The working directory is read once, when the route is registered: an
// os.Chdir after that does not move the served directory (before v0.3.0 the
// root was resolved against the working directory of each request). The
// files themselves are still looked up per request, so files added, replaced
// or removed in the directory are seen at once, as is a directory swapped in
// by rename or a "current" symlink moved to a new release.
// Examples:
//  1. s.StaticFiles("static/images/", "/assets/images", 2)
//  2. s.StaticFiles("/css/", "assets/css", 1)
//  3. s.StaticFiles("/.well-known/", "/", 0)
func (s *Server) StaticFiles(reqDir string, targetDir string, nbrOfTokensToStrip int) {
	s.staticFiles(reqDir, targetDir, nbrOfTokensToStrip, false, StaticOptions{}, nil)
}

// StaticFilesWithOptions is StaticFiles with StaticOptions: a Cache-Control
// header, an index file for directories, and a fallback file for a
// single-page app. The zero StaticOptions is StaticFiles exactly.
//
//	s.StaticFilesWithOptions("/", "dist", 0, rweb.StaticOptions{
//		Index:        "index.html",
//		SPAFallback:  "index.html",
//		CacheControl: "no-cache",
//	})
//	s.StaticFilesWithOptions("/assets/", "dist/assets", 1, rweb.StaticOptions{
//		CacheControl: "public, max-age=31536000, immutable",
//	})
func (s *Server) StaticFilesWithOptions(reqDir string, targetDir string, nbrOfTokensToStrip int, opts StaticOptions) {
	s.staticFiles(reqDir, targetDir, nbrOfTokensToStrip, false, opts, nil)
}

// StaticFilesAbs is StaticFiles for a directory named by its absolute
// filesystem path — one that is not under the working directory, or whose
// location should not depend on where the process was started: a per-user
// data or cache directory, say.
//
// It is a separate method rather than a smarter StaticFiles because
// StaticFiles already gives a leading "/" a meaning (see its doc). Treating
// such a path as absolute there would silently re-point existing routes —
// StaticFiles("/.well-known/", "/", 0) would start serving the filesystem
// root. Here the intent is explicit, and a targetDir that is not absolute is
// refused at registration instead of being guessed at.
//
// Token stripping and the traversal protections are exactly as in StaticFiles.
// Example:
//
//	s.StaticFilesAbs("/editor/", "/Users/me/.cache/app/editor", 1)
//	// GET /editor/vs/loader.js -> /Users/me/.cache/app/editor/vs/loader.js
func (s *Server) StaticFilesAbs(reqDir string, targetDir string, nbrOfTokensToStrip int) {
	s.staticFilesAbs(reqDir, targetDir, nbrOfTokensToStrip, StaticOptions{}, nil)
}

// StaticFilesAbsWithOptions is StaticFilesAbs with StaticOptions (see
// StaticFilesWithOptions).
func (s *Server) StaticFilesAbsWithOptions(reqDir string, targetDir string, nbrOfTokensToStrip int, opts StaticOptions) {
	s.staticFilesAbs(reqDir, targetDir, nbrOfTokensToStrip, opts, nil)
}

// staticFilesAbs is StaticFilesAbs with the options and optional handler
// wrap of staticFiles, so Group.StaticFilesAbs shares the absolute-path
// check.
func (s *Server) staticFilesAbs(reqDir string, targetDir string, nbrOfTokensToStrip int, opts StaticOptions, wrap func(Handler) Handler) {
	if !filepath.IsAbs(targetDir) {
		s.log.Error("rweb: StaticFilesAbs target dir is not an absolute path; route not registered",
			"prefix", reqDir, "dir", targetDir)
		return
	}
	s.staticFiles(reqDir, targetDir, nbrOfTokensToStrip, true, opts, wrap)
}

// staticFiles is the shared implementation. absTarget selects how targetDir
// is turned into the root directory on disk; everything else — the route,
// token stripping, traversal rejection, containment check, conditional GET —
// is common, so the two public methods cannot drift apart on safety.
//
// wrap, when not nil, is applied to the file handler before it is registered.
// A Group passes its middleware chain (Group.wrap), which is what puts static
// files mounted on a group behind the group's middleware; the Server's own
// methods pass nil.
//
// opts carries StaticOptions; its zero value is plain StaticFiles.
func (s *Server) staticFiles(reqDir string, targetDir string, nbrOfTokensToStrip int, absTarget bool, opts StaticOptions, wrap func(Handler) Handler) {
	// "/" is allowed, mounting the directory at the site root: the route is
	// then the catch-all "/*path". It used to be refused along with ""
	// (the check was len < 2), which left a site or single-page app served
	// from the root no way in. A root mount answers every GET no other
	// route takes, so its 404s are its own: the not-found hook does not see
	// them, and a POST to an unknown path gets 405 (Allow: GET, HEAD).
	if reqDir == "" {
		s.log.Error("rweb: StaticFiles URL prefix is empty; route not registered", "dir", targetDir)
		return
	}

	// Index must name a file in the requested directory, nothing more: a
	// separator or ".." would let it reach elsewhere under (or, joined
	// before the containment check, outside) the root.
	if opts.Index != "" && (strings.ContainsAny(opts.Index, `/\`) || opts.Index == "." || opts.Index == "..") {
		s.log.Error("rweb: StaticFiles index is not a plain file name; route not registered",
			"prefix", reqDir, "index", opts.Index)
		return
	}
	// SPAFallback may name a file in a subdirectory, but must stay under the
	// served directory: filepath.IsLocal refuses "", absolute paths, ".."
	// and (on Windows) reserved names.
	if opts.SPAFallback != "" && !filepath.IsLocal(filepath.FromSlash(opts.SPAFallback)) {
		s.log.Error("rweb: StaticFiles SPA fallback is not a path under the served directory; route not registered",
			"prefix", reqDir, "spaFallback", opts.SPAFallback)
		return
	}

	// Build wildcard route (URL path — always forward slashes, hence path.Join
	// rather than filepath.Join, which would use backslashes on Windows)
	route := path.Join("/", reqDir, "*path")
	// The prefix alone ("/pub", or "/" for a root mount), registered too
	// when there is an index or a fallback to serve there (see the end).
	prefixRoute := path.Join("/", reqDir)
	if s.options.Debug {
		s.log.Debug("rweb: static route", "route", route)
	}

	// Remove any leading "/" so we can properly split below
	if reqDir[0] == '/' {
		reqDir = reqDir[1:]
	}

	// Everything that depends only on the arguments is worked out here, once,
	// rather than in the handler: the route tokens kept after stripping and
	// the absolute root directory. The handler used to split reqDir and, for a
	// relative root, call filepath.Abs twice on every request, and each Abs
	// calls os.Getwd (two stats, or a getcwd, per call).
	//
	//	registration (once)                     request (each)
	//	─────────────────────────────────────   ──────────────────────────────────
	//	reqDir "/pub/img/", strip 1             wildcard "a/b.png"
	//	  → ["pub","img",""] → ["img",""]         → decoded, ".." and NUL refused
	//	  → tail "img/"                         candAbs = baseAbs/decoded
	//	targetDir "assets" (relative)             = <cwd>/assets/img/a/b.png
	//	  → rootAbs = <cwd>/assets              Rel(rootAbs, candAbs) inside?
	//	baseAbs = rootAbs/tail                  open: os.Open, or (contain
	//	        = <cwd>/assets/img                symlinks) os.Root on rootAbs
	//
	// Consequence for a relative root (StaticFiles): the working directory is
	// read when the route is registered, so an os.Chdir after that no longer
	// moves the served directory. Anchoring a route to wherever the process
	// happens to stand at request time was never a useful property, and a
	// Chdir in some unrelated part of the program silently re-pointing (or
	// breaking) every static route is worse. Documented on StaticFiles.
	//
	// Only paths are cached. With StaticContainSymlinks the os.Root is still
	// opened per request (openContained), so a deploy that swaps the served
	// directory by rename, or moves a "current" release link, is seen at once;
	// a Root held from registration would pin the directory it first opened.
	var rhTokens []string
	if s.options.Debug {
		s.log.Debug("rweb: static prefix", "prefix", reqDir)
	}

	tokens := strings.Split(reqDir, "/")
	if s.options.Debug {
		s.log.Debug("rweb: static prefix tokens", "tokens", fmt.Sprintf("%q", tokens))
	}

	// Remove unwanted tokens from the request path.
	// Strip off the left -- keep the right side tokens here.
	// It is okay if we strip all.
	if len(tokens) >= nbrOfTokensToStrip {
		rhTokens = tokens[nbrOfTokensToStrip:]
	}
	if s.options.Debug {
		s.log.Debug("rweb: static prefix tokens kept", "tokens", fmt.Sprintf("%q", rhTokens))
	}
	// tail is the part of the route prefix that survives stripping, as a
	// path under the root ("" when everything was stripped).
	tail := strings.Join(rhTokens, "/")

	// The root directory, absolute and clean. The two modes differ only in
	// where it is anchored. Relative (StaticFiles): "." is prefixed, so
	// whatever targetDir looks like (a leading "/", "..") it lands under the
	// working directory. Absolute (StaticFilesAbs): targetDir is the root as
	// given (staticFilesAbs has checked that it is absolute).
	var rootAbs string
	if absTarget {
		rootAbs = filepath.Clean(targetDir)
	} else {
		var err error
		rootAbs, err = filepath.Abs("." + filepath.Join("/", targetDir))
		if err != nil {
			// Only os.Getwd can fail here (the working directory was removed,
			// say). Requests would have 404'd on the same failure before
			// (the handler resolved the root per request), so the route is
			// not registered, as for StaticFilesAbs with a relative dir.
			s.log.Error("rweb: StaticFiles cannot resolve target dir; route not registered",
				"prefix", reqDir, "dir", targetDir, "error", err)
			return
		}
	}
	// baseAbs is the root plus the surviving route tokens: every file the
	// route serves is decoded-wildcard-path under it.
	baseAbs := filepath.Join(rootAbs, tail)
	if s.options.Debug {
		s.log.Debug("rweb: static root", "root", rootAbs, "base", baseAbs)
	}

	// The SPA fallback file, worked out once like the root: absolute, and
	// relative to rootAbs for openContained. IsLocal (checked above) keeps
	// it under baseAbs, and so under rootAbs.
	var fallbackAbs, fallbackRel string
	if opts.SPAFallback != "" {
		fallbackAbs = filepath.Join(baseAbs, filepath.FromSlash(opts.SPAFallback))
		fallbackRel, _ = filepath.Rel(rootAbs, fallbackAbs)
	}

	// openFile opens the file at abs (rel is the same path relative to
	// rootAbs) as this route opens every file, and Stats the open file.
	// Open first and Stat the open file, rather than Stat the path and
	// open it afterwards: the size, mod time and directory check then
	// describe the very file whose bytes are sent, not whatever the path
	// pointed at a moment earlier.
	//
	// With StaticContainSymlinks the file is opened through an os.Root on
	// the served directory, so the containment check and the open are one
	// operation and a link swapped in between them has nothing to slip
	// past. See openContained for how links that stay inside the root are
	// served.
	openFile := func(abs, rel string) (*os.File, os.FileInfo, error) {
		var f *os.File
		var err error
		if s.options.StaticContainSymlinks {
			f, err = openContained(rootAbs, rel)
		} else {
			f, err = os.Open(abs)
		}
		if err != nil {
			return nil, nil, err
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, nil, err
		}
		return f, info, nil
	}

	// We use the wildcard parameter in the route here
	var fileHandler Handler = func(ctx Context) error {
		// Build the actual filepath now. The param is already percent-decoded
		// (decodeParam); it must not be decoded again here, or
		// "%2520" would name the file "a b" rather than "a%20b", and
		// "%252e%252e" would become "..".
		decoded := ctx.Request().Param("path")

		// decodeParam keeps a value that does not decode raw. This handler
		// has always refused such a path (404), and a raw "%zz" must not be
		// served as a file literally named that, so check the request path,
		// which is undecoded. Only paths holding a "%" pay for the check.
		// The whole path rather than just the wildcard part: the rest is the
		// route's literal prefix, so the two fail alike.
		if rawPath := ctx.Request().Path(); strings.IndexByte(rawPath, '%') >= 0 {
			if _, err := url.PathUnescape(rawPath); err != nil {
				ctx.SetStatus(consts.StatusNotFound)
				return nil
			}
		}

		// Defensive: reject any traversal-bearing input before touching the
		// filesystem. The checks run on the decoded value, so "%2e%2e" is
		// caught as "..". `filepath.Join` *normalizes* `..` segments rather
		// than rejecting them, so a request like /static/../../etc/passwd
		// would otherwise resolve outside `targetDir`. We refuse such requests
		// with 404 (rather than 403) so we don't leak whether off-root targets exist.
		if strings.ContainsRune(decoded, 0) ||
			slices.Contains(strings.Split(decoded, "/"), "..") {
			ctx.SetStatus(consts.StatusNotFound)
			return nil
		}

		// The candidate is joined onto the absolute base in both modes. The
		// relative mode used to build "/"+targetDir+tail+decoded and make
		// that absolute per request; with ".." and NUL already refused
		// above, both forms name the same file, and joining onto baseAbs
		// keeps a Windows root such as C:\data intact (a leading "/" would
		// mangle it), as the absolute mode always did.
		candAbs := filepath.Join(baseAbs, decoded)
		if s.options.Debug {
			s.log.Debug("rweb: static file", "path", candAbs)
		}

		// Belt-and-suspenders containment check: even with `..` rejected above,
		// require the candidate to be inside the root via `filepath.Rel`.
		// This catches any unforeseen normalization quirks (e.g. odd separators
		// on different OSes) without re-implementing them ourselves. It is
		// against rootAbs, not baseAbs, so the route tokens kept in the path
		// are part of what is checked.
		rel, relErr := filepath.Rel(rootAbs, candAbs)
		if relErr != nil || rel == ".." ||
			strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			ctx.SetStatus(consts.StatusNotFound)
			return nil
		}

		// The check above is lexical: it proves the *name* is under the root,
		// not the file the name resolves to. With StaticContainSymlinks,
		// openFile opens through an os.Root, which closes that gap.
		//
		// What is served, in order:
		//
		//	the named file ── a directory ──► its Index file (when set)
		//	      │                                 │
		//	      └── missing (or dir, no index) ◄──┘ missing
		//	                 │
		//	                 ▼
		//	      SPAFallback (when set) ── missing ──► 404
		//
		// servedName is the name the file is served as: it picks the
		// Content-Type and the offered download name. It is the requested
		// name, not the name a symlink resolves to.
		f, info, openErr := openFile(candAbs, rel)
		servedName := filepath.Base(candAbs)
		if openErr == nil && info.IsDir() {
			_ = f.Close()
			f, info, openErr = nil, nil, errIsDir
			if opts.Index != "" {
				f, info, openErr = openFile(filepath.Join(candAbs, opts.Index), filepath.Join(rel, opts.Index))
				servedName = opts.Index
				if openErr == nil && info.IsDir() {
					_ = f.Close()
					f, info, openErr = nil, nil, errIsDir
				}
			}
		}
		if openErr != nil {
			// A link leading out of the root is a refusal, like ".." above,
			// so it is a 404 whatever the options; every other failure is a
			// miss, which the SPA fallback answers when there is one.
			if fallbackAbs == "" || errors.Is(openErr, errStaticEscape) {
				ctx.SetStatus(consts.StatusNotFound)
				return nil
			}
			f, info, openErr = openFile(fallbackAbs, fallbackRel)
			if openErr != nil || info.IsDir() {
				if openErr == nil {
					_ = f.Close()
				}
				ctx.SetStatus(consts.StatusNotFound)
				return nil
			}
			servedName = filepath.Base(fallbackAbs)
		}

		// Validators (ETag, Last-Modified), conditional requests (304,
		// 412), byte ranges (206, 416), the file headers, and the stream:
		// the response takes ownership of f and writeResponse copies it to
		// the conn (see response.bodyStream).
		return serveFile(ctx, f, info, servedName, opts.CacheControl)
	}

	if wrap != nil {
		fileHandler = wrap(fileHandler)
	}
	s.Get(route, fileHandler)

	// The wildcard needs at least one character after the prefix, and the
	// request parser drops a trailing slash, so neither "/docs/" nor
	// "/docs" reaches the route above. With an index or a fallback there
	// is something to serve there, so the prefix itself is registered too
	// (the router answers it with or without the slash). Its wildcard
	// param is empty, which names the top directory.
	if opts.Index != "" || opts.SPAFallback != "" {
		s.Get(prefixRoute, fileHandler)
	}
}

// Request performs a synthetic request and returns the response.
// This function keeps the response in memory so it's slightly slower than a real request.
// However it is very useful inside tests where you don't want to spin up a real web server.
func (s *Server) Request(method string, url string, headers []Header, body io.Reader) Response {
	ctx := s.newContext()
	ctx.synthetic = true
	ctx.request.headers = headers
	ctx.request.baseCtx = s.baseContext()

	// Seed the ContentType shortcut from the supplied headers. On a real
	// connection this happens while reading headers off the wire, and the
	// form-parsing paths (post args, multipart) all key off it.
	for _, h := range headers {
		if strings.EqualFold(h.Key, consts.HeaderContentType) {
			ctx.request.ContentType = s2b(h.Value)
			break
		}
	}

	if body != nil {
		b, err := io.ReadAll(body)
		if err != nil {
			s.log.Error("rweb: reading synthetic request body", "error", err)
		}
		ctx.request.body = append(ctx.request.body, b...)
	}

	s.handleRequest(ctx, method, url, io.Discard)

	// The full per-request Clean cannot run here: it would zero the
	// Response handed back below. But the request half is never seen again,
	// so release what it holds outside memory: a multipart form the handler
	// parsed may have spilled parts past MultipartMaxMemory to temp files,
	// which would otherwise be left on disk.
	ctx.request.CleanupMultipartForm()

	return ctx.Response()
}

// Timeouts of the plain-HTTP redirector RunWithHttpsRedirect runs beside the
// HTTPS server. Each exchange is a request head in and a short 301 out, so
// they can be tight; IdleTimeout lets a browser reuse the connection for the
// redirect of its next request without holding it for long.
const (
	redirectReadHeaderTimeout = 10 * time.Second
	redirectReadTimeout       = 15 * time.Second
	redirectWriteTimeout      = 15 * time.Second
	redirectIdleTimeout       = 60 * time.Second
	redirectMaxHeaderBytes    = 64 << 10
)

// RunWithHttpsRedirect runs the server over TLS (TLS.TLSAddr) and, beside it,
// a plain-HTTP server on Address that answers every request with a 301 to
// the same host, path and query over https (HTTPSRedirectHandler), on the TLS
// listener's port or TLS.RedirectPort. With TLS.ACMEWebroot set it first
// answers ACME HTTP-01 challenges from that directory (ACMEWebrootHandler).
// Signals are handled as by Run, and stop both sides: SIGINT or SIGTERM
// shuts both down (the redirector with net/http's Shutdown, under the same
// ShutdownTimeout) and returns. An error on either side, a listener that
// cannot be opened included, stops the other too and is returned; a process
// is never left serving redirects to a server that is gone.
//
// The redirector is net/http's server, with its own timeouts (above) rather
// than the ServerOptions limits, which are about rweb's own connections.
//
// Before v0.5.0 the redirect reused the request's Host as sent, port and
// all: a client that sent Host: example.org:80 was sent to
// https://example.org:80, and a TLS listener on any port but 443 could not
// be reached. A deployment that relied on that (HTTPS on :8443 inside a
// container, published as 443) now sets TLS.RedirectPort.
func (s *Server) RunWithHttpsRedirect() error {
	ln, err := s.listen()
	if err != nil {
		return err
	}
	rl, err := net.Listen(consts.ProtocolTCP, s.options.Address)
	if err != nil {
		_ = ln.Close()
		return err
	}
	redirector := &http.Server{
		Handler:           s.redirectorHandler(ln),
		ReadHeaderTimeout: redirectReadHeaderTimeout,
		ReadTimeout:       redirectReadTimeout,
		WriteTimeout:      redirectWriteTimeout,
		IdleTimeout:       redirectIdleTimeout,
		MaxHeaderBytes:    redirectMaxHeaderBytes,
	}
	return s.runUntilSignal(ln, redirector, rl)
}

// redirectorHandler builds RunWithHttpsRedirect's plain-HTTP handler: the
// HTTPS redirect, wrapped by the ACME webroot handler when one is set.
//
// The redirect's port is TLS.RedirectPort, or else the port tlsLn is
// actually bound to. Taking it from the listener, not from parsing TLSAddr,
// also covers ":0" (an ephemeral port, as tests use) and a TLSAddr given as
// a service name (":https").
func (s *Server) redirectorHandler(tlsLn net.Listener) http.Handler {
	port := s.options.TLS.RedirectPort
	if port == "" {
		if a, ok := tlsLn.Addr().(*net.TCPAddr); ok {
			port = strconv.Itoa(a.Port)
		} else if _, p, err := net.SplitHostPort(s.options.TLS.TLSAddr); err == nil {
			port = p // not a TCP listener (a test double): fall back to the config
		}
	}
	var h http.Handler = HTTPSRedirectHandler(port)
	if s.options.TLS.ACMEWebroot != "" {
		h = ACMEWebrootHandler(s.options.TLS.ACMEWebroot, h)
	}
	return h
}

// Run listens on Address (or, with TLS.UseTLS, on TLS.TLSAddr over TLS) and
// serves until the process receives SIGINT or SIGTERM. It then stops
// listening for those signals, so a second one gets the process's default
// handling again, and shuts the server down gracefully (see Shutdown),
// waiting up to ServerOptions.ShutdownTimeout for requests in progress.
//
// It returns nil after a signal or after Shutdown is called directly; the
// error that stopped serving if the listener failed; and, when requests were
// still running at the end of ShutdownTimeout and had their connections
// closed, an error wrapping context.DeadlineExceeded. A server can be run
// again after Run returns.
func (s *Server) Run() (err error) {
	listener, err := s.listen()
	if err != nil {
		return err
	}
	return s.runUntilSignal(listener, nil, nil)
}

// listen opens Run's listener: TLS on TLS.TLSAddr when TLS.UseTLS is set,
// plain TCP on Address otherwise.
func (s *Server) listen() (listener net.Listener, err error) {
	if s.options.TLS.UseTLS {
		tlsConfig := s.options.TLS.Config
		if tlsConfig == nil {
			// Static cert path: the key pair is loaded once and fixed for the
			// life of the process. Callers needing rotation supply TLS.Config.
			cert, err := tls.LoadX509KeyPair(s.options.TLS.CertFile, s.options.TLS.KeyFile)
			if err != nil {
				return nil, fmt.Errorf("failed to load TLS certificate: %v", err)
			}

			tlsConfig = &tls.Config{
				Certificates: []tls.Certificate{cert},
				MinVersion:   tls.VersionTLS12, // Require TLS 1.2 or higher
			}
		} else if tlsConfig.MinVersion == 0 {
			// Clone before touching it — the caller may share this config
			// (e.g. an autocert manager's) with other listeners.
			tlsConfig = tlsConfig.Clone()
			tlsConfig.MinVersion = tls.VersionTLS12
		}

		// Create TLS listener
		listener, err = tls.Listen(consts.ProtocolTCP, s.options.TLS.TLSAddr, tlsConfig)
		if err != nil {
			return nil, fmt.Errorf("failed to create TLS listener: %v", err)
		}
		return listener, nil
	}

	// Create regular TCP listener
	return net.Listen(consts.ProtocolTCP, s.options.Address)
}

// runUntilSignal is Run's body, shared with RunWithHttpsRedirect, which also
// passes its redirector and that server's listener (both nil for Run):
//
//	signal.Notify ─► serve l (and the redirector) ─► wait for the first of
//	                                                   SIGINT / SIGTERM,
//	                                                   either side returning
//	─► signal.Stop ─► Shutdown (and redirector.Shutdown) within ShutdownTimeout
//
// Signals are registered before serving starts, so by the time ReadyChan
// fires a SIGTERM is certain to reach this Run rather than the process's
// default handler. They are released (signal.Stop) as soon as one has
// arrived: Run used to leave its registration behind, which kept every later
// SIGTERM from ending a process that went on doing other work (a redirect
// server, say) after Run returned. Several Runs in one process each register
// their own channel; the signal package delivers to all of them, and one
// Run's Stop does not affect another's registration.
func (s *Server) runUntilSignal(l net.Listener, redirector *http.Server, rl net.Listener) error {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(stop)

	// Re-armed here, synchronously, rather than inside the serve goroutine:
	// see beginServing.
	s.beginServing()
	errc := make(chan error, 2)
	go func() { errc <- s.serve(l) }()
	if redirector != nil {
		go func() { errc <- redirector.Serve(rl) }()
	}

	var serveErr error
	select {
	case <-stop:
	case serveErr = <-errc:
	}
	signal.Stop(stop)

	ctx, cancel := s.shutdownContext()
	defer cancel()

	// The redirector is shut down beside the server, not after it, on the
	// same ctx (so the same ShutdownTimeout budget): its listener closes at
	// once instead of answering redirects, to a server on its way out, for
	// as long as the drain below takes (R-08).
	var redirectorDone sync.WaitGroup
	if redirector != nil {
		redirectorDone.Add(1)
		go func() {
			defer redirectorDone.Done()
			if err := redirector.Shutdown(ctx); err != nil {
				_ = redirector.Close() // past the timeout: drop what is left
			}
		}()
	}

	// A Shutdown called directly made serve return ErrServerClosed; that
	// Shutdown is in charge of draining, and Run just returns. Otherwise (a
	// signal, or a listener failing) Run shuts the server down itself.
	var shutErr error
	if !errors.Is(serveErr, ErrServerClosed) {
		shutErr = s.Shutdown(ctx)
	}
	redirectorDone.Wait()

	switch {
	case serveErr != nil && !errors.Is(serveErr, ErrServerClosed) && !errors.Is(serveErr, http.ErrServerClosed):
		return serveErr
	case shutErr != nil && s.shutdownTimeout() > 0:
		// With a negative ShutdownTimeout, closing everything at once is what
		// was asked for, not a failure, so its context error is not reported.
		return fmt.Errorf("rweb: shutdown: %w", shutErr)
	}
	return nil
}

// Routes returns every registered route, exact and :param / *wildcard
// alike, sorted by path and then by method in routableMethods order (GET,
// HEAD, POST, ...), so the result is stable from run to run although the
// hash router keeps its routes in maps. Group routes appear under their full
// path. HandlerRef is fmt's %v of the handler, which for a func is its
// address: enough to tell two handlers apart, not to name them.
//
// Built fresh on each call; it is meant for startup output, docs and tests,
// not the request path.
func (s *Server) Routes() []rtr.RouteList {
	routes := s.hashRouter.ListRoutes()
	routes = append(routes, s.radixRoutes...)

	methodRank := func(m string) int {
		if i := slices.Index(routableMethods[:], m); i >= 0 {
			return i
		}
		return len(routableMethods)
	}
	slices.SortFunc(routes, func(a, b rtr.RouteList) int {
		if c := strings.Compare(a.Path, b.Path); c != 0 {
			return c
		}
		return methodRank(a.Method) - methodRank(b.Method)
	})
	return routes
}

// ListRoutes prints all server routes (Routes) in tabular format.
// It writes to stdout rather than the server's Logger: printing the table
// is what the caller asked for, and a table split into log records would be
// unreadable. Use Routes for the data.
func (s *Server) ListRoutes() {
	fmt.Println("\n---- Routes ----")
	routesList := s.Routes()

	fmt.Println("Method\t\tPath\t\t\tHandler")
	fmt.Println("------\t\t----\t\t\t----------")

	for _, route := range routesList {
		fmt.Printf("%-8s\t%-20s\t%-30s\n", route.Method, route.Path, route.HandlerRef)
	}
	fmt.Println()
}

// Use adds handlers to your handlers chain.
func (s *Server) Use(handlers ...Handler) {
	last := s.handlers[len(s.handlers)-1]
	// Re-slice to exclude last and add append the incoming handlers
	s.handlers = append(s.handlers[:len(s.handlers)-1], handlers...)
	s.handlers = append(s.handlers, last) // add back the last
}

// Group creates a new route group with the given prefix and optional middleware.
// Groups allow organizing routes under a common URL prefix and applying middleware
// that only affects routes within the group.
// Example: api := s.Group("/api", authMiddleware) creates a group where all routes
// will be prefixed with "/api" and use the authMiddleware.
// Groups can be nested: v1 := api.Group("/v1") creates "/api/v1" prefix.
func (s *Server) Group(prefix string, handlers ...Handler) *Group {
	return &Group{
		prefix: prefix,
		server: s,
		// Clone rather than keep the variadic slice: a caller passing mws...
		// hands over its own array, and with spare capacity a later g.Use
		// would append into it, so two groups built from the same slice
		// would overwrite each other's middleware (see Group.Group).
		handlers: slices.Clone(handlers),
	}
}

// handleConnection handles an accepted connection: it registers it with the
// server (so Shutdown sees it) and serves it. Serve's accept loop registers
// connections itself, before starting their goroutine, and calls serveConn;
// this entry point is for connections accepted elsewhere.
func (s *Server) handleConnection(conn net.Conn) {
	tc := s.trackConn(conn)
	if tc == nil { // the server is shutting down
		_ = conn.Close()
		return
	}
	s.serveConn(tc)
}

// serveConn runs the request loop of a registered connection until it
// closes, then removes it from the registry.
func (s *Server) serveConn(tc *trackedConn) {
	conn := tc.conn
	var method, url string
	var ctx = s.contextPool.Get().(*context) // get a new context from the pool

	// Prepare to read from the accepted connection. bufio reads through
	// connReader rather than straight from conn so the disconnect watch
	// behind Request().Context() can read ahead without losing the byte it
	// reads (see conn_reader.go).
	ctx.request.cr.reset(conn)
	ctx.reader.Reset(&ctx.request.cr)
	ctx.conn = conn // store connection for WebSocket upgrades
	// The registry entry, for a WebSocket upgrade to record itself in. Not
	// reset by Clean, which runs between the requests of this connection.
	ctx.tracked = tc
	// The parent for this connection's request contexts; cancelled by
	// Shutdown. Taken once here (see Server.baseCtx).
	ctx.request.baseCtx = s.baseContext()

	// Leaves the registry last (defers run LIFO), after the conn is closed:
	// a Shutdown that sees the registry empty can rely on every connection
	// in it being closed, not just about to be.
	defer s.untrackConn(tc)

	defer conn.Close()

	defer func() {
		// Clean up the context and return it to the pool
		ctx.Clean()
		ctx.tracked = nil
		s.contextPool.Put(ctx)
	}()

	// Backstop: a panic anywhere in connection handling (request parsing,
	// response writing) must only cost this connection, never the process.
	// Handler panics are already recovered closer to the call site in
	// handleRequest; this catches everything else. Registered after the
	// cleanup defers above so they still run (LIFO) once we've recovered.
	defer func() {
		if r := recover(); r != nil {
			s.log.Error("rweb: recovered panic serving connection",
				"remote", conn.RemoteAddr().String(), "panic", r, "stack", string(debug.Stack()))
			_, _ = io.WriteString(conn, consts.HTTPInternalError)
		}
	}()

	// Request heads are read line by line within the MaxHeaderBytes budget
	// (lineReader), and every read phase runs under its own deadline (rd).
	// The life of those deadlines across requests is drawn in conn_limits.go.
	lim := &s.limits
	// The line reader lives in the request, not here: a chunked body is
	// now read from inside the handler (request_body.go), and its size and
	// trailer lines go through the same reader and scratch buffer. Reset
	// for this connection, and dropped with it below so a pooled context
	// does not hold a scratch buffer grown by a long header line.
	ctx.request.lr = lineReader{r: ctx.reader}
	lr := &ctx.request.lr
	defer func() { ctx.request.lr = lineReader{} }()
	rd := readDeadline{conn: conn}
	firstRequest := true

	// refuse answers a request that is refused before any handler runs
	// (malformed or ambiguous head, unknown method, unmet expectation, body
	// over the cap, head over budget or too slow) with one of the canned
	// responses in consts, then closes gently: the client may still be
	// sending, and lingerClose (conn_limits.go) keeps that from turning the
	// close into a reset that hides the response. The caller returns after
	// it, and the deferred Close finishes the job.
	refuse := func(resp string) {
		_, _ = io.WriteString(conn, resp)
		lingerClose(conn)
	}

	// headFailed answers a request whose head (or body) could not be read;
	// the caller then returns, closing the connection. Only a deadline or the
	// budget gets an answer; any other error (EOF, a reset) means the client
	// is gone.
	headFailed := func(err error) {
		switch {
		case errors.Is(err, errHeaderTooLarge):
			refuse(consts.HTTPHeaderTooLarge)
		case isTimeout(err):
			refuse(consts.HTTPRequestTimeout)
		case s.options.Debug && !errors.Is(err, io.EOF):
			s.log.Debug("rweb: reading request", "remote", conn.RemoteAddr().String(), "error", err)
		}
	}

	for {
		// Wait for the next request. A new connection waits under
		// ReadHeaderTimeout: its TLS handshake (run inside this first read)
		// and its first request are one step for a client, and a client that
		// connects and sends nothing is the slowloris case. A keep-alive
		// connection waits under IdleTimeout. Peek leaves the byte in the
		// buffer for the request line below; it costs nothing when a
		// pipelined request is already buffered.
		wait := lim.idle
		if firstRequest && lim.readHeader > 0 {
			wait = lim.readHeader
		}
		firstRequest = false
		rd.set(wait)
		// Idle from here until a request's first byte: the state in which
		// Shutdown closes a connection at once (see shutdown.go). The deadline
		// above is armed before the state is published, so a past deadline
		// Shutdown sets after seeing it idle is never overwritten. A server
		// already shutting down closes the connection rather than wait.
		if !s.connIdle(tc) {
			return
		}
		if _, err := ctx.reader.Peek(1); err != nil {
			// Nothing of a request has arrived, so there is nothing to answer:
			// the client closed, went idle too long, never finished its
			// handshake, or Shutdown woke the read with a past deadline.
			if s.options.Debug && !errors.Is(err, io.EOF) && !isTimeout(err) {
				s.log.Debug("rweb: reading connection", "remote", conn.RemoteAddr().String(), "error", err)
			}
			return
		}
		// A request has arrived, unless Shutdown claimed the connection while
		// it was idle; then it is closed unanswered, as an idle connection
		// closed a moment earlier would have been (a client retries an
		// idempotent request that met a closed keep-alive connection).
		if !tc.state.CompareAndSwap(connIdle, connActive) {
			return
		}

		// A request has started: the head must arrive within
		// ReadHeaderTimeout of its first byte, in at most MaxHeaderBytes.
		rd.set(lim.readHeader)
		lr.reset(lim.maxHeaderBytes)

		// Read the request line
		message, err := lr.readLine()
		if err != nil {
			headFailed(err)
			return
		}

		space := strings.IndexByte(message, consts.RuneSingleSpace)

		if space <= 0 {
			refuse(consts.HTTPBadRequest)
			return
		}

		// Work on the line without its ending. readLine stops at the first
		// LF, so the ending is "\r\n" or, which RFC 9112 §2.2 lets a
		// recipient accept, a bare "\n". Both fields below are cut from this
		// trimmed line, so neither depends on which ending arrived: the
		// target used to be cut by assuming a two-byte CRLF whenever there
		// was no version field, which dropped the target's last byte after a
		// bare LF ("GET /xy\n" → "/x") and sliced past its start for an
		// empty one ("GET \n" → [4:3], a panic) (N-063). TrimRight, as the
		// version field always had, also takes stray CRs before the LF.
		line := strings.TrimRight(message, "\r\n")

		// One or two single spaces and no control bytes, or 400: a line the
		// split below would have to guess at ("GET /a b HTTP/1.1", two
		// spaces after the method, a tab for a space) is refused rather than
		// autocorrected (N-072; see isValidRequestLine). Checked before the
		// method, so a malformed line is a 400 even when the piece before
		// its first space ("GET\t/x") is no method: 501 is for a well-formed
		// request naming a method rweb does not serve.
		if !isValidRequestLine(line) {
			refuse(consts.HTTPBadRequest)
			return
		}

		method = message[:space]

		// A method the routers keep no table for can never be served, so it
		// is answered here, before any handler runs. 501 rather than 405:
		// 405 means "this resource, not this method", 501 "this server, for
		// no resource" (RFC 9110 §15.6.2). Extension methods (PROPFIND,
		// PURGE, ...) are well-formed HTTP and land here too.
		if !isValidRequestMethod(method) {
			refuse(consts.HTTPNotImplemented)
			return
		}

		lastSpace := strings.LastIndexByte(line, consts.RuneSingleSpace)

		// The protocol version is the request line's last field. A line with
		// none ("GET /", HTTP/0.9 style) has always been served as HTTP/1.1
		// and still is. Only an exact "HTTP/1.0" changes anything: 1.0
		// clients get no 100 Continue (below) and different keep-alive rules.
		// Anything else is treated as 1.1, as before, rather than refused.
		//
		//   "GET /xy HTTP/1.1"     space=3, lastSpace=7 → url "/xy", proto "HTTP/1.1"
		//   "GET /xy"              space=3, lastSpace=3 → url "/xy", no proto
		//   "GET  HTTP/1.1"                              → url "", refused below
		//   "GET " (empty last field)                    → refused above
		var proto string
		if lastSpace == space {
			url = line[space+1:]
		} else {
			url = line[space+1 : lastSpace]
			proto = line[lastSpace+1:]
		}
		isHTTP10 := proto == consts.HTTP10

		// No target at all is not a request for "/": nothing names the
		// resource, and routing it would mean picking one for the client.
		if url == "" {
			refuse(consts.HTTPBadRequest)
			return
		}

		var contentLen int64
		var isChunked bool
		var sawHost bool // a second Host header is a protocol error, see below

		// Framing headers, judged once the head is complete (see
		// request_framing.go for the rules and why they are strict).
		var sawContentLength bool
		var transferEncoding string
		var sawTransferEncoding bool

		// Expect (RFC 9110 §10.1.1): 100-continue is the only expectation
		// defined, and the only one rweb can meet.
		var expectContinue, expectUnmet bool

		// Connection options, gathered over every Connection line.
		var askedClose, askedKeepAlive bool

		// Read headers until we meet an empty line
		for {
			message, err = lr.readLine() // read a line, charged to the head's budget
			if err != nil {
				headFailed(err)
				return
			}

			if isBlankLine(message) { // the empty line ("\r\n" or "\n") ends the head
				break
			}

			// A line starting with whitespace continues the previous one
			// (obsolete line folding, RFC 9112 §5.2). A server may unfold it
			// or refuse the message; a proxy that unfolds and one that does
			// not would see different headers, so it is refused.
			if message[0] == ' ' || message[0] == '\t' {
				refuse(consts.HTTPBadRequest)
				return
			}

			// A line with no colon, or whose name is not a token, is not a
			// header field. Skipping such lines, as rweb once did, means
			// reading the head differently from any parser that does not, and
			// "Content-Length : 5" in particular is a known way to show a
			// proxy and a server two different lengths (RFC 9112 §5.1: a
			// server MUST answer whitespace before the colon with 400).
			colon := strings.IndexByte(message, consts.RuneColon)
			if colon < 0 || !isValidHeaderKey(message[:colon]) {
				refuse(consts.HTTPBadRequest)
				return
			}

			key := message[:colon]
			// Everything after the colon is the value. Never assume a space
			// follows the colon — "Host:example.com" is legal per RFC 7230,
			// and "X-Empty:" has no value at all (slicing colon+2 here used
			// to panic on that). The line ending ("\r\n", or a bare "\n")
			// comes off first; what remains may hold no control byte but HTAB
			// (N-060, see isValidHeaderValue), and is then trimmed of the
			// optional whitespace around it (OWS = SP / HTAB, RFC 9110 §5.6.3).
			// The trim used to be TrimSpace over the whole rest of the line,
			// which also took VT, FF and stray CRs at either end without a
			// word; those are refused now, and the trim covers exactly OWS.
			raw := strings.TrimSuffix(message[colon+1:], "\n")
			raw = strings.TrimSuffix(raw, "\r")
			if !isValidHeaderValue(raw) {
				refuse(consts.HTTPBadRequest)
				return
			}
			value := strings.Trim(raw, " \t")

			ctx.request.headers = append(ctx.request.headers, Header{
				Key:   key,
				Value: value,
			})

			// Check for Content-Length and Transfer-Encoding headers
			if strings.EqualFold(key, consts.HeaderContentLength) {
				// Digits only, and a repeat must agree with the first: with
				// two different lengths, which one a hop believes decides
				// where it thinks the next request starts.
				n, ok := parseContentLength(value)
				if !ok || (sawContentLength && n != contentLen) {
					refuse(consts.HTTPBadRequest)
					return
				}
				contentLen, sawContentLength = n, true
			} else if strings.EqualFold(key, consts.HeaderContentType) {
				ctx.request.ContentType = s2b(value)
			} else if strings.EqualFold(key, consts.HeaderHost) {
				// RFC 9112 §3.2: a request with more than one Host header, or
				// with an invalid Host value, MUST be answered 400. It matters
				// beyond tidiness: Header() returns the first match, while a
				// proxy in front may have routed or authorized on the last, so
				// two Host lines let a client show each hop a different host.
				// A malformed value is refused for the sake of whatever echoes
				// Host() into a redirect, a link or a log line.
				//
				// A *missing* Host is tolerated on purpose (Host() falls back
				// to "localhost"), although the RFC wants 400 for that too on
				// HTTP/1.1 (decided in next-list N-015):
				//   - nothing to smuggle: with no Host line there is no second
				//     line for a hop to read differently;
				//   - the fallback grants nothing: a client able to omit Host
				//     could just as well send "Host: localhost", and the
				//     DNS-rebinding case needs a browser, which always sends one;
				//   - HTTP/1.0 may omit Host legitimately, so the fallback
				//     would stay for 1.0 anyway (the version is parsed now,
				//     for Expect and keep-alive, but that changes nothing
				//     here);
				//   - hand-rolled clients and raw-socket tests omit it.
				if sawHost || !isValidHostHeader(value) {
					refuse(consts.HTTPBadRequest)
					return
				}
				sawHost = true
			} else if strings.EqualFold(key, consts.HeaderTransferEncoding) {
				// A second line would extend the coding list ("chunked" twice
				// is chunked applied twice, which no sender may do); there is
				// no reading of it worth the ambiguity.
				if sawTransferEncoding {
					refuse(consts.HTTPBadRequest)
					return
				}
				transferEncoding, sawTransferEncoding = value, true
			} else if strings.EqualFold(key, consts.HeaderExpect) {
				if strings.EqualFold(value, consts.ExpectContinue) {
					expectContinue = true
				} else {
					expectUnmet = true
				}
			} else if strings.EqualFold(key, consts.HeaderConnection) {
				askedClose = askedClose || hasToken(value, consts.ConnectionClose)
				askedKeepAlive = askedKeepAlive || hasToken(value, consts.HeaderKeepAlive)
			}
		}

		// Persistence (RFC 9112 §9.3): HTTP/1.1 keeps the connection unless
		// the client says close; HTTP/1.0 closes it unless the client asks
		// for keep-alive. Close wins if a client says both. writeResponse
		// adds the matching Connection header, and the loop below ends after
		// a response that closes.
		ctx.request.http10 = isHTTP10
		ctx.request.connClose = askedClose || (isHTTP10 && !askedKeepAlive)

		// Transfer-Encoding decides the framing on its own (RFC 9112 §6.1),
		// and only exactly "chunked" is decoded. With Content-Length as
		// well, one hop may frame by each header; the message is refused
		// rather than resolved in favour of either (it used to be framed by
		// Content-Length).
		if sawTransferEncoding {
			if sawContentLength {
				refuse(consts.HTTPBadRequest)
				return
			}
			if reply := transferEncodingReply(transferEncoding); reply != "" {
				refuse(reply)
				return
			}
			isChunked = true
		}

		// An expectation rweb cannot meet is answered 417 before any body
		// is read; the client may already have sent one, so the connection
		// is closed after it rather than resynchronised.
		if expectUnmet {
			refuse(consts.HTTPExpectationFailed)
			return
		}

		// With "Expect: 100-continue" the client holds the body back until
		// told to send it. The interim response goes out just before the
		// body is read, after every check that could refuse the request
		// (framing above, the size cap below), so a refused request never
		// has its body sent: that is the mechanism's whole purpose, and why
		// it is not sent on reading the header. Only for a request with a
		// body, and never to an HTTP/1.0 client, which cannot know a 1xx
		// (RFC 9110 §10.1.1: the server MUST ignore the expectation).
		sendContinue := expectContinue && !isHTTP10 && (contentLen > 0 || isChunked)
		writeContinue := func() bool {
			_, err := conn.Write(consts.BytResponseContinue)
			return err == nil
		}

		// Resolve the request-body cap; 0 means "use default", negative disables.
		maxBody := s.options.MaxRequestBodySize
		if maxBody == 0 {
			maxBody = defaultMaxRequestBodySize
		}

		// The head is in. The body, if any, is NOT read here (N-057): its
		// framing is recorded in ctx.request.lazy and the bytes stay on the
		// connection until a handler asks for them (Body, BodyReader, a
		// form accessor), or handleRequest settles what nobody asked for
		// (settleBody). See request_body.go for the whole picture.
		//
		// What is still decided here, before any handler:
		//   - a Content-Length over the server-wide cap is refused (413)
		//     without reading or allocating anything, and without 100
		//     Continue, so the client never sends it;
		//   - the body of a HEAD or TRACE is consumed and discarded, as
		//     before: it is ignored for these methods, and discarding it
		//     here keeps Body() empty for them.
		//
		// 100 Continue, which used to go out just below, is now sent with
		// the first read of the body (startBody). The reason given above
		// for holding it back until every check has passed extends
		// naturally: the handler's own checks (auth, a per-route MaxBody)
		// are checks too, and a request they turn away never has its body
		// sent.
		if contentLen > 0 {
			// Reject oversized bodies before allocating anything — the
			// client-supplied Content-Length must not dictate our memory use.
			if maxBody > 0 && contentLen > maxBody {
				refuse(consts.HTTPPayloadTooLarge)
				return
			}

			if method == consts.MethodHead || method == consts.MethodTrace {
				// Read under ReadTimeout (or no deadline, the default): the
				// head's deadline must not carry over, or the body would
				// have to finish within ReadHeaderTimeout of its first byte.
				rd.set(lim.read)

				if sendContinue && !writeContinue() {
					return
				}

				// Body is ignored for these methods; consume without buffering
				// so the connection stays aligned for the next request.
				_, err = io.CopyN(io.Discard, ctx.reader, contentLen)
				if err != nil {
					headFailed(err)
					return
				}
			} else {
				ctx.request.lazy = lazyBody{
					kind:         bodySized,
					remain:       contentLen,
					declared:     contentLen,
					max:          maxBody,
					continueOwed: sendContinue,
				}
			}

		} else if isChunked {
			// Chunked encoding: size lines, data, CRLFs and trailers are all
			// checked as they are read (nextChunk, request_framing.go), and
			// the body cap applies to the data as it accumulates, since a
			// chunked body's size is unknown up front.
			ctx.request.lazy = lazyBody{
				kind:         bodyChunked,
				declared:     -1,
				max:          maxBody,
				continueOwed: sendContinue,
			}
		}

		// From here the conn's reads belong to the handler and whatever it
		// starts: the body reader (which arms ReadTimeout itself, from its
		// first read, and clears it at the body's end), the disconnect
		// watch, a WebSocket, GetConn. The head's deadline must not reach
		// any of them.
		rd.set(0)

		// Handle the request
		s.handleRequest(ctx, method, url, conn)
		if s.options.DebugRequestContext {
			s.log.Debug("rweb: request context", "context", fmt.Sprintf("%#v", ctx))
		}

		// If the connection was upgraded to WebSocket, exit the HTTP loop
		if ctx.wsUpgraded {
			// The WebSocket handler is responsible for managing the connection now
			return
		}

		// An event stream is sent without Content-Length, so the client finds
		// its end by the connection closing: never read another request here.
		// This used to happen only as a side effect — sendSSE leaves a past
		// read deadline on the conn, so the next read failed — and is now
		// explicit, since a byte the disconnect watch read ahead would let the
		// next read start succeeding before it hit that deadline.
		if ctx.sseEventsChan != nil {
			return
		}

		// The response said Connection: close (see writeResponse for when):
		// the client will read no further response on this connection, and
		// one whose body was delimited by the close must actually close.
		if ctx.request.connClose {
			return
		}

		// The base context this connection took is cancelled: the response
		// just written is its last, since another request would only be
		// served with a context that is already done. Shutdown is also
		// caught by connIdle at the top of the loop (and an idle connection
		// is woken by Shutdown itself); this check covers a base context
		// cancelled without a Shutdown, and a connection that outlived the
		// base it started with.
		if ctx.request.baseCtx.Err() != nil {
			return
		}

		// Clean up the context by zeroing some slices, etc
		ctx.Clean()

		// Clean() drops ctx.conn, which is right when the context goes back
		// to the pool but wrong here: this loop is about to serve the next
		// keep-alive request on the very same connection. Without restoring
		// it, everything conn-derived worked only for the first request of a
		// connection — WebSocket upgrades, the remote address, SSE disconnect
		// detection, and the TLS check behind Scheme().
		ctx.conn = conn
	}
}

// handleRequest handles the given request.
func (s *Server) handleRequest(ctx *context, method string, url string, respWriter io.Writer) {
	// The request context (Request().Context()) ends when handleRequest does —
	// after writeResponse, so an SSE stream keeps it live until the stream
	// ends. Deferred, so a panic that escapes to the connection's backstop
	// still stops the disconnect watch before the context goes back to the
	// pool; a watch goroutine outliving its request would read into the next
	// connection's state.
	defer ctx.request.finishContext()

	ctx.method = method
	ctx.scheme, ctx.host, ctx.path, ctx.query = parseURL(url, s.options.URLOptions)

	// Resolve the effective host, in the precedence RFC 9112 §3.2.2 gives:
	//
	//	absolute-form target  "GET http://example.com/x"  -> host from the target;
	//	                                                     the Host header is ignored
	//	origin-form target    "GET /x"                     -> the Host header
	//	neither                                            -> "localhost"
	//
	// Almost every real request is origin-form, so without the middle step
	// Host() reported "localhost" no matter what the client asked for. That
	// made it useless for virtual hosting and — worse — for the check that
	// defends a loopback server against DNS rebinding, which exists to notice
	// a Host that is NOT localhost. The value is kept as sent, port included.
	if ctx.host == "" {
		ctx.host = ctx.request.Header(consts.HeaderHost)
	}
	if ctx.host == "" {
		ctx.host = consts.Localhost
	}

	// Resolve the effective scheme the same way, in this order:
	//
	//	absolute-form target "GET https://example.com/x" -> its scheme
	//	trusted peer sent X-Forwarded-Proto http|https   -> that (N-075)
	//	otherwise                                         -> the transport:
	//	                                                     https over TLS,
	//	                                                     else http
	//
	// Only an absolute-form target carries a scheme, and almost no request is
	// absolute-form, so Scheme() used to be "" in practice. For an origin-form
	// request the transport is the ground truth of this hop, but behind a
	// TLS-terminating proxy this hop is the proxy's plain http, and an app
	// that redirects http to https would loop. So a trusted peer's
	// X-Forwarded-Proto (ServerOptions.TrustedProxies; by default loopback and
	// private ranges, the rule ClientIP uses) names the client's scheme
	// instead. The header is looked for first, so a request without it never
	// pays for the trust check. From an untrusted peer the header is the
	// client's own claim and is ignored. client_ip.go explains why only the
	// rightmost entry counts, and why Host() takes no X-Forwarded-Host.
	//
	// A synthetic Request() has no connection: it reports http, in line with
	// its "localhost" host, unless its headers carry X-Forwarded-Proto (they
	// count as trusted unless the list is empty, as for ClientIP).
	if ctx.scheme == "" {
		if p := forwardedProto(ctx.request.headers); p != "" && ctx.forwardedTrusted() {
			ctx.scheme = p
		}
	}
	if ctx.scheme == "" {
		if _, isTLS := ctx.conn.(*tls.Conn); isTLS {
			ctx.scheme = consts.HTTPS
		} else {
			ctx.scheme = consts.HTTP
		}
	}
	if s.options.Debug {
		s.log.Debug("rweb: handling request", "method", method, "contentType", string(ctx.ContentType),
			"bodyLength", ctx.request.declaredBodyLen(), "scheme", ctx.scheme, "host", ctx.host,
			"path", ctx.path, "query", ctx.query)
	}

	// Parse Post Args.
	//
	// Multipart bodies are deliberately NOT parsed here. Parsing happens
	// before routing, so an eager parse would run for a multipart POST to
	// any path, even an unrouted one or one whose handler never looks at the
	// form, and ReadForm spills parts past MultipartMaxMemory to temp files:
	// up to the 100 MB body cap of disk churn that nobody asked for. Instead
	// the form is parsed on first use by GetFormFile, GetFormFiles or
	// FormValue, each of which calls the idempotent ParseMultipartForm (the
	// result or the error is cached for the rest of the request), and
	// Clean removes any temp files as before.
	//
	// urlencoded bodies are parsed on first use as well (parsePostArgs,
	// Request.go), since N-057: the body is no longer in memory at this
	// point, and parsing it here would read the body of every urlencoded
	// request before routing, wanted or not. Under Debug the args are
	// logged when they are parsed, and the body when it is buffered
	// (logBufferedBody), rather than here.

	// Call the first handler in the chain
	// (which will call any subsequent handlers)
	// Handlers populate the context, before the response is written.
	// A panic in any handler is recovered here and routed through the
	// error handler as a 500 — one bad handler must not take down the
	// whole process (or even the connection).
	err := func() (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic in handler for %q: %v\n%s", ctx.path, r, debug.Stack())
			}
		}()
		return s.handlers[0](ctx)
	}()
	switch {
	case err != nil && ctx.wsUpgraded:
		// After a WebSocket upgrade the 101 is out and the connection speaks
		// frames, so the error handler's page could never be sent (and its
		// "[ERR]" line would fire for every session that ended with the
		// read loop's error). Most such errors are just the peer leaving;
		// log only the ones that say something more (isWebSocketSessionEnd).
		if !isWebSocketSessionEnd(err) {
			s.log.Error("rweb: WebSocket handler failed", "path", ctx.path, "error", err)
		}
	case err != nil && ctx.request.lazy.lease == nil && ctx.request.bodyFailed():
		// The handler returned an error and the request body could not be
		// read: almost always the same event (a BodyReader read failed, or
		// BodyErr was set, and the handler passed the error on). settleBody answers such a
		// request itself, with the 400/408/413 the failure calls for, so
		// the error handler's page would be thrown away, and its error log
		// line would blame the application for a client's broken upload.
		// (With a lease the body state is not readable here; Proxy ends
		// its lease itself before returning an error.)
	case err != nil && ctx.request.lazy.lease != nil && errors.Is(err, ErrBodyProxied):
		// A middleware around a Proxy route asked for the body after the
		// proxy had streamed it upstream, and passed BodyErr's (or a
		// BodyReader's, or the multipart parse's) ErrBodyProxied on, as
		// the documented Body-then-BodyErr pattern does. The upload went
		// through, so the upstream's answer is what the client needs: an
		// error page in its place would report a failure that did not
		// happen, and the error log would blame the application for the
		// order a middleware runs in. Debug only, as the refusals are.
		if s.options.Debug {
			s.log.Debug("rweb: handler returned ErrBodyProxied; the upstream's response is sent",
				"method", ctx.request.method, "path", ctx.request.path)
		}
	case err != nil:
		// An error response replaces a stream the handler attached before
		// failing (rweb.Stream, SendFile). The error handler writes its
		// page through the body accessors, which would otherwise read the
		// whole stream into memory first, a dump of any size included,
		// only to send it with an error page glued to the end.
		ctx.response.closeBodyStream()
		s.errorHandler(ctx, err)
	}

	// A WebSocket's life is its handler's: the connection closes once the
	// handler has returned. Mark it finished here, whichever way it was
	// upgraded (s.WebSocket or a manual UpgradeWebSocket), so its Done()
	// closes and the ping goroutine started at the upgrade exits.
	if ctx.wsUpgraded && ctx.wsConn != nil {
		ctx.wsConn.finish()
	}

	// The handlers are done with the connection's read side. Stop the
	// disconnect watch now rather than in the deferred finishContext:
	// sendSSE starts its own reader on the conn in writeResponse, and two
	// readers would split the stream between them. The context stays live
	// (it is only cancelled by the defer), so SSE producers keep running.
	//
	// noWatch goes up first: the connection's reads are the server's from
	// here (the drain below, then the next request), so a body read that
	// reaches the end in settleBody must not start a watch either.
	// bodyGen turns the BodyReaders handed out for this request stale.
	ctx.request.noWatch = true
	ctx.request.cr.stopWatch()
	ctx.request.bodyGen++

	// Settle the request body: nothing to do when it was read (or there
	// was none); otherwise drain a small remainder, or mark the connection
	// to close after the response, or, for a body that could not be read,
	// answer in the handler's place. A WebSocket upgrade buffered the body
	// before taking the connection over, and writes nothing more.
	if !ctx.wsUpgraded {
		if !s.settleBody(ctx, respWriter) {
			return
		}
	}

	s.writeResponse(ctx, respWriter)

	// Proxy's upstream request may have gone on reading the request body
	// while the response was relayed; stop it now, before anything else
	// touches the connection's reader.
	ctx.request.endBodyLease()

	// The response is out and body bytes were left unread (settleBody):
	// shut the write side and discard what the client still sends for a
	// moment, so it reads the response rather than a reset. The request
	// loop closes the connection next (connClose is set).
	if ctx.request.lazy.linger && ctx.conn != nil && !ctx.wsUpgraded {
		lingerClose(ctx.conn)
	}
}

// writeWebSocketUpgradeResponse writes the WebSocket upgrade response immediately
func (s *Server) writeWebSocketUpgradeResponse(ctx *context, respWriter io.Writer) {
	tmp := bytes.Buffer{}

	// Status line (appendStatusLine: always "code SP reason").
	tmp.Write(appendStatusLine(tmp.AvailableBuffer(), int(ctx.status)))

	// Write headers. A 101 has no body and may carry no framing header
	// (RFC 9110 §8.6, RFC 9112 §6.1), so a Content-Length or
	// Transfer-Encoding a handler or middleware set before upgrading is
	// left out, as writeResponse leaves it out of every other response.
	for _, header := range ctx.response.headers {
		if isFramingHeader(header.Key) {
			continue
		}
		tmp.WriteString(header.Key)
		tmp.WriteString(consts.ColonSpace)
		tmp.WriteString(header.Value)
		tmp.WriteString(consts.CRLF)
	}
	tmp.WriteString(consts.CRLF)

	// Write the upgrade response immediately
	_, _ = respWriter.Write(tmp.Bytes())
}

// coalesceBodyMax is the largest in-memory body writeResponse copies into
// the header block, so that the whole response leaves in one Write: one
// syscall on plain TCP and one record (one seal, one syscall) on TLS,
// instead of two of each.
//
// Beyond it the body gets a Write of its own. The copy grows with the body
// while the saving does not: a body of a few KB already spans several TCP
// segments (and past 16 KB several TLS records), so folding the header
// into it saves one syscall and one small segment, which a large copy
// outweighs. Measured on loopback with the keep-alive benchmarks
// (bench_test.go), coalescing gained a few percent for bodies up to
// 8-12 KB and lost 6-25 % on plain TCP from 16 KB up (TLS was flat
// there). 8 KB stays clear of the loss and still covers typical JSON
// responses and HTML fragments; bodies above it are written as before.
//
// It must stay well under maxRetainedBuf (256 KB): respBuf then keeps its
// grown capacity from one request to the next instead of being dropped by
// Clean and regrown, so the copy costs no allocation in steady state. It
// is also far below writeSlice, so under a write timeout the combined
// write is still a single deadline-bounded piece.
const coalesceBodyMax = 8 << 10

func (s *Server) writeResponse(ctx *context, respWriter io.Writer) {
	// Skip normal response writing if connection was upgraded to WebSocket
	// The upgrade response has already been written in UpgradeWebSocket()
	if ctx.wsUpgraded {
		return
	}

	// Write deadlines. With a timeout in force, everything below writes
	// through a deadlineWriter, which renews the conn's write deadline before
	// each write of at most writeSlice bytes, so the timeout bounds a stalled
	// write rather than the whole response. An event stream uses its own
	// timeout, on by default, since nothing else would ever end the stream
	// of a client that stopped reading. The deadline is cleared on the way
	// out: the next request on this connection may be a WebSocket upgrade,
	// whose writes go to the conn directly and must not meet a stale one.
	// A synthetic request (no conn) writes to io.Discard and skips all this.
	wt := s.limits.write
	if ctx.sseEventsChan != nil {
		wt = s.limits.sseWrite
	}
	if wt > 0 && ctx.conn != nil {
		respWriter = &deadlineWriter{conn: ctx.conn, w: respWriter, d: wt}
		defer func() { _ = ctx.conn.SetWriteDeadline(time.Time{}) }()
	}

	// Reuse the pooled context's scratch buffer rather than allocating a
	// fresh one per request
	tmp := &ctx.respBuf
	tmp.Reset()

	// Status line: "HTTP/1.1 <code> <reason>" (appendStatusLine), appended
	// straight into the buffer's spare capacity, which a pooled respBuf has
	// in steady state, so neither the code nor the line allocates.
	tmp.Write(appendStatusLine(tmp.AvailableBuffer(), int(ctx.status)))

	// A synthetic request hands its response back in memory, so a pending
	// body stream (a static file, rweb.Stream) is read into the body here;
	// streaming it would send it to io.Discard and leave Body empty.
	if ctx.synthetic {
		ctx.response.materializeBody()
	}

	// A 1xx, 204 or 304 has no body, and its header block is the whole
	// response: a client reads the next response straight after it (RFC
	// 9112 §6.3). So it gets no body framing either: RFC 9110 §8.6 forbids
	// Content-Length on a 1xx or 204, and on a 304 allows only the length
	// the representation would have, which is not known here. Whatever the
	// handler left to send is dropped below.
	bodyless := statusHasNoBody(ctx.status)

	// Body framing. SSE has neither header: the stream ends when the
	// connection does. Otherwise a body of unknown length (a pending stream
	// with no size) is chunked, and every other body states its length:
	// the in-memory body plus any sized stream still to be sent after it
	// (see response.bodyStream).
	chunked := ctx.response.bodyChunked()

	// HTTP/1.0 has no chunked encoding (RFC 9112 §7.1: a server MUST NOT
	// send it to a 1.0 client). A body of unknown length goes to a 1.0
	// client unframed, with neither framing header, and the close of the
	// connection marks its end, the only delimiter 1.0 has. So the
	// connection closes after it, keep-alive or not.
	unframed := chunked && ctx.request.http10
	if unframed {
		chunked = false
		ctx.request.connClose = true
	}

	// The framing headers are the server's. They are written here and
	// nowhere else: a Content-Length or Transfer-Encoding the handler set
	// is left out of the header loop below (isFramingHeader). Sent next to
	// the server's own, a differing second length, or a length beside
	// chunked, makes the response ambiguous (RFC 9112 §6.3), and a proxy
	// in front that believes a different one than the client does splits
	// the stream in a different place:
	//
	//	handler: SetHeader("Content-Length", "999"); WriteString("hi")
	//	before:  Content-Length: 2  +  Content-Length: 999   (two framings)
	//	now:     Content-Length: 2                           (one; a warning is logged)
	//
	// The one case where the handler knows the length better is a HEAD
	// reply with nothing to send: an explicit s.Head route that skips the
	// body work and states the length GET would send. With no in-memory
	// body and no pending stream, a valid Content-Length the handler set is
	// the one sent (headLen). A HEAD served by a GET handler has the body
	// (or a sized stream) to measure, and that measure wins, as it does
	// for GET.
	//
	// sentLen is the Content-Length written, or -1 when there is none
	// (chunked, unframed, an event stream, a bodyless status). The header
	// loop compares a dropped handler length against it to decide whether
	// the drop is worth a warning.
	sentLen := int64(-1)
	if ctx.sseEventsChan == nil && !bodyless && !unframed {
		if chunked {
			tmp.WriteString(consts.HeaderTransferEncoding)
			tmp.WriteString(consts.ColonSpace)
			tmp.WriteString("chunked")
		} else {
			sentLen = int64(len(ctx.response.body)) + max(ctx.response.bodyStreamSize, 0)
			if ctx.request.method == consts.MethodHead && len(ctx.response.body) == 0 && ctx.response.bodyStream == nil {
				if headLen := ctx.response.declaredContentLength(); headLen >= 0 {
					sentLen = headLen
				}
			}
			tmp.WriteString(consts.HeaderContentLength)
			tmp.WriteString(consts.ColonSpace)
			// AppendInt into spare capacity: FormatInt allocated a string
			// for every length of 100 or more.
			tmp.Write(strconv.AppendInt(tmp.AvailableBuffer(), sentLen, 10))
		}
		tmp.WriteString(consts.CRLF)
	}

	// Other Headers. A Connection header the handler set is sent as is,
	// and its "close" is honoured: a server that sends close MUST close the
	// connection after the response (RFC 9112 §9.6), which the request loop
	// used to skip, leaving the client and server each waiting on the other.
	handlerConnHeader := false
	handlerDate := false
	for _, header := range ctx.response.headers {
		// Framing is the server's alone (see sentLen above); the handler's
		// framing headers are never copied to the wire.
		if isFramingHeader(header.Key) {
			s.dropFramingHeader(ctx, header, sentLen)
			continue
		}
		if !handlerDate && headerKeyEqual(header.Key, consts.HeaderDate) {
			handlerDate = true
		}
		if strings.EqualFold(header.Key, consts.HeaderConnection) {
			handlerConnHeader = true
			if hasToken(header.Value, consts.ConnectionClose) {
				ctx.request.connClose = true
			}
		}
		tmp.WriteString(header.Key)
		tmp.WriteString(consts.ColonSpace)
		tmp.WriteString(header.Value)
		tmp.WriteString(consts.CRLF)
	}

	// Date on every response (RFC 9110 §6.6.1; appendDateLine caches the
	// line per second), unless the handler set its own: serveFile does on
	// a 304, and a proxied response may carry the upstream's. One Date
	// line only, so the handler's wins rather than being doubled.
	if !handlerDate {
		tmp.Write(appendDateLine(tmp.AvailableBuffer(), time.Now()))
	}

	// Otherwise say what happens to the connection when it is not the
	// default the client assumes: "close" when it ends after this response
	// (the client asked, it is HTTP/1.0 without keep-alive, or the body is
	// delimited by the close), and "keep-alive" to a 1.0 client that asked
	// for it, which without the header assumes the server closes. An event
	// stream always ends with the connection, so it is never told
	// keep-alive here. HTTP/1.1 keep-alive, the common case, adds nothing.
	if !handlerConnHeader {
		if ctx.request.connClose {
			tmp.WriteString(consts.HeaderConnection)
			tmp.WriteString(consts.ColonSpace)
			tmp.WriteString(consts.ConnectionClose)
			tmp.WriteString(consts.CRLF)
		} else if ctx.request.http10 && ctx.sseEventsChan == nil {
			tmp.WriteString(consts.HeaderConnection)
			tmp.WriteString(consts.ColonSpace)
			tmp.WriteString(consts.HeaderKeepAlive)
			tmp.WriteString(consts.CRLF)
		}
	}
	tmp.WriteString(consts.CRLF)

	// A small in-memory body rides in the header block's Write rather than
	// a second one of its own (see coalesceBodyMax). That covers the
	// ordinary response, Content-Length framed and sent whole:
	//
	//	coalesced    [ status line | headers | CRLF | body ]  one Write
	//	                                                      (+ sized stream after, if any)
	//	separate     [ status line | headers | CRLF ]         Write 1
	//	             [ body ... ]  or chunks, stream, events  Write 2..n
	//
	// The header block is written alone, as before, when there is nothing
	// in memory to send after it the plain way: HEAD and the bodyless
	// statuses send no body at all; an event stream, a chunked body and an
	// HTTP/1.0 unframed body each have their own writer, which sends the
	// in-memory part in its own framing; and a body over the cap is not
	// worth the copy. An empty body counts as coalesced, which drops the
	// zero-length Write it used to cost.
	//
	// A sized body stream (SendFile, a static file, rweb.Stream with a
	// size) that follows the in-memory body is unaffected: the in-memory
	// part is coalesced here and the stream is copied after it by
	// writeBodyStream, straight to the conn, so a file still goes out by
	// sendfile(2). The stream is never read into respBuf.
	coalesced := ctx.sseEventsChan == nil && ctx.request.method != consts.MethodHead &&
		!bodyless && !chunked && !unframed && len(ctx.response.body) <= coalesceBodyMax
	if coalesced {
		tmp.Write(ctx.response.body)
	}

	// Write the header block (and the coalesced body) to the response writer
	_, err := respWriter.Write(tmp.Bytes())
	if err != nil {
		if s.options.Debug { // the client's doing: it left, or stopped reading
			s.log.Debug("rweb: writing response", "path", ctx.request.path, "error", err)
		}
		// A failed write (the client went away, or stalled past the write
		// timeout) leaves part of a response on the wire, so this connection
		// can carry nothing more. Closing it ends the request loop; left
		// open, a stalled client would hold it until IdleTimeout.
		closeConn(ctx)

		// Nothing after the head can be sent either, so the response ends
		// here, releasing what was waiting to be sent: a pending body stream
		// (its producer learns to stop), and an event stream's cleanup (an
		// SSEHub registration is undone). This used to carry on into the
		// body writers and sendSSE and rely on the closed conn to make them
		// fail fast, which they did, but sendSSE first started its watch
		// goroutine and, with no conn (a synthetic request), waited on its
		// channel for good (R-08).
		ctx.response.closeBodyStream()
		if ctx.sseCleanup != nil {
			ctx.sseCleanup()
			ctx.sseCleanup = nil
		}
		return
	}

	// HEAD to an event stream (reachable since HEAD falls back to GET, or via
	// an explicit s.Head route): the headers above are the whole response.
	// Streaming would put a body on a HEAD and hold the connection open for
	// a client that will never read it. The SSE cleanup still runs, so an
	// SSEHub registration made by the handler is undone at once. The
	// connection loop closes the conn after any response with an events
	// channel, which is harmless here.
	//
	// An event stream on a bodyless status (a handler that called SetSSE
	// and then set 204, say) ends the same way: the stream would be a body.
	if ctx.sseEventsChan != nil && (ctx.request.method == consts.MethodHead || bodyless) {
		if ctx.sseCleanup != nil {
			ctx.sseCleanup()
		}
		return
	}

	// Body
	if ctx.sseEventsChan == nil {
		// HEAD responses carry the same headers a GET would (including
		// Content-Length above) but MUST NOT include a body (RFC 7231 §4.3.2).
		// Nor does a bodyless status, whatever the handler wrote: sending it
		// would put stray bytes where the next response's status line goes.
		// A pending stream is never read; it is only released below, which
		// is how its producer (an io.Pipe writer, say) learns to stop.
		if ctx.request.method != consts.MethodHead && !bodyless {
			if chunked {
				s.writeChunkedBody(ctx, respWriter)
			} else if unframed {
				s.writeUnframedBody(ctx, respWriter)
			} else {
				// Already sent with the header block when coalesced. Either
				// way a failed write has closed the conn, so a pending stream
				// below fails at its first write and is released.
				if !coalesced {
					if _, err := respWriter.Write(ctx.response.body); err != nil {
						closeConn(ctx) // as for the headers above
					}
				}
				s.writeBodyStream(ctx, respWriter)
			}
		}
		// A HEAD (or a bodyless status) never reads the stream at all; this
		// just releases it.
		ctx.response.closeBodyStream()
	} else {
		// fmt.Println("RWEB: SSE events channel is set -- sending events")
		err = s.sendSSE(ctx, respWriter)
		if err != nil && s.options.Debug { // a write to a client that left or stalled
			s.log.Debug("rweb: SSE stream ended on a write error", "path", ctx.request.path, "error", err)
		}
	}
}

// writeUnframedBody sends the in-memory body and then the pending stream of
// unknown length as they are, for an HTTP/1.0 client that cannot read
// chunked encoding; the connection's close ends the body (writeResponse has
// set connClose). Under a write timeout respWriter is the deadlineWriter, so
// each piece io.Copy writes gets its own deadline. A failure closes the
// connection at once; the stream is released either way.
func (s *Server) writeUnframedBody(ctx *context, respWriter io.Writer) {
	r := ctx.response.bodyStream
	ctx.response.bodyStream, ctx.response.bodyStreamSize = nil, 0
	defer closeStream(r)

	if _, err := respWriter.Write(ctx.response.body); err != nil {
		closeConn(ctx)
		return
	}
	if _, err := io.Copy(respWriter, r); err != nil {
		if s.options.Debug {
			s.log.Debug("rweb: unframed body stream failed", "stream", streamName(r), "error", err)
		}
		closeConn(ctx)
	}
}

// closeConn closes the request's connection after a failed write. A
// synthetic request has none.
func closeConn(ctx *context) {
	if ctx.conn != nil {
		_ = ctx.conn.Close()
	}
}

// statusHasNoBody reports whether a response with this status never has a
// body: informational (1xx), 204 No Content and 304 Not Modified (RFC 9112
// §6.3). writeResponse sends such a response as its header block alone,
// with no Content-Length or Transfer-Encoding.
//
// A 101 that completes a WebSocket upgrade never reaches this:
// UpgradeWebSocket writes its own response and writeResponse returns early.
func statusHasNoBody(status uint16) bool {
	return status < 200 || status == 204 || status == 304
}

// isFramingHeader reports whether name is one of the two headers that frame
// a response body, Content-Length or Transfer-Encoding (RFC 9112 §6).
// writeResponse writes these itself from what is actually sent, so the
// handler's copies are never put on the wire, and neither are they on a
// WebSocket's 101 (RFC 9110 §8.6 and RFC 9112 §6.1 forbid both on a 1xx).
//
// headerKeyEqual's length check settles almost every other header name
// before any byte is compared, so the two calls cost little per header.
func isFramingHeader(name string) bool {
	return headerKeyEqual(name, consts.HeaderContentLength) ||
		headerKeyEqual(name, consts.HeaderTransferEncoding)
}

// dropFramingHeader reports a Content-Length or Transfer-Encoding the
// handler set, which writeResponse leaves out; sentLen is the
// Content-Length the server wrote instead, or -1 for none.
//
// Only a handler length that disagrees with the one sent is a warning, as
// the handler then believed its body to be a size it is not (or set a
// value that is no length at all): a body cut short or padded out, or a
// count taken before the body changed. Everything else is expected and
// shows only under Debug:
//
//   - a length equal to the one sent: the net/http habit of setting it by
//     hand, or the HEAD reply whose length was taken from it;
//   - any Transfer-Encoding: the server chunks exactly when the length is
//     unknown, so the handler's request for it adds nothing;
//   - a length on a response that states none (chunked, an HTTP/1.0
//     unframed body, an event stream, a 1xx, 204 or 304). On a 304 it may
//     well be the representation's true length, which RFC 9110 §8.6
//     allows, but caches do not take Content-Length from a 304 (RFC 9111
//     §3.2), so leaving it out costs nothing, as net/http does.
//
// It runs only for a response that carries such a header, so the hot path
// pays nothing for it.
func (s *Server) dropFramingHeader(ctx *context, h Header, sentLen int64) {
	if sentLen >= 0 && headerKeyEqual(h.Key, consts.HeaderContentLength) {
		if n, ok := parseContentLength(strings.Trim(h.Value, " \t")); !ok || n != sentLen {
			s.log.Warn("rweb: handler-set Content-Length does not match the body; sending the body's length",
				"path", ctx.request.path, "set", h.Value, "sent", sentLen)
			return
		}
	}
	if s.options.Debug {
		s.log.Debug("rweb: framing header set by the handler is left to the server",
			"path", ctx.request.path, "name", h.Key, "value", h.Value)
	}
}

// writeBodyStream streams a pending body stream of known size to the
// client after the in-memory body, then releases it.
//
// io.CopyN hands the conn an *io.LimitedReader over the stream. When the
// stream is an *os.File, *net.TCPConn.ReadFrom recognises the pair and the
// copy runs as sendfile(2) in the kernel, with no user-space buffer. Other
// streams, and other writers (a *tls.Conn, a test's buffer), get an
// ordinary buffered copy. The limit matters too: a file that grew since its
// size was taken, or a reader with more than it was sized at, must not run
// past the Content-Length already sent.
//
// A copy that ends short (the file shrank, the reader failed, or the client
// went away) leaves the client waiting for bytes promised by
// Content-Length, and on a keep-alive connection the next response would be
// read as the rest of this body. The only way to delimit the body now is to
// close the connection, so we do; the request loop's next read then fails
// and it returns.
func (s *Server) writeBodyStream(ctx *context, respWriter io.Writer) {
	r, size := ctx.response.bodyStream, ctx.response.bodyStreamSize
	if r == nil {
		return
	}
	ctx.response.bodyStream, ctx.response.bodyStreamSize = nil, 0
	defer closeStream(r)

	// Under a write timeout, respWriter is writeResponse's deadlineWriter.
	// Copying through it would still bound every write, but it hides the
	// *net.TCPConn from io.CopyN and so loses sendfile. Instead the stream
	// goes to the conn itself in slices of writeSlice bytes, with the
	// deadline renewed before each: every slice is still an *io.LimitedReader
	// over the *os.File, which TCPConn.ReadFrom turns into sendfile (Go's
	// sendfile tracks the file offset across calls).
	var n int64
	var err error
	if m, ok := r.(*memoryStream); ok {
		// Bytes already in memory (sendFileBytes): one Write from the
		// slice, no copy buffer. Under a write timeout respWriter is the
		// deadlineWriter, whose Write cuts it into writeSlice pieces and
		// renews the deadline before each, as the loop below does for a
		// file. min keeps to size, though sendFileBytes always makes the
		// two equal.
		var k int
		k, err = respWriter.Write(m.b[:min(int64(len(m.b)), size)])
		n = int64(k)
	} else if dw, ok := respWriter.(*deadlineWriter); ok {
		for n < size && err == nil {
			_ = dw.conn.SetWriteDeadline(time.Now().Add(dw.d))
			var k int64
			k, err = io.CopyN(dw.w, r, min(size-n, writeSlice))
			n += k
		}
	} else {
		n, err = io.CopyN(respWriter, r, size)
	}
	if n < size {
		if s.options.Debug {
			s.log.Debug("rweb: body stream cut short", "stream", streamName(r),
				"sent", n, "size", size, "error", err)
		}
		if ctx.conn != nil {
			_ = ctx.conn.Close()
		}
	}
}

// chunkBufSize is the most payload a chunk of a streamed body carries.
// It matches io.Copy's buffer, so a producer writing through an io.Pipe in
// io.Copy-sized pieces maps one write to one chunk.
const chunkBufSize = 32 << 10

// chunkHeadRoom is reserved in front of each chunk's payload for its size
// line: up to 4 hex digits for chunkBufSize, plus CRLF, with spare.
const chunkHeadRoom = 10

// chunkBufPool holds writeChunkedBody's buffers (*[]byte of
// chunkHeadRoom+chunkBufSize+2 bytes), so a chunked response no longer
// allocates 32 KB of its own: for a small streamed body that buffer was
// nearly all of the response's memory (41 KB/op in
// BenchmarkKeepAliveChunked) and garbage the moment the response ended.
// A pointer goes in the pool, not the slice, so Put itself does not
// allocate a slice header each time. The buffer is not held past
// writeChunkedBody: every chunk is written synchronously from it (a TLS
// conn seals into its own buffer), so it can go back on return.
var chunkBufPool = sync.Pool{New: func() any {
	b := make([]byte, chunkHeadRoom+chunkBufSize+2)
	return &b
}}

// writeChunkedBody sends the in-memory body and then the pending stream of
// unknown length with chunked transfer encoding (RFC 9112 §7.1), and
// releases the stream.
//
// Each chunk goes out in a single Write, the size line, payload and CRLF
// laid out in one buffer, so a chunk costs one syscall on plain TCP and
// one record on TLS. The payload is read into the buffer after headroom
// left for the size line, which is then written right-aligned against it:
//
//	buf: [ pad | "7d00\r\n" | payload ............ | "\r\n" ]
//	           ^start         ^chunkHeadRoom        ^chunkHeadRoom+n
//
// Whatever the stream's Read returns is sent at once, not held back to
// fill a chunk: a producer that writes slowly (a dump in progress) shows
// the client steady progress instead of long silences.
//
// The body ends with the zero-length last chunk only when the stream
// reached EOF. On a read error the last chunk is withheld and the
// connection closed, so the client sees a truncated body rather than a
// complete-looking one: a failed dump must not download as a short but
// valid file. A failed write (the client went away) closes it too; the
// stream is closed either way, which is what stops its producer.
func (s *Server) writeChunkedBody(ctx *context, respWriter io.Writer) {
	r := ctx.response.bodyStream
	ctx.response.bodyStream, ctx.response.bodyStreamSize = nil, 0
	defer closeStream(r)

	bp := chunkBufPool.Get().(*[]byte)
	defer chunkBufPool.Put(bp)
	buf := *bp
	writeChunk := func(n int) error {
		start := chunkHeadRoom - len(consts.CRLF)
		copy(buf[start:], consts.CRLF)
		// The size goes right before the CRLF, so its length is needed
		// first: formatted into a stack array, then copied into place.
		// strconv.FormatInt made a string per chunk (its no-allocation
		// path is base 10 only); this is how the code writes numbers
		// elsewhere (Content-Length, N-070). P-04.
		var hexBuf [16]byte
		hexLen := strconv.AppendInt(hexBuf[:0], int64(n), 16)
		start -= len(hexLen)
		copy(buf[start:], hexLen)
		end := chunkHeadRoom + n
		copy(buf[end:], consts.CRLF)
		_, err := respWriter.Write(buf[start : end+len(consts.CRLF)])
		return err
	}
	fail := func(what string, err error) {
		if s.options.Debug {
			s.log.Debug("rweb: chunked body stream failed", "stream", streamName(r), "step", what, "error", err)
		}
		if ctx.conn != nil {
			_ = ctx.conn.Close()
		}
	}

	// The in-memory body, if any, comes first. It is sent in pieces of the
	// buffer's size rather than one chunk of its own, which would mean a
	// second buffer layout just for it.
	for body := ctx.response.body; len(body) > 0; {
		n := copy(buf[chunkHeadRoom:chunkHeadRoom+chunkBufSize], body)
		body = body[n:]
		if err := writeChunk(n); err != nil {
			fail("write", err)
			return
		}
	}

	for {
		n, err := r.Read(buf[chunkHeadRoom : chunkHeadRoom+chunkBufSize])
		// A zero-length chunk is the end-of-body marker, so an empty read
		// must never be sent as one.
		if n > 0 {
			if wErr := writeChunk(n); wErr != nil {
				fail("write", wErr)
				return
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			fail("read", err)
			return
		}
	}

	// Last chunk, and an empty trailer section.
	if _, err := io.WriteString(respWriter, "0\r\n\r\n"); err != nil {
		fail("write", err)
	}
}

func (s *Server) sendSSE(ctx *context, respWriter io.Writer) (err error) {
	// Run any registered cleanup when SSE streaming ends (e.g., SSEHub auto-unregister)
	defer func() {
		if ctx.sseCleanup != nil {
			ctx.sseCleanup()
		}
	}()

	// Detect client disconnect proactively by reading from the underlying connection.
	// A read on a half-closed or fully-closed TCP connection returns immediately
	// (EOF or error), giving us sub-second disconnect detection instead of waiting
	// up to a full heartbeat interval (~25s) to discover a broken pipe on write.
	//
	// The Read in the goroutine below otherwise blocks until the *client* closes,
	// so on every other exit path (channel-close, "close" sentinel, write error)
	// the goroutine would leak — parked on a conn the framework has stopped tracking.
	// The defer below forces the parked Read to unblock by setting an immediate
	// read deadline, then waits for the goroutine to finish before returning.
	// The Read in the goroutine below otherwise blocks until the *client* closes,
	// so on every other exit path (channel-close, "close" sentinel, write error)
	// the goroutine would leak — parked on a conn the framework has stopped tracking.
	// The defer below forces the parked Read to unblock by setting an immediate
	// read deadline, then waits for the goroutine to finish before returning.
	connGone := make(chan struct{})
	var readerWG sync.WaitGroup
	defer func() {
		if ctx.conn != nil {
			// Past-instant deadline: a Read already in-flight returns at once
			// with a deadline-exceeded error. Side effect: the conn becomes
			// unusable for further reads, which is fine — SSE streaming has
			// finished and the conn isn't reused for keep-alive after this.
			_ = ctx.conn.SetReadDeadline(time.Unix(1, 0))
		}
		readerWG.Wait()
	}()
	if ctx.conn != nil {
		readerWG.Add(1)
		go func() {
			defer readerWG.Done()
			buf := make([]byte, 1)
			// Read blocks until the client closes, the conn is closed,
			// or the deferred SetReadDeadline above fires.
			// We don't expect any incoming data on an SSE connection.
			_, _ = ctx.conn.Read(buf)
			close(connGone)
		}()
	}

	// Send a connect event -- not required per SSE standard, but may be helpful
	if s.options.SSECfg.SendConnectedEvent {
		_, err = fmt.Fprint(respWriter, "event: message\ndata: Connected\n\n")
		if err != nil && s.options.Debug {
			s.log.Debug("rweb: SSE writing connect message", "path", ctx.request.path, "error", err)
		}
		// Carry on anyway, and not with this error: it is logged here, and
		// the stream ends on its own terms below (a later write fails, or
		// the client is gone). Kept in err, it was what a stream ended by
		// its channel or SSEClose returned, and the caller logged that as
		// "SSE stream ended on a write error" (R-08).
		err = nil
	}

	rw := bufio.NewWriter(respWriter)

	if ctx.sseEventName == "" {
		ctx.sseEventName = "message" // Default
	}

	if s.options.Verbose {
		s.log.Info("rweb: SSE stream started", "path", ctx.request.path, "event", ctx.sseEventName,
			"channel", fmt.Sprintf("%v", ctx.sseEventsChan), "status", ctx.status)
	}

	// The server shutting down ends the stream too. An event stream has no
	// end of its own, so without this a stream whose producer simply stops
	// (the common pattern: produce until Request().Context() is done, and
	// never close the channel) would hold its connection until Shutdown's
	// deadline forced it closed. The base context rather than the request
	// context: the latter is also cancelled by the client leaving, which
	// connGone already covers. A nil channel (no base) never fires.
	var shuttingDown <-chan struct{}
	if ctx.request.baseCtx != nil {
		shuttingDown = ctx.request.baseCtx.Done()
	}

	// Event Loop - until the input channel is closed or we exit
	for {
		select {
		case <-connGone:
			// Client disconnected — clean exit
			if s.options.Verbose {
				s.log.Info("rweb: SSE stream ended, client disconnected", "path", ctx.request.path,
					"channel", fmt.Sprintf("%v", ctx.sseEventsChan))
			}
			_ = rw.Flush()
			return nil

		case <-shuttingDown:
			// Flush what was written, return (the deferred cleanup runs and
			// the connection loop closes the conn), as for SSEClose.
			if s.options.Verbose {
				s.log.Info("rweb: SSE stream ended by server shutdown", "path", ctx.request.path,
					"channel", fmt.Sprintf("%v", ctx.sseEventsChan))
			}
			_ = rw.Flush()
			return nil

		case event, ok := <-ctx.sseEventsChan:
			if !ok {
				if s.options.Verbose {
					s.log.Info("rweb: SSE stream ended, channel closed", "path", ctx.request.path,
						"channel", fmt.Sprintf("%v", ctx.sseEventsChan))
				}
				// The stream's own end. Its result is the last flush's: an
				// error then is a real failure to deliver the last events.
				return rw.Flush()
			}

			// fmt.Printf("RWEB Received from SSE source: %v\n", event)

			if strEvt, ok := event.(string); ok {
				if strEvt == "" {
					// fmt.Println("RWEB Received empty string event, skipping...")
					continue
				}
			}

			// End-of-stream sentinels: the typed rweb.SSEClose, and the bare
			// string "close" kept for compatibility. Comparing an interface
			// with a value of a comparable type cannot panic, whatever the
			// event holds: differing dynamic types compare unequal before
			// any value comparison is tried. An SSEvent whose Data is "close"
			// is not a sentinel and is sent like any other event.
			if event == SSEClose || event == "close" {
				if s.options.Verbose {
					s.log.Info("rweb: SSE stream ended by close event", "path", ctx.request.path,
						"event", ctx.sseEventName, "channel", fmt.Sprintf("%v", ctx.sseEventsChan))
				}
				return rw.Flush() // as for a closed channel
			}

			// Format and send the event. Every event but the keepalive goes
			// through writeSSEEvent, so a payload is rendered the same way
			// whether it arrives in an SSEvent or bare on the channel.
			switch v := event.(type) {
			case sseKeepalive:
				// SSE comment — keeps the connection alive through proxies/LBs
				// without triggering EventSource's onmessage handler
				_, err = fmt.Fprint(rw, ":keepalive\n\n")
				_ = v // use v to satisfy the compiler
			case SSEvent: // get the eventName (and any id / retry) from the rweb.SSEvent received
				err = writeSSEEvent(rw, v)
			default: // a bare payload (string, []byte, number, struct...) under the stream's event name
				err = writeSSEEvent(rw, SSEvent{Type: ctx.sseEventName, Data: v})
			}

			if err != nil {
				// Two kinds of error land here. A payload that cannot be
				// rendered (sseDataText) wrote nothing, and only that event is
				// skipped. A write that failed, which happens inside
				// writeSSEEvent once an event outgrows bufio's buffer, leaves
				// bufio's sticky error, which Flush reports: the client is gone
				// or, under the SSE write timeout, has stopped reading, and the
				// stream must end. Continuing would retry every later event
				// against a dead conn for as long as the producer runs.
				if fErr := rw.Flush(); fErr != nil {
					// The conn failed: returned to writeResponse, which logs it
					// at debug level.
					return fErr
				}
				// Only the event failed (its payload could not be encoded;
				// see writeSSEEvent): the producer's bug, not the client's,
				// and the stream goes on without it.
				s.log.Warn("rweb: SSE event not sent", "path", ctx.request.path,
					"channel", fmt.Sprintf("%v", ctx.sseEventsChan), "error", err)
				continue
			}

			err = rw.Flush() // Flush the buffer to send data immediately
			if err != nil {
				// Returned to writeResponse, which logs it at debug level.
				rw.Reset(respWriter) // Reset the buffer for the next event
				return err
			}

			if s.options.Verbose {
				s.log.Info("rweb: SSE event sent", "path", ctx.request.path,
					"channel", fmt.Sprintf("%v", ctx.sseEventsChan), "event", event)
			}
		}
	}

}

// writeSSEEvent writes one server-sent event to w:
//
//	event: <name>\n
//	id: <ev.ID>\n            <- only when ev.ID is set
//	retry: <ms>\n            <- only when ev.Retry > 0
//	data: <line 1 of the payload's text>\n
//	data: <line 2>\n
//	...
//	\n                       <- the blank line dispatches the event
//
// Field order does not matter to a browser: id and retry are applied when
// their lines are read and the event is dispatched at the blank line. The
// optional fields go after event: so that a stream without them is byte for
// byte what it was before they existed.
//
// The event stream format (WHATWG HTML §9.2) is line-based. A browser ends a
// field at CR, LF or CRLF, and drops a line that has no "field:" prefix, so a
// payload written as a single data: line keeps only the text up to its first
// line break. Each line of the payload therefore gets its own data: field;
// the client joins consecutive data fields with "\n", which gives back the
// payload (with any CR or CRLF normalised to LF). A trailing line break
// becomes a last, empty data: line, so it survives too.
//
// Line breaks are removed from the event name and the id rather than split
// on: neither can span lines, and a break in one would let the rest of it
// start a field of its own (a forged data: or id: line). The id also loses
// any NUL, since a browser ignores an id field that contains one.
//
// The payload's text is computed before anything is written, so a payload
// that cannot be rendered (see sseDataText) leaves w untouched and the event
// is skipped. Write errors are sticky in a bufio.Writer, so checking the last
// write covers all of them.
func writeSSEEvent(w *bufio.Writer, ev SSEvent) error {
	text, err := sseDataText(ev.Data)
	if err != nil {
		return err
	}

	_, _ = w.WriteString("event: ")
	_, _ = w.WriteString(sseFieldValue(ev.Type, "\r\n"))
	_ = w.WriteByte('\n')

	if ev.ID != "" {
		_, _ = w.WriteString("id: ")
		_, _ = w.WriteString(sseFieldValue(ev.ID, "\r\n\x00"))
		_ = w.WriteByte('\n')
	}

	if ev.Retry > 0 {
		// The field takes ASCII digits only (a browser ignores anything
		// else), in milliseconds. Rounded up so that a sub-millisecond
		// Retry does not become 0, which would mean "reconnect at once".
		// Divide, then add one for a remainder, rather than adding 999 µs
		// first, which would overflow for a Retry near the maximum.
		ms := ev.Retry / time.Millisecond
		if ev.Retry%time.Millisecond != 0 {
			ms++
		}
		_, _ = w.WriteString("retry: ")
		var num [20]byte // an int64 has at most 19 digits
		_, _ = w.Write(strconv.AppendInt(num[:0], int64(ms), 10))
		_ = w.WriteByte('\n')
	}

	// One data: line per line of text, splitting on CRLF, CR or LF without
	// building a slice of lines. An empty payload still gets one (empty)
	// data: line, as before.
	for {
		_, _ = w.WriteString("data: ")
		i := strings.IndexAny(text, "\r\n")
		if i < 0 {
			_, _ = w.WriteString(text)
			_ = w.WriteByte('\n')
			break
		}
		_, _ = w.WriteString(text[:i])
		_ = w.WriteByte('\n')
		if text[i] == '\r' && i+1 < len(text) && text[i+1] == '\n' {
			i++ // CRLF is one line break, not two
		}
		text = text[i+1:]
	}

	_, err = w.WriteString("\n")
	return err
}

// sseFieldValue returns s without any of the bytes in drop, for a field
// written on a single line. Names and ids are almost always clean, so the
// test comes first and the common case returns s without allocating. The
// bytes in drop are all ASCII, which in UTF-8 never occur inside a multi-byte
// sequence, so removing them leaves the rest of s intact.
func sseFieldValue(s, drop string) string {
	if !strings.ContainsAny(s, drop) {
		return s
	}
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune(drop, r) {
			return -1 // drop
		}
		return r
	}, s)
}

// sseDataText renders an event payload as text for writeSSEEvent.
//
// Rules, in order:
//   - string and []byte: as they are;
//   - error and fmt.Stringer: through Error() / String() (so a time.Duration
//     reads "1.5s", not 1500000000);
//   - bool, integers and floats, including named types of those kinds (an
//     app's `type Level string`): via strconv, the way fmt's %v prints them;
//   - anything else (structs, maps, slices, nil): JSON, which is what an
//     EventSource client most likely parses. A value JSON cannot encode (a
//     channel, a func) is an error and the event is not sent.
//
// The basic kinds go through reflect rather than a type-switch case per type
// so that named types are covered by the same path; reflect.ValueOf on a
// value already boxed in an interface does not allocate.
func sseDataText(data any) (string, error) {
	switch v := data.(type) {
	case string:
		return v, nil
	case []byte:
		return string(v), nil
	case error:
		return v.Error(), nil
	case fmt.Stringer:
		return v.String(), nil
	}

	rv := reflect.ValueOf(data)
	switch rv.Kind() {
	case reflect.String:
		return rv.String(), nil
	case reflect.Bool:
		return strconv.FormatBool(rv.Bool()), nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(rv.Int(), 10), nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return strconv.FormatUint(rv.Uint(), 10), nil
	case reflect.Float32:
		return strconv.FormatFloat(rv.Float(), 'g', -1, 32), nil
	case reflect.Float64:
		return strconv.FormatFloat(rv.Float(), 'g', -1, 64), nil
	}

	b, err := json.Marshal(data)
	if err != nil {
		return "", fmt.Errorf("SSE payload of type %T has no text form: %w", data, err)
	}
	return string(b), nil
}

// newContext allocates a new context with the default state.
//
// multipartMaxMem is seeded from server options here (rather than per-request)
// because (a) it's a stable server-wide setting, and (b) seeding it once at
// pool creation avoids touching every request's hot path. Cleanup never
// resets this field — it's config, not request state.
func (s *Server) newContext() *context {
	return &context{
		server: s,
		request: request{
			reader:          bufio.NewReader(nil),
			body:            make([]byte, 0),
			headers:         make([]Header, 0, 8),
			params:          make([]rtr.Parameter, 0, 8),
			multipartMaxMem: s.options.MultipartMaxMemory,
			lim:             &s.limits,
			debugLog:        s.requestDebugLog(),
		},
		response: response{
			body:    make([]byte, 0, 1024),
			headers: make([]Header, 0, 8),
			status:  200,
			log:     s.log,
		},
		data: make(map[string]any),
	}
}

// requestDebugLog is the logger a request writes its Debug lines to (the
// body when buffered, the form args when parsed): the server's under
// ServerOptions.Debug, nil otherwise, so the request tests one pointer and
// builds no arguments when Debug is off.
func (s *Server) requestDebugLog() Logger {
	if s.options.Debug {
		return s.log
	}
	return nil
}

// GetListenAddr returns the address of the listener the server is serving
// (from Run or Serve); "" before the first one starts.
func (s *Server) GetListenAddr() string {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	return s.listenAddr
}

func (s *Server) GetListenPort() (port string) {
	addr := s.GetListenAddr()

	lastColonIndex := strings.LastIndex(addr, ":")
	if lastColonIndex != -1 {
		return addr[lastColonIndex+1:]
	}
	return
}

// ElementDebugRoutes adds debug routes for the element package under the /debug prefix.
// This is a convenience method that sets up routes to enable/disable debug mode and view
// collected HTML generation issues. Debug mode helps identify unclosed tags, unpaired attributes,
// and other HTML generation problems by adding data-ele-id attributes to elements.
//
// Routes added:
//   - GET /debug/set - Enable debug mode
//   - GET /debug/show - Display collected issues in formatted table
//   - GET /debug/clear - Disable debug mode and clear all issues
//   - GET /debug/clear-issues - Clear issues but keep debug mode active
//
// Example usage:
//
//	s := rweb.NewServer()
//	s.ElementDebugRoutes()
func (s *Server) ElementDebugRoutes() {
	// Group debug routes under /debug prefix for cleaner URL organization
	debugGrp := s.Group("/debug")

	// Enable debug mode - this adds data-ele-id attributes to elements
	// and tracks any HTML generation issues. After enabling, refresh any page
	// you want to check, then visit /debug/show to see collected issues
	debugGrp.Get("/set", func(c Context) error {
		element.DebugSet()
		return c.WriteHTML("<h3>Debug mode is set.</h3> <a href='/'>Home</a>&nbsp;&nbsp;|&nbsp;&nbsp;<a href='/debug/show'>Show Issues</a>")
	})

	// Display collected issues in a formatted table with HTML and Markdown views
	// This shows any HTML generation problems detected while debug mode was active
	debugGrp.Get("/show", func(c Context) error {
		err := c.WriteHTML(element.DebugShow())
		return err
	})

	// Disable debug mode completely (stops tracking and clears all issues)
	debugGrp.Get("/clear", func(c Context) error {
		element.DebugClear()
		return c.WriteHTML("<h3>Issues are cleared and Debug mode is off.</h3> <a href='/'>Home</a>")
	})

	// Clear collected issues but keep debug mode active for continued tracking
	debugGrp.Get("/clear-issues", func(c Context) error {
		element.DebugClearIssues()
		return c.WriteHTML("<h3>Issues cleared (debug mode still active).</h3> <a href='/'>Home</a>&nbsp;&nbsp;|&nbsp;&nbsp;<a href='/debug/show'>Show Issues</a>")
	})
}
