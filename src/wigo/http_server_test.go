package wigo

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A monitoring tool going down because one handler panicked is the worst
// possible failure : nobody is watching, and nobody is told.
func TestAPanicIsCaught(t *testing.T) {
	handler := Chain(Handler(func(w http.ResponseWriter, r *http.Request) (int, string) {
		panic("something unexpected")
	}), Recovering())

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest("GET", "/api/boom", nil))

	if recorder.Code != 500 {
		t.Errorf("Code = %d, expected 500", recorder.Code)
	}
}

// The api says it speaks json, unless the handler already decided otherwise.
func TestContentTypeIsSetForTheApiOnly(t *testing.T) {
	json := Handler(func(w http.ResponseWriter, r *http.Request) (int, string) { return 200, "{}" })

	recorder := httptest.NewRecorder()
	json.ServeHTTP(recorder, httptest.NewRequest("GET", "/api/probes", nil))
	if got := recorder.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Got %q for an api path", got)
	}

	recorder = httptest.NewRecorder()
	json.ServeHTTP(recorder, httptest.NewRequest("GET", "/index.html", nil))
	if got := recorder.Header().Get("Content-Type"); got == "application/json" {
		t.Errorf("A page is not json")
	}

	// /metrics sets its own and must keep it
	metrics := Handler(func(w http.ResponseWriter, r *http.Request) (int, string) {
		w.Header().Set("Content-Type", "text/plain")
		return 200, "wigo_up 1"
	})
	recorder = httptest.NewRecorder()
	metrics.ServeHTTP(recorder, httptest.NewRequest("GET", "/metrics", nil))
	if got := recorder.Header().Get("Content-Type"); got != "text/plain" {
		t.Errorf("Got %q, expected the handler's own choice to stand", got)
	}
}

// Wrong login, wrong password, or neither : all refused, and the credential is
// the only thing standing in front of an api that can disable probes.
func TestAuthenticatingRefusesEverythingButTheCredential(t *testing.T) {
	handler := Chain(Handler(func(w http.ResponseWriter, r *http.Request) (int, string) {
		return 200, "ok"
	}), Authenticating("germain", "s3cret", RoleNone))

	cases := []struct {
		login, password string
		expected        int
	}{
		{"germain", "s3cret", 200},
		{"germain", "wrong", 401},
		{"wrong", "s3cret", 401},
		{"", "", 401},
		{"germain", "s3cre", 401},
		{"germain", "s3crett", 401},
	}

	for _, test := range cases {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest("GET", "/api/probes", nil)
		if test.login != "" || test.password != "" {
			request.SetBasicAuth(test.login, test.password)
		}

		handler.ServeHTTP(recorder, request)
		if recorder.Code != test.expected {
			t.Errorf("%q/%q got %d, expected %d", test.login, test.password, recorder.Code, test.expected)
		}
	}

	// A request with no Authorization header at all
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest("GET", "/api/probes", nil))
	if recorder.Header().Get("WWW-Authenticate") == "" {
		t.Errorf("A 401 has to say how to authenticate")
	}
}

// Compressed or not, the body has to be the same.
func TestGzipOnlyWhenAsked(t *testing.T) {
	handler := Chain(Handler(func(w http.ResponseWriter, r *http.Request) (int, string) {
		return 200, strings.Repeat("wigo ", 200)
	}), Gzip())

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest("GET", "/api/probes", nil))
	if recorder.Header().Get("Content-Encoding") == "gzip" {
		t.Errorf("Nothing asked for gzip")
	}

	recorder = httptest.NewRecorder()
	request := httptest.NewRequest("GET", "/api/probes", nil)
	request.Header.Set("Accept-Encoding", "gzip")
	handler.ServeHTTP(recorder, request)

	if recorder.Header().Get("Content-Encoding") != "gzip" {
		t.Errorf("It was asked for")
	}
	if recorder.Header().Get("Vary") != "Accept-Encoding" {
		t.Errorf("A cache has to know the answer depends on the header")
	}
	// A Content-Length computed on the uncompressed body would be a lie
	if recorder.Header().Get("Content-Length") != "" {
		t.Errorf("Got a Content-Length alongside a compressed body")
	}
}

