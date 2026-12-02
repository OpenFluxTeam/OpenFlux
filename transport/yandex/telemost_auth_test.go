package yandex

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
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
		if req.Header.Get("Idempotency-Key") != "" {
			t.Fatal("a guest join must not replay a create idempotency key")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"client_configuration":{"media_server_url":"wss://media.example.test"}}`))}, nil
	})}
	if err := tm.getConnectionInfo(); err != nil {
		t.Fatalf("guest join: %v", err)
	}
}

func TestTelemostRejoinsWhenSignalingRejectsParticipant(t *testing.T) {
	hellos := make(chan TelemostHelloData, 2)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		var msg TelemostHello
		if ws.ReadJSON(&msg) != nil {
			return
		}
		select {
		case hellos <- msg.Hello:
		default:
		}
		code, reason := websocket.CloseGoingAway, "done"
		if msg.Hello.Credentials == "old" {
			code, reason = 4000, "TIE-0003"
		}
		_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, reason), time.Now().Add(time.Second))
	}))
	defer media.Close()

	const conference = "https://telemost.yandex.ru/j/existing"
	tm := NewTelemostTransport("", conference, false, transport.DefaultConfig())
	var joins atomic.Int32
	tm.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || !strings.Contains(req.URL.Path, conference) {
			t.Error("rejoin must use the existing conference")
		}
		peer, credentials := "first-peer", "old"
		if joins.Add(1) > 1 {
			peer, credentials = "second-peer", "renewed"
		}
		body, err := json.Marshal(TelemostConnectionResponse{
			RoomID: "room", PeerID: peer, Credentials: credentials,
			ClientConfiguration: map[string]interface{}{"media_server_url": "ws" + strings.TrimPrefix(media.URL, "http")},
		})
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	})}
	if err := tm.Start(); err != nil {
		t.Fatal(err)
	}
	defer tm.Stop()
	for _, peer := range []TelemostHelloData{{ParticipantID: "first-peer", Credentials: "old"}, {ParticipantID: "second-peer", Credentials: "renewed"}} {
		select {
		case got := <-hellos:
			if got.ParticipantID != peer.ParticipantID || got.Credentials != peer.Credentials {
				t.Fatalf("unexpected hello for participant %q", got.ParticipantID)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no hello for participant %q", peer.ParticipantID)
		}
	}
}
