package connection

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/librescoot/uplink-service/internal/config"
)

// hijackedPipe hands the server end of an in-memory pipe to the upgrader.
type hijackedPipe struct {
	http.ResponseWriter
	conn net.Conn
	br   *bufio.Reader
}

func (h hijackedPipe) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return h.conn, bufio.NewReadWriter(h.br, bufio.NewWriter(h.conn)), nil
}

// startServer authenticates every client, then hands the socket to serve. It
// returns a manager that dials it over net.Pipe, so inside a synctest bubble
// all socket deadlines and keepalive timers run on the fake clock.
func startServer(t *testing.T, serve func(*websocket.Conn)) *Manager {
	t.Helper()
	handle := func(server net.Conn) {
		br := bufio.NewReader(server)
		r, err := http.ReadRequest(br)
		if err != nil {
			_ = server.Close()
			return
		}
		c, err := (&websocket.Upgrader{}).Upgrade(hijackedPipe{httptest.NewRecorder(), server, br}, r, nil)
		if err != nil {
			_ = server.Close()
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
	}
	m := NewManager(&config.Config{Uplink: config.UplinkConfig{
		ServerURL:         "ws://uplink.test",
		KeepaliveInterval: "20ms",
		ReconnectMaxDelay: "1h",
	}}, "test")
	m.NetDial = func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go handle(server)
		return client, nil
	}
	return m
}

func startManager(t *testing.T, m *Manager) chan bool {
	t.Helper()
	status := make(chan bool, 16)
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
	synctest.Test(t, func(t *testing.T) {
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
	})
}

func TestPongsKeepQuietConnectionAlive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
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
	})
}

func TestWriteFailureDropsConnection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold := make(chan struct{})
		t.Cleanup(func() { close(hold) })
		// The server keeps talking but stops reading, so the client's next
		// write times out while its read side stays healthy.
		m := startServer(t, func(c *websocket.Conn) {
			for {
				select {
				case <-hold:
					return
				case <-time.After(time.Second):
				}
				if c.WriteMessage(websocket.TextMessage, []byte(`{"type":"keepalive"}`)) != nil {
					return
				}
			}
		})
		m.config.Uplink.KeepaliveInterval = "1h"
		status := startManager(t, m)
		if err := m.SendState(map[string]any{"probe": 1}); err != nil {
			t.Fatal(err)
		}

		select {
		case connected := <-status:
			if connected {
				t.Fatal("expected disconnect")
			}
		case <-time.After(time.Minute):
			t.Fatal("connection kept after its writer failed")
		}
	})
}