func TestSecurityHeaders(t *testing.T) {
	handler := Chain(Handler(func(w http.ResponseWriter, r *http.Request) (int, string) {
		return 200, "ok"
	}), SecurityHeaders())

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest("GET", "/", nil))

	for header, expected := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Referrer-Policy":        "same-origin",
	} {
		if got := recorder.Header().Get(header); got != expected {
			t.Errorf("%s = %q, expected %q", header, got, expected)
		}
	}
}

// The outermost middleware listed has to be the outermost applied, or the
// credential would be checked after the handler has already run.
func TestChainAppliesInReadingOrder(t *testing.T) {
	order := make([]string, 0)

	mark := func(name string) Middleware {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				order = append(order, name)
				next.ServeHTTP(w, r)
			})
		}
	}

	handler := Chain(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		order = append(order, "handler")
	}), mark("first"), mark("second"))

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))

	if strings.Join(order, ",") != "first,second,handler" {
		t.Errorf("Got %v", order)
	}
}

// The role of the caller, as the chain saw them.
func callerServedBy(t *testing.T, middleware Middleware, decorate func(*http.Request)) (int, Caller) {
	t.Helper()

	seen := Caller{}
	handler := Chain(Handler(func(w http.ResponseWriter, r *http.Request) (int, string) {
		seen = CallerOf(r)
		return 200, "ok"
	}), middleware)

	request := httptest.NewRequest("GET", "/api/probes", nil)
	if decorate != nil {
		decorate(request)
	}

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	return recorder.Code, seen
}

// The setting people actually want : the dashboard is open to whoever can reach
// it, and changing anything still needs the credential.
func TestAnonymousCanBeLetInReadOnly(t *testing.T) {
	middleware := Authenticating("germain", "s3cret", RoleReadOnly)

	status, caller := callerServedBy(t, middleware, nil)
	if status != 200 {
		t.Fatalf("Got %d, expected an anonymous caller to be served", status)
	}
	if caller.Role != RoleReadOnly {
		t.Errorf("Got role %q, expected read only", caller.Role)
	}
	if caller.May(RoleOperator) {
		t.Errorf("An anonymous reader must not be able to change anything")
	}

	// And the credential still identifies the administrator
	status, caller = callerServedBy(t, middleware, func(r *http.Request) {
		r.SetBasicAuth("germain", "s3cret")
	})
	if status != 200 || !caller.May(RoleOperator) {
		t.Errorf("Got %d and %+v, expected the credential to still grant operator", status, caller)
	}
}

// Trying to say who you are and getting it wrong is not the same as not saying:
// serving the typo as anonymous would hide it behind a dashboard that half
// works.
func TestAWrongPasswordIsRefusedEvenWhenAnonymousIsWelcome(t *testing.T) {
	status, _ := callerServedBy(t, Authenticating("germain", "s3cret", RoleReadOnly),
		func(r *http.Request) { r.SetBasicAuth("germain", "wrong") })

	if status != 401 {
		t.Errorf("Got %d, expected 401", status)
	}
}

// Nothing to compare against, so nothing a presented password could unlock.
// Refusing it would lock a client out of a wigo that guards nothing.
func TestCredentialsAreIgnoredWhenNoneAreConfigured(t *testing.T) {
	status, caller := callerServedBy(t, Authenticating("", "", RoleReadOnly),
		func(r *http.Request) { r.SetBasicAuth("someone", "anything") })

	if status != 200 || caller.Role != RoleReadOnly {
		t.Errorf("Got %d and %+v, expected an anonymous read only caller", status, caller)
	}
}

