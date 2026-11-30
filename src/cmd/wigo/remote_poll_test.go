package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/root-gg/wigo/src/wigo"
)

func pollFixture(t *testing.T, handler http.HandlerFunc) (*wigo.Wigo, error) {
	t.Helper()

	server := httptest.NewServer(handler)
	defer server.Close()

	req, err := http.NewRequest("GET", server.URL+"/api", nil)
	if err != nil {
		t.Fatal(err)
	}
	client := http.Client{Timeout: time.Second, CheckRedirect: wigo.NoRedirect}

	return fetchRemoteWigo(&client, req, "fixture", 0)
}

func TestPollRefusesAnErrorPage(t *testing.T) {
	_, err := pollFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"Uuid":"u1","Hostname":"h1","LocalHost":{}}`))
	})
	if err == nil {
		t.Errorf("A 500 answer was accepted as the remote's state")
	}
}

func TestPollRefusesAnEmptyObject(t *testing.T) {
	_, err := pollFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{}`))
	})
	if err == nil {
		t.Errorf("{} was accepted as the remote's state")
	}
}

// An oversized answer is a failed poll, and the error quotes a short excerpt.
func TestPollRefusesAnOversizedAnswer(t *testing.T) {
	defer func(previous int) { maxRemoteStateSize = previous }(maxRemoteStateSize)
	maxRemoteStateSize = 1024

	_, err := pollFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(strings.Repeat("A", 4096)))
	})
	if err == nil {
		t.Fatalf("An answer over the ceiling was accepted")
	}
	if len(err.Error()) > 300 {
		t.Errorf("The error is %d bytes long, expected a short line", len(err.Error()))
	}
}

func TestPollQuotesAShortExcerptOfGarbage(t *testing.T) {
	_, err := pollFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(strings.Repeat("A", 4096)))
	})
	if err == nil {
		t.Fatalf("Garbage was accepted")
	}
	if len(err.Error()) > 400 {
		t.Errorf("The error is %d bytes long, expected a short excerpt", len(err.Error()))
	}
}

func TestPollAcceptsAWigo(t *testing.T) {
	remote, err := pollFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"Uuid":"u1","Hostname":"h1","LocalHost":{"Name":"h1"}}`))
	})
	if err != nil || remote.Uuid != "u1" {
		t.Errorf("Got %v, %v, expected the remote's state", remote, err)
	}
}
