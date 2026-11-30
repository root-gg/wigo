package wigo

import (
	"net/http/httptest"
	"testing"
)

// The address recorded for a write is the one that connected. X-Forwarded-For
// is believed only from a proxy the administrator listed.
func TestTheForwardedAddressIsBelievedOnlyFromATrustedProxy(t *testing.T) {
	setupTestWigo(t, "databases")

	cases := []struct {
		name      string
		peer      string
		forwarded []string
		trusted   []string
		expected  string
	}{
		{"no header", "198.51.100.9:5000", nil, nil, "198.51.100.9:5000"},
		{"untrusted peer", "198.51.100.9:5000", []string{"10.0.0.5 (on-call laptop)"}, nil, "198.51.100.9:5000"},
		{"untrusted peer, valid ip", "198.51.100.9:5000", []string{"10.0.0.5"}, []string{"127.0.0.1"}, "198.51.100.9:5000"},
		{"trusted proxy", "127.0.0.1:5000", []string{"203.0.113.7"}, []string{"127.0.0.1"},
			"203.0.113.7 (proxy 127.0.0.1:5000)"},
		{"trusted network, client spoofing a hop", "10.1.2.3:5000", []string{"6.6.6.6, 203.0.113.7"}, []string{"10.0.0.0/8"},
			"203.0.113.7 (proxy 10.1.2.3:5000)"},
		{"two trusted proxies", "10.1.2.3:5000", []string{"203.0.113.7", "10.9.9.9"}, []string{"10.0.0.0/8"},
			"203.0.113.7 (proxy 10.1.2.3:5000)"},
		{"trusted proxy passing on junk", "127.0.0.1:5000", []string{"10.0.0.5 (on-call laptop)"}, []string{"127.0.0.1"},
			"127.0.0.1:5000"},
	}

	for _, c := range cases {
		LocalWigo.config.Http.TrustedProxies = c.trusted

		request := httptest.NewRequest("POST", "/api/hosts/web1/silence", nil)
		request.RemoteAddr = c.peer
		for _, value := range c.forwarded {
			request.Header.Add("X-Forwarded-For", value)
		}

		if got := httpAuthor(request, ""); got != c.expected {
			t.Errorf("%s : got %q, expected %q", c.name, got, c.expected)
		}
	}
}
