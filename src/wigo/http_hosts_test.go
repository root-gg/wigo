package wigo

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A page that rebinds its own name to this wigo reads it as same-origin. With
// AllowedHosts set, an anonymous caller using a name not listed is refused,
// while a credential still works under any name.
func TestAnonymousCallersAreHeldToTheAllowedHosts(t *testing.T) {
	cases := []struct {
		name     string
		allowed  []string
		host     string
		withAuth bool
		expected int
	}{
		{"nothing configured", nil, "attacker.example:4000", false, 200},
		{"a star", []string{"*"}, "attacker.example:4000", false, 200},
		{"a rebound name", []string{"wigo.example.com"}, "attacker.example:4000", false, 403},
		{"the listed name", []string{"wigo.example.com"}, "wigo.example.com:4000", false, 200},
		{"the listed name in capitals, with a final dot", []string{"wigo.example.com"}, "WIGO.example.com.", false, 200},
		{"a wildcard", []string{"*.example.com"}, "db.example.com", false, 200},
		{"a wildcard is not a substring", []string{"*.example.com"}, "evilexample.com", false, 403},
		{"an ip", []string{"wigo.example.com"}, "192.0.2.10:4000", false, 200},
		{"an ipv6", []string{"wigo.example.com"}, "[2001:db8::1]:4000", false, 200},
		{"localhost", []string{"wigo.example.com"}, "localhost:4000", false, 200},
		{"a credential under any name", []string{"wigo.example.com"}, "attacker.example:4000", true, 200},
	}

	for _, c := range cases {
		handler := Chain(Handler(func(w http.ResponseWriter, r *http.Request) (int, string) {
			return 200, "the whole tree"
		}), Authenticating("germain", "s3cret", RoleOperator), AllowingHosts(c.allowed))

		request := httptest.NewRequest("GET", "/api", nil)
		request.Host = c.host
		if c.withAuth {
			request.SetBasicAuth("germain", "s3cret")
		}

		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)

		if recorder.Code != c.expected {
			t.Errorf("%s : got %d, expected %d", c.name, recorder.Code, c.expected)
		}
	}
}
