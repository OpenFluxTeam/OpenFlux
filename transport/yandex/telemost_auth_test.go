package yandex

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

func TestTelemostCreateAuthenticatesWithSessionCookies(t *testing.T) {
	cookies := "Session_id=opaque-session-credential; sessionid2=second-credential"
	tm := NewTelemostTransport(cookies, "", true, transport.DefaultConfig())
	tm.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.Header.Get("Cookie") != cookies {
			t.Fatal("conference creation must authenticate with the supplied cookies")
		}
		if req.Header.Get("X-Uid") != "" {
			// the live api returns UnauthorizedError when the session credential is incorrectly passed as an account uid
			return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader(`{"error":"UnauthorizedError"}`)), Header: make(http.Header)}, nil
		}
		return &http.Response{StatusCode: http.StatusCreated, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{
			"uri":"https://telemost.yandex.ru/j/test-conference",
			"room_id":"room", "peer_id":"peer", "credentials":"test-credentials",
			"client_configuration":{"media_server_url":"wss://media.example.test"}
		}`))}, nil
	})}
	if err := tm.getConnectionInfo(); err != nil {
		t.Fatalf("create conference: %v", err)
	}
	if tm.conferenceURL != "https://telemost.yandex.ru/j/test-conference" {
		t.Fatal("the created conference URL was not retained for reconnect")
	}
}

func TestTelemostExistingConferenceJoinsAsGuest(t *testing.T) {
	tm := NewTelemostTransport("Session_id=unused-account-session", "https://telemost.yandex.ru/j/existing", false, transport.DefaultConfig())
	tm.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.Header.Get("Cookie") != "" || req.Header.Get("X-Uid") != "" {
			t.Fatal("joining an existing conference must remain a guest request")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"client_configuration":{"media_server_url":"wss://media.example.test"}}`))}, nil
	})}
	if err := tm.getConnectionInfo(); err != nil {
		t.Fatalf("guest join: %v", err)
	}
}
