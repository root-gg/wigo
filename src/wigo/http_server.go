package wigo

import (
	"compress/gzip"
	"context"
	"crypto/subtle"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// The http layer, on the standard library alone.
//
// This used to be martini, unmaintained since 2014 and disowned by its own
// author. Replacing it needed no router library at all : net/http has matched
// method and path parameters since Go 1.22, which is the only thing martini
// was really providing here. Two dependencies went away and none arrived.
//
// The handlers keep returning a status and a body rather than writing to the
// response themselves. That shape is worth keeping : it makes a handler a
// function of its request, testable without a server, and it is why every
// refusal in this codebase can be a sentence rather than a bare status code.

// Handler is what every route is. Returning the status and the body rather than
// writing them keeps a handler a plain function, and keeps the one place that
// decides on content types in one place.
type Handler func(w http.ResponseWriter, r *http.Request) (int, string)

func (handler Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	status, body := handler(w, r)

	// The api speaks json, and says so unless a handler has already decided
	// otherwise -- /metrics being the one that does.
	if w.Header().Get("Content-Type") == "" && strings.HasPrefix(r.URL.Path, "/api") {
		w.Header().Set("Content-Type", "application/json")
	}

	w.WriteHeader(status)
	if _, err := io.WriteString(w, body); err != nil {
		log.Printf("Http server : fail to write the response for %s : %s", r.URL.Path, err)
	}
}

// Middleware wraps a handler, in the order they are applied.
type Middleware func(http.Handler) http.Handler

// Chain applies middlewares so the first one listed is the outermost, which is
// the order they are read in.
func Chain(handler http.Handler, middlewares ...Middleware) http.Handler {
	for i := len(middlewares) - 1; i >= 0; i-- {
		handler = middlewares[i](handler)
	}

	return handler
}

// AcceptingTrailingSlashes lets an api path end with a slash.
//
// Martini answered /api/hosts and /api/hosts/ alike. The standard library's
// router, which replaced it, treats them as two patterns and answers 404 to the
// second -- so every script written against the trailing form broke on upgrade,
// silently, since a 404 from a monitoring api reads as "that host is gone"
// rather than as "you spelled the url differently".
//
// The slash is trimmed rather than redirected : a client that does not follow
// redirects would get an empty body and call it a day.
//
// Only under /api, because the static files are served from the root and
// http.FileServer redirects a directory the other way, /assets to /assets/.
// Trimming that back would be a redirect loop.
func AcceptingTrailingSlashes() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := r.URL.Path

			// "/api/" itself included : it is the one every script ends up
			// writing, and the whole tree is what it answers.
			if strings.HasPrefix(path, "/api/") && strings.HasSuffix(path, "/") {
				trimmed := *r.URL
				trimmed.Path = strings.TrimSuffix(path, "/")

				withoutSlash := *r
				withoutSlash.URL = &trimmed
				r = &withoutSlash
			}

			next.ServeHTTP(w, r)
		})
	}
}

// Recovering keeps one panicking handler from taking the process with it.
//
// A monitoring tool going down because one probe result had an unexpected shape
// is the worst possible failure : nobody is watching, and nobody is told.
func Recovering() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if problem := recover(); problem != nil {
					log.Printf("Http server : panic serving %s : %v", r.URL.Path, problem)
					http.Error(w, "Internal server error", http.StatusInternalServerError)
				}
			}()

			next.ServeHTTP(w, r)
		})
	}
}

// Logging writes one line per request, with what was answered.
func Logging() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			started := time.Now()
			recorder := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

			next.ServeHTTP(recorder, r)

			log.Printf("Http server : %s %s %d in %s", r.Method, r.URL.Path, recorder.status,
				time.Since(started).Round(time.Millisecond))
		})
	}
}

// statusRecorder remembers what was answered, which the log line needs and the
// ResponseWriter does not expose.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (recorder *statusRecorder) WriteHeader(status int) {
	recorder.status = status
	recorder.ResponseWriter.WriteHeader(status)
}

// Caller is who made a request, once they have been recognised.
type Caller struct {
	// What they may do. Empty when nothing guards this wigo at all.
	Role string

	// How to name them in a log or a disable record.
	Name string

	// The token they presented and when it expires, zero for any other caller.
	TokenId        int64
	TokenExpiresAt int64

	// Presented nothing, and was served AnonymousRole.
	Anonymous bool
}

// May reports whether the caller holds at least that role.
func (caller Caller) May(role string) bool {
	if role == RoleReadOnly {
		return true
	}

	return caller.Role == RoleOperator
}

type callerKey struct{}

