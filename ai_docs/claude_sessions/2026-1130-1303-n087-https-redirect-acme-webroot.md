# N-087: HTTPS redirect and ACME webroot handlers; RunWithHttpsRedirect targets the TLS port

Date: 2026-11-30 · Branch: `master` · Start `be5132c` (v0.4.0) → end `94ee094` (+ this doc), tagged v0.5.0
Run: from a church session working church's N-066 ("move the plain-HTTP
redirect + ACME webroot handler from church's `tls.go` into rweb, and rebase
`RunWithHttpsRedirect` on it"), done alongside church's rweb bump
(`9c2144b` → v0.5.0, church plan R1).

## Done

### Why

church ran its own port-80 listener in TLS mode: certbot's `--webroot`
challenge files first, a 301 to HTTPS for the rest, so `certbot renew` runs
unattended with the site up. rweb's `RunWithHttpsRedirect` did only the
redirect, and did it wrong in two ways: it reused the request's `Host` as
sent, so `Host: example.org:80` went to `https://example.org:80` and a TLS
port other than 443 could not be reached (rcode, which serves HTTP on :8000,
was redirected to `https://host:8000`); and it built the path from the raw
`r.RequestURI`, so an absolute-form target gave
`https://hosthttp://host/path`.

### Code

- **New `https_redirect.go`** (diagram at the top), net/http handlers so they
  compose with `autocert.Manager.HTTPHandler` or an app's own port-80 server:
  - `HTTPSRedirectHandler(tlsPort)`: 301 to
    `https://<Host without its port>[:tlsPort]<r.URL.RequestURI()>`; "" or
    "443" leaves the port out. IPv6 literals stay bracketed (church's version
    produced `https://2001:db8::1:8443`). No Host (HTTP/1.0) → 400, not
    `https:///path`.
  - `ACMEWebrootHandler(webroot, next)`: `/.well-known/acme-challenge/<token>`
    is read from `<webroot>/.well-known/acme-challenge/` only when the token
    is base64url (`validACMEToken`, RFC 8555 §8.3), so `..`, slashes and
    dotfiles are refused and nothing else under the webroot is readable;
    anything else 404s. Other paths go to `next`.
- **`Server.go`**: `RunWithHttpsRedirect` builds its redirector with
  `redirectorHandler(ln)`: port = `TLS.RedirectPort`, else the TLS
  listener's bound port (from `ln.Addr()`, so `:0` and `:https` work); wrapped
  by the webroot handler when `TLS.ACMEWebroot` is set. Two new `TLSCfg`
  fields, read only there.

### Decisions

- **Port from the TLS listener, with `RedirectPort` as the override.** The
  old Host-as-sent behaviour happened to work behind a port mapping
  (container on :8443 published as 443, client sends `Host: example.org`).
  The new default would send that client to :8443, so `RedirectPort` exists
  for it, and the behaviour change is in the commit, the doc comment and the
  README.
- **Exported handlers, unexported token check and path constant.** church
  needs the two handlers (it keeps its own listener; see below); nothing
  outside needs `validACMEToken` or the path.
- **No autocert hook on `RunWithHttpsRedirect`.** autocert's TLS-ALPN
  challenge already works on the TLS listener; an app that wants HTTP-01
  wraps `HTTPSRedirectHandler` in `m.HTTPHandler` on its own listener
  (README and SKILL.md show it, replacing the `m.HTTPHandler(nil)` example,
  whose fallback redirect drops a non-443 port).
- **church keeps its own listener** rather than moving to
  `RunWithHttpsRedirect`: it retries a held port forever (bare-metal cutover),
  where `RunWithHttpsRedirect` fails at once and stops HTTPS too, and in
  autocert mode it needs the manager's wrapper.
- 301 kept (not 308), as before and as church did.

### Tests

New `https_redirect_test.go`: redirect table (`:80` dropped, "" = 443,
non-default port carried and replacing the request's, IPv6 with and without
port and to a non-default port, escaped path kept escaped), absolute form, no
Host; webroot (token served, unknown/empty token, `..%2F..%2Fsecret.txt`,
nested path, dotted name, dotfile, other paths and the bare challenge dir to
next); `validACMEToken` table; `redirectorHandler` port from the bound
listener and from `RedirectPort`, and no webroot = challenge redirected;
`RunWithHttpsRedirect` end to end over loopback TLS on an ephemeral port
(challenge served, `:80` dropped and TLS port added, the redirect followed to
the TLS side). `TestRunWithHttpsRedirectStopsOnSignal` expected the old
redirect to the redirector's own port; it now expects the TLS port.

Nine deliberate breaks, each caught: raw `RequestURI`, request port kept, no
IPv6 brackets, no token check, no empty-Host 400, 443 written into the URL,
`RedirectPort` ignored, no webroot wrap, the old redirector. Full suite, vet
(darwin and `GOOS=windows`) and gofmt clean; the new tests `-race -count=5`.

church built, vetted and passed its full suite (bytdb and Postgres) against
this commit before the tag.

### Commits

- `94ee094` HTTPS redirect and ACME webroot handlers; RunWithHttpsRedirect targets the TLS port (N-087)
- this doc + next-list; tag v0.5.0

## Next

Closed: N-087. Declined: None. Raised: None.
Deferred: None. Promoted: None. Moved: None.
Updated: None. Full list: `ai_docs/todo/next-list.md`.