// Both historical behaviours, which an upgrade may not change: no Login served
// everybody as an operator, a Login refused everybody without it.
func TestAnUnsetAnonymousRoleKeepsWhatTheInstallDid(t *testing.T) {
	open := &HttpConfig{}
	if role := ResolvedAnonymousRole(open); role != RoleOperator {
		t.Errorf("Got %q, expected a wigo with no Login to stay open as an operator", role)
	}

	guarded := &HttpConfig{Login: "germain", Password: "s3cret"}
	if role := ResolvedAnonymousRole(guarded); role != RoleNone {
		t.Errorf("Got %q, expected a wigo with a Login to keep refusing anonymous callers", role)
	}

	// Half a credential guards nothing, so it cannot be what closes the door
	half := &HttpConfig{Login: "germain"}
	if role := ResolvedAnonymousRole(half); role != RoleOperator {
		t.Errorf("Got %q, expected a login with no password to change nothing", role)
	}
}

// A typo in the setting meant to lock a wigo down must not be what opens it.
func TestAnUnknownAnonymousRoleFallsBackToReadOnly(t *testing.T) {
	config := &HttpConfig{Login: "germain", Password: "s3cret", AnonymousRole: "read-only"}

	if role := ResolvedAnonymousRole(config); role != RoleReadOnly {
		t.Errorf("Got %q, expected read only rather than operator", role)
	}
}

func TestAnonymousRoleIsHonouredWhenSet(t *testing.T) {
	for _, role := range []string{RoleNone, RoleReadOnly, RoleOperator} {
		config := &HttpConfig{AnonymousRole: role}
		if got := ResolvedAnonymousRole(config); got != role {
			t.Errorf("Got %q, expected %q", got, role)
		}
	}
}

// index.html names the bundle, and the next build deletes the bundle it names.
// A browser left to invent its own freshness serves a blank page after an
// upgrade until somebody reloads twice.
func TestTheInterfaceIsRevalidatedAndItsAssetsAreNot(t *testing.T) {
	root := t.TempDir()

	if err := os.WriteFile(filepath.Join(root, "index.html"), []byte("<html></html>"), 0644); err != nil {
		t.Fatalf("Fail to write the index : %s", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "assets"), 0755); err != nil {
		t.Fatalf("Fail to create the assets directory : %s", err)
	}
	if err := os.WriteFile(filepath.Join(root, "assets", "index-abc123.js"), []byte("//"), 0644); err != nil {
		t.Fatalf("Fail to write the bundle : %s", err)
	}

	handler := StaticFiles(root)

	// Not /index.html : http.FileServer redirects that to /, so it is not a
	// path a browser ever asks for.
	cases := map[string]string{
		"/":                       "no-cache",
		"/assets/index-abc123.js": "public, max-age=31536000, immutable",
	}

	for path, expected := range cases {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest("GET", path, nil))

		if recorder.Code != 200 {
			t.Errorf("%s got %d, expected it to be served", path, recorder.Code)
		}
		if got := recorder.Header().Get("Cache-Control"); got != expected {
			t.Errorf("%s got %q, expected %q", path, got, expected)
		}
	}
}

// no-cache means ask, not refetch : the answer to an unchanged index is a 304
// the size of a header, which is the whole point of not saying no-store.
func TestAnUnchangedInterfaceIsAnsweredWithoutItsBody(t *testing.T) {
	root := t.TempDir()

	index := filepath.Join(root, "index.html")
	if err := os.WriteFile(index, []byte("<html></html>"), 0644); err != nil {
		t.Fatalf("Fail to write the index : %s", err)
	}

	info, err := os.Stat(index)
	if err != nil {
		t.Fatalf("Fail to stat the index : %s", err)
	}

	request := httptest.NewRequest("GET", "/", nil)
	request.Header.Set("If-Modified-Since", info.ModTime().UTC().Format(http.TimeFormat))

	recorder := httptest.NewRecorder()
	StaticFiles(root).ServeHTTP(recorder, request)

	if recorder.Code != http.StatusNotModified {
		t.Errorf("Got %d, expected 304", recorder.Code)
	}
	if recorder.Body.Len() != 0 {
		t.Errorf("Got a body of %d bytes with the 304", recorder.Body.Len())
	}
}