// CallerOf returns who made this request.
//
// An unguarded wigo has no caller, and everything is allowed : that is the
// existing behaviour of an install with no Login set, and turning it into a
// refusal on upgrade would break every one of them.
func CallerOf(r *http.Request) Caller {
	if r == nil {
		return Caller{Role: RoleOperator, Name: "unauthenticated"}
	}

	if caller, ok := r.Context().Value(callerKey{}).(Caller); ok {
		return caller
	}

	return Caller{Role: RoleOperator, Name: "unauthenticated"}
}

// Authenticating recognises the caller, by token or by the shared credential,
// and decides what somebody who presents neither is allowed to do.
//
// A token is looked at first, because it is the one that carries a role. The
// shared credential is kept, and kept as an operator : an upgrade must not lock
// an administrator out of their own install. It is what mints the first token,
// and what you may remove once you have, after setting AnonymousRole : with it
// left empty, a wigo with no credential serves everybody as an operator.
//
// anonymousRole is what a request with no credentials at all gets. RoleNone
// means it gets nothing and is challenged, which is what a wigo with a Login
// set has always done. A read-only anonymous role is the interesting one : the
// dashboard is open to whoever can reach it, and acting on it still needs the
// credential or a token.
func Authenticating(login string, password string, anonymousRole string) Middleware {
	expectedLogin := []byte(login)
	expectedPassword := []byte(password)

	// Nothing to compare against, so nothing a presented password could ever
	// unlock. Without this an open wigo would refuse a client that sends
	// credentials it does not need.
	credentialConfigured := login != "" && password != ""

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {

			if secret := presentedToken(r); secret != "" {
				if token, ok := authenticateToken(secret); ok {
					next.ServeHTTP(w, withCaller(r, Caller{
						Role:           token.Role,
						Name:           fmt.Sprintf("token %q", token.Name),
						TokenId:        token.Id,
						TokenExpiresAt: token.ExpiresAt,
					}))
					return
				}

				// A token that was presented and refused is not an invitation
				// to fall back on the shared credential, nor on being anonymous
				http.Error(w, "Not Authorized", http.StatusUnauthorized)
				return
			}

			givenLogin, givenPassword, given := r.BasicAuth()

			if credentialConfigured && given {
				// Both compared every time, so the answer takes the same time
				// whether the login was wrong, the password was, or both.
				loginOk := subtle.ConstantTimeCompare([]byte(givenLogin), expectedLogin) == 1
				passwordOk := subtle.ConstantTimeCompare([]byte(givenPassword), expectedPassword) == 1

				if loginOk && passwordOk {
					next.ServeHTTP(w, withCaller(r, Caller{Role: RoleOperator, Name: givenLogin}))
					return
				}

				// Somebody tried to say who they were and got it wrong. Quietly
				// serving them as anonymous would hide the typo behind a
				// dashboard that half works.
				challenge(w)
				return
			}

			if anonymousRole == RoleNone || anonymousRole == "" {
				challenge(w)
				return
			}

			next.ServeHTTP(w, withCaller(r, Caller{Role: anonymousRole, Name: "anonymous", Anonymous: true}))
		})
	}
}

func challenge(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", `Basic realm="Authorization Required"`)
	http.Error(w, "Not Authorized", http.StatusUnauthorized)
}

func withCaller(r *http.Request, caller Caller) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), callerKey{}, caller))
}

// presentedToken reads the token out of a request, if there is one.
func presentedToken(r *http.Request) string {
	if header := r.Header.Get("Authorization"); strings.HasPrefix(header, "Bearer ") {
		return strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
	}

	// A browser cannot set a header on a plain navigation, and a token in a
	// query string ends up in access logs, so this is the header only.
	return strings.TrimSpace(r.Header.Get("X-Wigo-Token"))
}

// SecurityHeaders sets the few headers that are worth setting unconditionally.
//
// What this replaces did nothing at all : every branch of it was gated on an
// option, and it was called with none of them set. These three cost nothing,
// need no configuration and are right for an interface that is not meant to be
// framed, sniffed or leaked in a referer.
func SecurityHeaders() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("X-Frame-Options", "DENY")
			w.Header().Set("Referrer-Policy", "same-origin")

			next.ServeHTTP(w, r)
		})
	}
}

