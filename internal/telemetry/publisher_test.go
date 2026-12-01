package telemetry

import (
	"errors"
	"testing"

	"github.com/librescoot/uplink-service/internal/timeutil"
)

type fakeSink struct {
	connected bool
	stateErr  error
	states    int
	deltas    int
}

func (s *fakeSink) IsConnected() bool { return s.connected }
func (s *fakeSink) SendState(map[string]any) error {
	s.states++
	return s.stateErr
}
func (s *fakeSink) SendTelemetryDelta(map[string]any, []string) error {
	s.deltas++
	return nil
}

type fakeBuffer struct{ added int }

func (b *fakeBuffer) Add(map[string]any, string) { b.added++ }

func snapshotWith(state string) map[string]any {
	return map[string]any{"vehicle": map[string]any{"state": state}}
}

func TestPublishBuffersWhileDisconnected(t *testing.T) {
	sink := &fakeSink{}
	buf := &fakeBuffer{}
	p := NewPublisher(nil, sink, timeutil.NewClock(), buf)

	for range 3 {
		if err := p.Publish(snapshotWith("parked"), false); err != nil {
			t.Fatal(err)
		}
	}
	if buf.added != 3 || sink.states != 0 {
		t.Fatalf("buffered %d, sent %d; want 3 buffered, 0 sent", buf.added, sink.states)
	}

	sink.connected = true
	if err := p.Publish(snapshotWith("parked"), false); err != nil {
		t.Fatal(err)
	}
	if sink.states != 1 || sink.deltas != 0 {
		t.Fatalf("reconnect sent %d states, %d deltas; want a full state", sink.states, sink.deltas)
	}
}

func TestPublishBuffersFailedFullState(t *testing.T) {
	sink := &fakeSink{connected: true, stateErr: errors.New("send channel full")}
	buf := &fakeBuffer{}
	p := NewPublisher(nil, sink, timeutil.NewClock(), buf)

	if err := p.Publish(snapshotWith("parked"), false); err == nil {
		t.Fatal("expected send error")
	}
	if buf.added != 1 {
		t.Fatalf("buffered %d, want 1", buf.added)
	}

	sink.stateErr = nil
	if err := p.Publish(snapshotWith("parked"), false); err != nil {
		t.Fatal(err)
	}
	if sink.states != 2 || sink.deltas != 0 {
		t.Fatalf("sent %d states, %d deltas; want a second full state", sink.states, sink.deltas)
	}
}
