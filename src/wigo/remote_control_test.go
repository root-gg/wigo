package wigo

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// A remote answering a forwarded call with a redirect must not send this host
// fetching somewhere else.
func TestForwardToRemoteDoesNotFollowRedirects(t *testing.T) {
	setupTestWigo(t, "")

	var reached atomic.Int32
	internal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		w.Write([]byte("internal only"))
	}))
	defer internal.Close()

	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL+"/admin", http.StatusFound)
	}))
	defer remote.Close()

	if err := RegisterRemoteEndpoint("uuid-redirect", remote.URL, "", ""); err != nil {
		t.Fatal(err)
	}
	LocalWigo.RemoteWigos.Set("uuid-redirect", newTestRemoteWigo("uuid-redirect", "redirecting", ""))

	for _, client := range []*http.Client{&remoteControlClient, &remoteRecheckClient} {
		status, _ := forwardToRemoteWith(client, "redirecting", "GET", "/api/probes", nil)
		if status != http.StatusFound {
			t.Errorf("Got status %d, expected the remote's own 302", status)
		}
	}
	if reached.Load() != 0 {
		t.Errorf("The redirect target was fetched %d times", reached.Load())
	}
}

// A polled remote answering with another remote's uuid must not take over
// where that host's calls are forwarded.
func TestRemoteUuidStaysBoundToItsAddress(t *testing.T) {
	setupTestWigo(t, "")

	if err := RegisterRemoteEndpoint("uuid-bound", "http://db-1:4000", "", ""); err != nil {
		t.Fatalf("First sighting refused : %s", err)
	}
	if err := RegisterRemoteEndpoint("uuid-bound", "http://db-1:4000", "", ""); err != nil {
		t.Errorf("The same remote polled again was refused : %s", err)
	}
	if err := RegisterRemoteEndpoint("uuid-bound", "http://web-9:4000", "", ""); err == nil {
		t.Errorf("Another address took over the uuid")
	}
	if endpoint, _ := remoteEndpointFor("uuid-bound"); endpoint.baseUrl != "http://db-1:4000" {
		t.Errorf("Calls now go to %s", endpoint.baseUrl)
	}
}

func TestPolledRemoteCannotTakeAPushClientsUuid(t *testing.T) {
	setupTestWigo(t, "")
	LocalWigo.RemoteWigos.Set("uuid-pushing", newTestRemoteWigo("uuid-pushing", "nat-host", ""))

	if err := RegisterRemoteEndpoint("uuid-pushing", "http://web-9:4000", "", ""); err == nil {
		t.Errorf("A polled remote took the uuid of a push client")
	}
}

// A uuid moved from push to polling is not held back by its restored stand-in
func TestAPolledRemoteMayTakeAPushStandIn(t *testing.T) {
	setupTestWigo(t, "")
	stub := newTestRemoteWigo("uuid-moved", "moved", "")
	stub.stub = true
	LocalWigo.RemoteWigos.Set("uuid-moved", stub)
	t.Cleanup(func() { forgetRemoteEndpoint("uuid-moved") })

	if err := RegisterRemoteEndpoint("uuid-moved", "http://moved:4000", "", ""); err != nil {
		t.Errorf("Refused : %s", err)
	}
}