// RefusingCrossSiteWrites turns away a write that a page on another site made
// the browser send, cached basic auth credential attached. A request with
// neither Sec-Fetch-Site nor Origin passes : curl, wigocli, a forwarding master.
func RefusingCrossSiteWrites(trustedOrigins []string) Middleware {
	protection := http.NewCrossOriginProtection()

	for _, origin := range trustedOrigins {
		if err := protection.AddTrustedOrigin(origin); err != nil {
			log.Printf("Http server : ignoring TrustedOrigins entry %q : %s", origin, err)
		}
	}

	protection.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.Printf("Http server : refused a cross-site %s %s from origin %q for host %q",
			r.Method, r.URL.Path, r.Header.Get("Origin"), r.Host)
		http.Error(w, "Refused : this write was sent by a page on another site. If it is this wigo's own "+
			"interface behind a proxy that rewrites the Host header, add the address you browse to "+
			"TrustedOrigins in the [Http] section.", http.StatusForbidden)
	}))

	return protection.Handler
}

// Gzip compresses what the client says it can read.
var gzipWriters = sync.Pool{
	New: func() interface{} { return gzip.NewWriter(io.Discard) },
}

func Gzip() Middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
				next.ServeHTTP(w, r)
				return
			}

			// A stream is never compressed : buffering it is exactly what a
			// stream is not. EventSource says what it wants, so nothing here
			// needs to know which path serves one.
			if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
				next.ServeHTTP(w, r)
				return
			}

			writer := gzipWriters.Get().(*gzip.Writer)
			writer.Reset(w)
			defer func() {
				writer.Close()
				gzipWriters.Put(writer)
			}()

			w.Header().Set("Content-Encoding", "gzip")

			// The length of the uncompressed body would be wrong, and a wrong
			// Content-Length is worse than none.
			w.Header().Del("Content-Length")
			w.Header().Add("Vary", "Accept-Encoding")

			next.ServeHTTP(&gzipResponseWriter{ResponseWriter: w, writer: writer}, r)
		})
	}
}

type gzipResponseWriter struct {
	http.ResponseWriter
	writer *gzip.Writer
}

func (w *gzipResponseWriter) Write(data []byte) (int, error) {
	return w.writer.Write(data)
}

// ResolvedAnonymousRole is what a request with no credentials gets on this
// host.
//
// Empty means nothing was configured, and the answer is then whatever this
// install already did : a wigo with no Login has always served everybody as an
// operator, and a wigo with one has always refused everybody without it.
// Neither may change because somebody upgraded.
//
// An unknown value resolves to read only rather than to operator. A typo in the
// setting meant to lock a wigo down must not be what opens it, and the mistake
// shows up immediately as buttons that refuse rather than silently as a
// dashboard anybody can act on.
func ResolvedAnonymousRole(config *HttpConfig) string {
	switch config.AnonymousRole {
	case "":
		if config.Login != "" && config.Password != "" {
			return RoleNone
		}
		return RoleOperator

	case RoleNone, RoleReadOnly, RoleOperator:
		return config.AnonymousRole

	default:
		log.Printf("Http server : unknown AnonymousRole %q, expected %q, %q or %q. "+
			"Treating anonymous callers as read only.",
			config.AnonymousRole, RoleNone, RoleReadOnly, RoleOperator)
		return RoleReadOnly
	}
}

