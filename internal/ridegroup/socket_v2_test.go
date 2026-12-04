package ridegroup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"github.com/alicebob/miniredis/v2"
	"github.com/gorilla/websocket"
	"github.com/librescoot/uplink-service/internal/config"
	"github.com/librescoot/uplink-service/internal/connection"
	redis "github.com/redis/go-redis/v9"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"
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

// gatedConn parks every HGET write until the test releases it, so the test
// decides what is already queued on the subscription when recovery drains it.
type gatedConn struct {
	net.Conn
	entered, release chan struct{}
}

func (c gatedConn) Write(b []byte) (int, error) {
	if bytes.Contains(bytes.ToLower(b), []byte("hget")) {
		c.entered <- struct{}{}
		<-c.release
	}
	return c.Conn.Write(b)
}

// A probe answer that reaches the subscription while recovery is still
// re-reading settings must reach the journal state, not be drained.
func TestV2RecoveryKeepsProbeAnswerReceivedDuringRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := miniredis.RunT(t)
		store.Server().Close()
		entered, release := make(chan struct{}), make(chan struct{})
		dial := func(gated bool) *redis.Client {
			return redis.NewClient(&redis.Options{Dialer: func(context.Context, string, string) (net.Conn, error) {
				client, server := net.Pipe()
				store.Server().ServeConn(server)
				if gated {
					return gatedConn{client, entered, release}, nil
				}
				return client, nil
			}})
		}
		adapterRedis, sideRedis := dial(true), dial(false)
		defer adapterRedis.Close()
		defer sideRedis.Close()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		controls := sideRedis.Subscribe(ctx, controlChannel)
		defer controls.Close()
		if _, err := controls.Receive(ctx); err != nil {
			t.Fatal(err)
		}
		adapter, err := NewAdapter(ctx, Config{Enabled: true, Identifier: "local-test", ProtocolVersion: 2}, adapterRedis)
		if err != nil {
			t.Fatal(err)
		}
		adapter.OnConnected(&mqttFake{connected: true})
		adapter.Start()
		defer adapter.Stop()

		// First settings read: queue a settings change so recovery reads again.
		<-entered
		if err = sideRedis.Publish(ctx, settingsChannel, "ride-group.blocked").Err(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		release <- struct{}{}

		var probe LocalStopProbeV2
		for {
			message, err := controls.ReceiveMessage(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if probe, err = ParseLocalStopProbeV2([]byte(message.Payload)); err == nil {
				break
			}
		}
		// Second settings read: the probe answer is queued before recovery ends.
		<-entered
		answer, _ := json.Marshal(LocalStopV2{Version: 2, Type: v2LocalStopType, JournalRevision: 1, Phase: "idle", Challenge: probe.Challenge})
		if err = sideRedis.Publish(ctx, activityChannel, answer).Err(); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		release <- struct{}{}
		// Without the answer no new probe is admitted before the 10 s expiry.
		waitFor(t, func() bool { adapter.mu.Lock(); defer adapter.mu.Unlock(); return adapter.journalReady })
	})
}