// Martini answered /api/hosts and /api/hosts/ alike, so every script written
// against the trailing form would break on upgrade -- and a 404 from a
// monitoring api reads as "that host is gone".
func TestAnApiPathMayEndWithASlash(t *testing.T) {
	var seen string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.URL.Path
	})

	handler := AcceptingTrailingSlashes()(next)

	for asked, expected := range map[string]string{
		"/api/hosts/":     "/api/hosts",
		"/api/hosts/db1/": "/api/hosts/db1",
		"/api/hosts":      "/api/hosts",
		"/api/":           "/api",
		"/api":            "/api",
		"/":               "/",
		"/assets/":        "/assets/",
		"/api/hosts//":    "/api/hosts/",
	} {
		request, err := http.NewRequest("GET", "http://localhost"+asked, nil)
		if err != nil {
			t.Fatalf("Fail to build the request : %s", err)
		}

		handler.ServeHTTP(httptest.NewRecorder(), request)

		if seen != expected {
			t.Errorf("%q reached the router as %q, expected %q", asked, seen, expected)
		}
	}
}

// The request the caller holds must not be mutated : the logging middleware
// wraps this one and reads the path after it has run.
func TestTheOriginalRequestIsLeftAlone(t *testing.T) {
	request, err := http.NewRequest("GET", "http://localhost/api/hosts/", nil)
	if err != nil {
		t.Fatalf("Fail to build the request : %s", err)
	}

	handler := AcceptingTrailingSlashes()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	handler.ServeHTTP(httptest.NewRecorder(), request)

	if request.URL.Path != "/api/hosts/" {
		t.Errorf("The caller's request was rewritten to %q", request.URL.Path)
	}
}

// A page on another site can make the browser send a write, with the cached
// credential attached. It must be refused before it is authenticated, while
// the interface itself, curl, wigocli and a forwarding master keep working.
func TestACrossSiteWriteIsRefusedEvenWithTheCredential(t *testing.T) {
	cases := []struct {
		name     string
		method   string
		host     string
		headers  map[string]string
		trusted  []string
		expected int
	}{
		{"another site over http", "POST", "wigo.example:4000",
			map[string]string{"Origin": "https://other.example"}, nil, 403},
		{"another site over https", "POST", "wigo.example:4000",
			map[string]string{"Origin": "https://other.example", "Sec-Fetch-Site": "cross-site"}, nil, 403},
		{"an opaque origin", "POST", "wigo.example:4000",
			map[string]string{"Origin": "null"}, nil, 403},
		{"no browser at all", "POST", "wigo.example:4000", nil, nil, 200},
		{"the interface over http", "POST", "wigo.example:4000",
			map[string]string{"Origin": "http://wigo.example:4000"}, nil, 200},
		{"the interface over https", "POST", "wigo.example",
			map[string]string{"Origin": "https://wigo.example", "Sec-Fetch-Site": "same-origin"}, nil, 200},
		{"a read from another site", "GET", "wigo.example:4000",
			map[string]string{"Origin": "https://other.example"}, nil, 200},
		{"behind a proxy rewriting Host", "POST", "127.0.0.1:4000",
			map[string]string{"Origin": "http://wigo.example"}, nil, 403},
		{"behind a proxy, origin trusted", "POST", "127.0.0.1:4000",
			map[string]string{"Origin": "http://wigo.example"}, []string{"http://wigo.example"}, 200},
	}

	for _, c := range cases {
		reached := false
		handler := Chain(Handler(func(w http.ResponseWriter, r *http.Request) (int, string) {
			reached = true
			return 200, "silenced"
		}), RefusingCrossSiteWrites(c.trusted), Authenticating("germain", "s3cret", RoleNone))

		request := httptest.NewRequest(c.method, "/api/groups/web/silence?for=8760h", nil)
		request.Host = c.host
		request.SetBasicAuth("germain", "s3cret")
		for key, value := range c.headers {
			request.Header.Set(key, value)
		}

		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)

		if recorder.Code != c.expected {
			t.Errorf("%s : got %d, expected %d", c.name, recorder.Code, c.expected)
		}
		if reached != (c.expected == 200) {
			t.Errorf("%s : handler reached = %v", c.name, reached)
		}
	}
}