// AllowingHosts refuses an anonymous caller who addressed this wigo by a name
// it was not told about.
//
// A page on another site can point its own name at this wigo (DNS rebinding)
// and then read it as same-origin, with whatever role anonymous callers have.
// The Host header is the one thing that still carries the attacker's name.
// A credential or a token cannot be sent that way, so only anonymous callers
// are checked. IP literals and localhost are always answered : no other site
// can be loaded under those. Empty, or "*", answers every name.
func AllowingHosts(allowed []string) Middleware {
	names := make(map[string]bool)
	var suffixes []string
	for _, entry := range allowed {
		name := normalizedHost(entry)
		if strings.HasPrefix(name, "*.") {
			suffixes = append(suffixes, name[1:])
		} else if name != "" {
			names[name] = true
		}
	}

	var refusedLock sync.Mutex
	refused := make(map[string]bool)

	return func(next http.Handler) http.Handler {
		if len(allowed) == 0 || names["*"] {
			return next
		}

		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host := normalizedHost(r.Host)

			allowedHost := !CallerOf(r).Anonymous || names[host] || host == "localhost" ||
				strings.HasSuffix(host, ".localhost")
			if address, err := netip.ParseAddr(host); err == nil && address.IsValid() {
				allowedHost = true
			}
			for _, suffix := range suffixes {
				allowedHost = allowedHost || strings.HasSuffix(host, suffix)
			}

			if !allowedHost {
				// Once per name, and bounded : the caller chooses the name
				refusedLock.Lock()
				if !refused[host] && len(refused) < 100 {
					refused[host] = true
					log.Printf("Http server : refused anonymous callers addressing this wigo as %q, "+
						"not in AllowedHosts", host)
				}
				refusedLock.Unlock()

				http.Error(w, "This wigo does not answer anonymous callers under the name "+host+
					". Add it to AllowedHosts in the [Http] section, or present a credential.", http.StatusForbidden)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

// normalizedHost is a Host header without its port, its brackets or a final
// dot, in lower case.
func normalizedHost(host string) string {
	if name, _, err := net.SplitHostPort(host); err == nil {
		host = name
	}

	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")

	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// HttpGuarded reports whether a caller presenting nothing is kept from acting,
// that is whether ResolvedAnonymousRole is anything but operator. The token
// routes ask it rather than looking at Login, so they agree with the middleware.
func HttpGuarded(config *HttpConfig) bool {
	switch config.AnonymousRole {
	case "":
		return config.Login != "" && config.Password != ""
	case RoleOperator:
		return false
	default:
		return true
	}
}

// connectedAddress is the address a request came from, for a log or a record.
//
// X-Forwarded-For is whatever the client wrote unless the peer is a proxy the
// administrator listed, so it is read only then, and the proxy is kept next to
// the address it vouches for.
func connectedAddress(r *http.Request, trustedProxies []string) string {
	peer := r.RemoteAddr

	forwarded := strings.Join(r.Header.Values("X-Forwarded-For"), ",")
	if forwarded == "" || !isTrustedProxy(parseAddress(peer), trustedProxies) {
		return peer
	}

	// Each proxy appends to the right, so the client is the rightmost entry
	// that is not itself a trusted proxy.
	entries := strings.Split(forwarded, ",")
	for i := len(entries) - 1; i >= 0; i-- {
		address := parseAddress(strings.TrimSpace(entries[i]))
		if !address.IsValid() {
			return peer
		}
		if !isTrustedProxy(address, trustedProxies) {
			return fmt.Sprintf("%s (proxy %s)", address, peer)
		}
	}

	return peer
}

// parseAddress reads an ip, with or without a port. Invalid when it is neither.
func parseAddress(value string) netip.Addr {
	if addressPort, err := netip.ParseAddrPort(value); err == nil {
		return addressPort.Addr().Unmap()
	}
	if address, err := netip.ParseAddr(value); err == nil {
		return address.Unmap()
	}

	return netip.Addr{}
}

func isTrustedProxy(address netip.Addr, trustedProxies []string) bool {
	if !address.IsValid() {
		return false
	}

	for _, entry := range trustedProxies {
		if prefix, err := netip.ParsePrefix(entry); err == nil && prefix.Contains(address) {
			return true
		}
		if trusted, err := netip.ParseAddr(entry); err == nil && trusted.Unmap() == address {
			return true
		}
	}

	return false
}

// LogAccessWarnings says at startup what in [Http] would not do what its
// administrator thinks.
func LogAccessWarnings(config *HttpConfig) {
	for _, entry := range config.TrustedProxies {
		_, prefixErr := netip.ParsePrefix(entry)
		_, addressErr := netip.ParseAddr(entry)
		if prefixErr != nil && addressErr != nil {
			log.Printf("Http server : ignoring TrustedProxies entry %q, expected an ip or a network", entry)
		}
	}

	if (config.Login == "") != (config.Password == "") {
		log.Printf("Http server : WARNING Login and Password must both be set, only one is. " +
			"The credential is ignored and does not guard anything.")
	}

	if HttpGuarded(config) {
		return
	}

	tokens, err := ApiTokens()
	if err != nil {
		return
	}

	usable := 0
	for _, token := range tokens {
		if token.Usable(time.Now().Unix()) {
			usable++
		}
	}

	if usable > 0 {
		log.Printf("Http server : WARNING %d api tokens are usable, but anonymous callers are operators here, "+
			"so they protect nothing. Set AnonymousRole = \"none\" (or \"readonly\") in the [Http] section "+
			"to require them.", usable)
	}
}

// Where the build puts everything whose name carries a content hash.
const hashedAssetsPrefix = "/assets/"

// StaticFiles serves the built interface, with cache headers that match what
// the build actually produces.
//
// http.FileServer sends Last-Modified and no Cache-Control, which leaves the
// browser to invent a freshness lifetime of its own. That is the worst of both
// worlds here : index.html gets held on to, and the bundle it names is deleted
// by the next build -- vite empties the output directory -- so an upgraded wigo
// serves a blank page to anyone who has not pressed reload twice.
//
// So the two are told apart. index.html is revalidated every time : no-cache
// asks, it does not refetch, and the answer is a 304 the size of a header.
// Anything under assets/ is named after a hash of its own content, so it can
// never change under that name and never needs asking about again.
func StaticFiles(root string) http.Handler {
	files := http.FileServer(http.Dir(root))

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, hashedAssetsPrefix) {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}

		files.ServeHTTP(w, r)
	})
}
