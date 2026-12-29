package handler

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

func TestConcurrentEventSourceNotifications(t *testing.T) {
	server := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(headerToken) != "shared" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set(headerContentType, "text/event-stream")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "data: hello\n\n")
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
			return
		}
		<-r.Context().Done()
	})
	url := server.URL + "/:/eventsource/notifications?X-Plex-Token=shared"
	var resps [2]*http.Response
	for i := range resps {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatalf("stream %d: %v", i, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("stream %d: status %d, want 200", i, resp.StatusCode)
		}
		line, err := bufio.NewReader(resp.Body).ReadString('\n')
		if err != nil || line != "data: hello\n" {
			t.Fatalf("stream %d: got %q, %v", i, line, err)
		}
		resps[i] = resp
	}
}

func TestForgedUpgradeRespectsTrafficLock(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	server := testProxy(t, func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(entered) })
		select {
		case <-release:
			io.WriteString(w, "sections")
		case <-r.Context().Done():
		}
	})

	type result struct {
		status int
		body   string
		err    error
	}
	firstDone := make(chan result, 1)
	go func() {
		req, err := http.NewRequest(http.MethodGet, server.URL+"/library/sections", nil)
		if err != nil {
			firstDone <- result{err: err}
			return
		}
		req.Header.Set(headerToken, "shared")
		resp, err := server.Client().Do(req)
		if err != nil {
			firstDone <- result{err: err}
			return
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		firstDone <- result{status: resp.StatusCode, body: string(body), err: err}
	}()

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first request did not reach upstream")
	}

	req2, err := http.NewRequest(http.MethodGet, server.URL+"/library/sections", nil)
	if err != nil {
		t.Fatal(err)
	}
	req2.Header.Set(headerToken, "shared")
	req2.Header.Set(headerConnection, "Upgrade")
	req2.Header.Set(headerUpgrade, "websocket")
	resp2, err := server.Client().Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("forged upgrade status %d, want %d", resp2.StatusCode, http.StatusGatewayTimeout)
	}

	close(release)
	res := <-firstDone
	if res.err != nil || res.status != http.StatusOK || res.body != "sections" {
		t.Fatalf("first request: status %d, body %q, err %v", res.status, res.body, res.err)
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
	switch r.URL.String() {
	case "http://localhost:32400/identity":
		if r.Header.Get(headerToken) != "server" || r.Header.Get("X-Plex-Product") == "" || r.Header.Get("X-Plex-Version") == "" {
			a.t.Errorf("non-plex.tv request headers unexpectedly altered: %v", r.Header)
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"MediaContainer":{"machineIdentifier":"local"}}`)),
		}, nil
	case "https://plex.tv/api/v2/user":
		a.checkCloudHeaders(r, "user")
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"id":42}`))}, nil
	case "https://clients.plex.tv/api/v2/user":
		a.checkCloudHeaders(r, "user")
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"id":42}`))}, nil
	case "https://plex.tv/api/servers/local/shared_servers":
		a.checkCloudHeaders(r, "server")
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`<MediaContainer/>`))}, nil
	default:
		return nil, fmt.Errorf("unexpected URL %s", r.URL)
	}
}

func (a accountTransport) checkCloudHeaders(r *http.Request, token string) {
	if r.Header.Get(headerToken) != token || r.Header.Get(headerClientIdentity) != "plexproxy" {
		a.t.Errorf("incorrect authentication headers on %s: %v", r.URL, r.Header)
	}
	for k := range r.Header {
		if strings.HasPrefix(strings.ToLower(k), "x-plex-") &&
			!strings.EqualFold(k, headerToken) &&
			!strings.EqualFold(k, headerClientIdentity) {
			a.t.Errorf("unexpected header %q on %s", k, r.URL)
		}
	}
}

func TestCloudLookupsStripDeviceMetadata(t *testing.T) {
	client := NewPlexClient(PlexConfig{BaseUrl: "http://localhost:32400", Token: "server"})
	transport := client.client.HTTPClient.Transport.(plexAPITransport)
	transport.RoundTripper = accountTransport{t}
	client.client.HTTPClient.Transport = transport
	if id := client.getServerIdentifier(); id != "local" {
		t.Fatalf("server identifier %q, want %q", id, "local")
	}
	if client.GetAccountInfo("user").ID != 42 || client.GetSharedServers() == nil {
		t.Fatal("account or share lookup failed")
	}

	req, err := http.NewRequest(http.MethodGet, "https://clients.plex.tv/api/v2/user", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(headerToken, "user")
	req.Header.Set(headerClientIdentity, "plexproxy")
	req.Header.Set("X-Plex-Product", "Go Plex Client")
	req.Header.Set("X-Plex-Version", "0.0.1")
	req.Header.Set("X-Plex-Platform", "linux")
	req.Header.Set("X-Plex-Platform-Version", "0.0.0")
	req.Header.Set("X-Plex-Device", "linux amd64")
	req.Header.Set("X-Plex-Provides", "")
	resp, err := client.client.HTTPClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
}
