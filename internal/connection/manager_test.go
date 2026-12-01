package connection

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/librescoot/uplink-service/internal/config"
)

// startServer authenticates every client, then hands the socket to serve.
func startServer(t *testing.T, serve func(*websocket.Conn)) *config.Config {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		if _, _, err := c.ReadMessage(); err != nil {
			return
		}
		resp, _ := json.Marshal(map[string]any{"type": "auth_response", "status": "success"})
		if err := c.WriteMessage(websocket.TextMessage, resp); err != nil {
			return
		}
		serve(c)
	}))
	t.Cleanup(server.Close)
	return &config.Config{Uplink: config.UplinkConfig{
		ServerURL:         "ws" + strings.TrimPrefix(server.URL, "http"),
		KeepaliveInterval: "20ms",
		ReconnectMaxDelay: "1h",
	}}
}

func startManager(t *testing.T, cfg *config.Config) chan bool {
	t.Helper()
	status := make(chan bool, 16)
	m := NewManager(cfg, "test")
	m.StatusCallback = func(connected bool) { status <- connected }
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case connected := <-status:
		if !connected {
			t.Fatal("first status was disconnected")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("never connected")
	}
	return status
}

func TestReadDeadlineDropsSilentServer(t *testing.T) {
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	// Not reading means pings are never answered.
	status := startManager(t, startServer(t, func(*websocket.Conn) { <-hold }))

	select {
	case connected := <-status:
		if connected {
			t.Fatal("expected disconnect")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("silent server was never dropped")
	}
}

func TestPongsKeepQuietConnectionAlive(t *testing.T) {
	keepalives := make(chan struct{}, 64)
	status := startManager(t, startServer(t, func(c *websocket.Conn) {
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
			keepalives <- struct{}{}
		}
	}))

	// Ten keepalive rounds span five read timeouts.
	for range 10 {
		select {
		case <-keepalives:
		case connected := <-status:
			t.Fatalf("status changed to %t while pongs were flowing", connected)
		case <-time.After(5 * time.Second):
			t.Fatal("keepalives stopped")
		}
	}
}
