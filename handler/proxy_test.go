package handler

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bluele/gcache"
	"github.com/gorilla/websocket"
)

func testProxy(t *testing.T, upstream http.HandlerFunc) *httptest.Server {
	backend := httptest.NewServer(upstream)
	t.Cleanup(backend.Close)
	previous := plexClient
	plexClient = NewPlexClient(PlexConfig{BaseUrl: backend.URL, NoRequestLogs: "true"})
	t.Cleanup(func() { plexClient = previous })
	plexClient.users["shared"] = &plexUser{Id: 42}
	server := httptest.NewServer(NewRouter())
	t.Cleanup(server.Close)
	return server
}

func TestConcurrentNotifications(t *testing.T) {
	server := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(headerToken) != "shared" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var upgrader websocket.Upgrader
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		kind, data, err := conn.ReadMessage()
		if err == nil {
			conn.WriteMessage(kind, data)
		}
	})
	url := "ws" + strings.TrimPrefix(server.URL, "http") + "/:/websockets/notifications?X-Plex-Token=shared"
	dialer := websocket.Dialer{HandshakeTimeout: 3 * time.Second}
	var sockets [3]*websocket.Conn
	for i := range sockets {
		conn, resp, err := dialer.Dial(url, nil)
		if err != nil {
			t.Fatalf("socket %d: %v, response %v", i, err, resp)
		}
		defer conn.Close()
		sockets[i] = conn
	}
	for i, conn := range sockets {
		conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if err := conn.WriteMessage(websocket.BinaryMessage, []byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
		_, data, err := conn.ReadMessage()
		if err != nil || len(data) != 1 || data[0] != byte(i) {
			t.Fatalf("socket %d: got %v, %v", i, data, err)
		}
	}
}

func TestProviderOrigins(t *testing.T) {
	server := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get(headerOrigin); origin != "" {
			w.Header().Set(headerAccessControlAllowOrigin, origin)
		}
		io.WriteString(w, "providers")
	})
	// Keep entries alive regardless of scheduling delays between requests.
	plexClient.dynamicCache = gcache.New(10).LRU().Build()
	for _, tc := range []struct{ origin, status string }{
		{"file://", "MISS"},
		{"null", "MISS"},
		{"https://app.plex.tv", "MISS"},
		{"", "MISS"},
		{"file://", "HIT"},
	} {
		origin := tc.origin
		req, err := http.NewRequest(http.MethodGet, server.URL+"/media/providers", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(headerToken, "shared")
		req.Header.Set(headerOrigin, origin)
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if got := resp.Header.Get(headerCacheStatus); got != tc.status {
			t.Fatalf("origin %q: cache status %q, want %q", origin, got, tc.status)
		}
		if err != nil || string(body) != "providers" || resp.Header.Get(headerAccessControlAllowOrigin) != origin || resp.Header.Get(headerVary) != "Origin" {
			t.Fatalf("origin %q: %v, %q, %v", origin, resp.Header, body, err)
		}
	}
}

type accountTransport struct{ t *testing.T }

func (a accountTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	var token, body string
	switch r.URL.String() {
	case "https://plex.tv/api/v2/user":
		token, body = "user", `{"id":42}`
	case "https://plex.tv/api/servers/local/shared_servers":
		token, body = "server", `<MediaContainer/>`
	default:
		return nil, fmt.Errorf("unexpected URL %s", r.URL)
	}
	if r.Header.Get(headerToken) != token || r.Header.Get(headerClientIdentity) == "" || r.Header.Values("X-Plex-Version") != nil || r.Header.Values("X-Plex-Platform-Version") != nil {
		a.t.Errorf("incorrect authentication or version headers on %s", r.URL.Path)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestCloudLookupsOmitVersions(t *testing.T) {
	client := NewPlexClient(PlexConfig{BaseUrl: "http://localhost:32400", Token: "server"})
	transport := client.client.HTTPClient.Transport.(plexAPITransport)
	transport.RoundTripper = accountTransport{t}
	client.client.HTTPClient.Transport = transport
	id := "local"
	client.serverIdentifier = &id
	if client.GetAccountInfo("user").ID != 42 || client.GetSharedServers() == nil {
		t.Fatal("account or share lookup failed")
	}
}