// The websocket and Redis connections run over net.Pipe inside a synctest
// bubble, so live-frame expiry, publish timeouts and the activity rate limit
// follow the fake clock instead of host scheduling.
func TestV2ActualSocketAdapterJournalGPSAndDisconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := miniredis.RunT(t)
		// Only in-memory connections remain, whose blocking the bubble can see.
		store.Server().Close()
		frames := make(chan []byte, 64)
		sockets := make(chan *websocket.Conn, 1)
		serve := func(server net.Conn) {
			br := bufio.NewReader(server)
			request, err := http.ReadRequest(br)
			if err != nil {
				_ = server.Close()
				return
			}
			socket, err := (&websocket.Upgrader{}).Upgrade(hijackedPipe{httptest.NewRecorder(), server, br}, request, nil)
			if err != nil {
				_ = server.Close()
				return
			}
			defer socket.Close()
			if _, _, err = socket.ReadMessage(); err != nil {
				return
			}
			_ = socket.WriteJSON(map[string]string{"type": "auth_response", "status": "success"})
			sockets <- socket
			for {
				_, body, err := socket.ReadMessage()
				if err != nil {
					return
				}
				frames <- body
			}
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		redisClient := redis.NewClient(&redis.Options{Dialer: func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			store.Server().ServeConn(server)
			return client, nil
		}})
		defer redisClient.Close()
		r := testRedis{client: redisClient}
		controls := r.client.Subscribe(ctx, controlChannel)
		defer controls.Close()
		if _, err := controls.Receive(ctx); err != nil {
			t.Fatal(err)
		}
		adapter, err := NewAdapter(ctx, Config{Enabled: true, Identifier: "local-test", ProtocolVersion: 2}, r.client)
		if err != nil {
			t.Fatal(err)
		}
		adapter.Start()
		defer adapter.Stop()
		manager := connection.NewManager(&config.Config{Uplink: config.UplinkConfig{ServerURL: "ws://uplink.test", KeepaliveInterval: "1h", ReconnectMaxDelay: "1s"}}, "test")
		manager.NetDial = func(context.Context, string, string) (net.Conn, error) {
			client, server := net.Pipe()
			go serve(server)
			return client, nil
		}
		var client *connection.LiveClient
		manager.StatusCallback = func(up bool) {
			if up {
				client = manager.LiveClient()
				adapter.OnConnected(client)
			} else {
				adapter.OnDisconnected(client)
			}
		}
		if err = manager.Start(ctx); err != nil {
			t.Fatal(err)
		}
		receive := func(kind string) []byte {
			t.Helper()
			for {
				select {
				case body := <-frames:
					var header struct {
						Type string `json:"type"`
					}
					_ = json.Unmarshal(body, &header)
					if header.Type == kind {
						return body
					}
				case <-time.After(3 * time.Second):
					t.Fatalf("socket did not emit %s", kind)
					return nil
				}
			}
		}
		hello, err := ParseHelloV2(receive(v2HelloType))
		if err != nil {
			t.Fatal(err)
		}
		timeout, stop := context.WithTimeout(ctx, 3*time.Second)
		defer stop()
		var probe LocalStopProbeV2
		for {
			message, err := controls.ReceiveMessage(timeout)
			if err != nil {
				t.Fatal(err)
			}
			if value, err := ParseLocalStopProbeV2([]byte(message.Payload)); err == nil {
				probe = value
				break
			}
		}
		if probe.Adapter != "uplink" {
			t.Fatal("wrong adapter probe")
		}
		publish := func(value any) {
			t.Helper()
			data, err := json.Marshal(value)
			if err != nil {
				t.Fatal(err)
			}
			if err = r.client.Publish(ctx, activityChannel, data).Err(); err != nil {
				t.Fatal(err)
			}
		}
		publish(LocalStopV2{Version: 2, Type: v2LocalStopType, JournalRevision: 1, Phase: "idle", Challenge: probe.Challenge})
		waitFor(t, func() bool { adapter.mu.Lock(); defer adapter.mu.Unlock(); return adapter.journalReady })
		activity := ActivityV2{Version: 2, Type: v2ActivityType, BootNonce: testBoot, Sequence: 1, Active: true, Challenge: testChallenge}
		publish(activity)
		receive(v2ActivityType)
		grant := v2Grant(t)
		grant.ConnectionNonce = hello.ConnectionNonce
		grant.ServerTimeMS = time.Now().UnixMilli()
		socket := <-sockets
		if err = socket.WriteJSON(grant); err != nil {
			t.Fatal(err)
		}
		waitFor(t, func() bool { adapter.mu.Lock(); defer adapter.mu.Unlock(); return adapter.grantV2 != nil })
		time.Sleep(time.Second)
		activity.Sequence = 2
		activity.SessionID = strPtr(testSession)
		activity.MemberID = strPtr(testMember)
		activity.Challenge = "00000000-0000-4000-8000-000000000023"
		publish(activity)
		receive(v2ActivityType)
		captured := time.Now().UTC()
		data, _ := json.Marshal(testGPSFix("52.0", "13.0", captured, 3))
		if err = r.client.Publish(ctx, gpsChannel, data).Err(); err != nil {
			t.Fatal(err)
		}
		position, err := ParsePositionV2(receive(v2PositionType))
		if err != nil {
			t.Fatal(err)
		}
		if position.CapturedAtMS != captured.UnixMilli() {
			t.Fatal("source timestamp mismatch")
		}
		// The fake clock stands still; advance it so the invalid fix is not
		// rejected as coming from the future.
		time.Sleep(time.Millisecond)
		invalid := testGPSFix("52.0", "13.0", captured.Add(time.Millisecond), 3)
		invalid.Active = false
		data, _ = json.Marshal(invalid)
		_ = r.client.Publish(ctx, gpsChannel, data).Err()
		status, err := ParseSourceStatusV2(receive(v2SourceStatusType))
		if err != nil || status.State != "no_fix" {
			t.Fatal("source did not close on no-fix", err)
		}
		cancel()
		waitFor(t, func() bool { adapter.mu.Lock(); defer adapter.mu.Unlock(); return adapter.grantV2 == nil })
	})
}
