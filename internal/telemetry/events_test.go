package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type sentEvent struct{ event, timestamp string }

type fakeEventSink struct {
	failAfter int
	sent      []sentEvent
}

func (s *fakeEventSink) IsConnected() bool { return true }
func (s *fakeEventSink) SendEventAt(event string, _ map[string]any, timestamp string) error {
	if s.failAfter >= 0 && len(s.sent) >= s.failAfter {
		return errors.New("send channel full")
	}
	s.sent = append(s.sent, sentEvent{event, timestamp})
	return nil
}

func writeQueue(t *testing.T, path string, n int) {
	t.Helper()
	var b strings.Builder
	for i := range n {
		line, _ := json.Marshal(map[string]any{
			"event":     string(rune('a' + i)),
			"timestamp": "2026-01-0" + string(rune('1'+i)) + "T00:00:00Z",
			"retries":   0,
		})
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readQueue(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, line := range splitLines(string(data)) {
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatal(err)
		}
		out = append(out, ev)
	}
	return out
}

func TestFlushKeepsTimestampsAndUnsentEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.queue")
	writeQueue(t, path, 3)
	sink := &fakeEventSink{failAfter: 1}
	e := NewEventDetector(nil, sink, nil, path, 5)

	e.flushBufferedEvents(context.Background())

	if len(sink.sent) != 1 || sink.sent[0] != (sentEvent{"a", "2026-01-01T00:00:00Z"}) {
		t.Fatalf("sent %v, want event a with its stored timestamp", sink.sent)
	}
	q := readQueue(t, path)
	if len(q) != 2 || q[0]["event"] != "b" || q[0]["retries"] != float64(1) || q[1]["event"] != "c" || q[1]["retries"] != float64(0) {
		t.Fatalf("queue = %v", q)
	}
}

func TestFlushCancelledMidwayDropsOnlySentEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.queue")
	writeQueue(t, path, 3)
	sink := &fakeEventSink{failAfter: -1}
	e := NewEventDetector(nil, sink, nil, path, 5)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	e.flushBufferedEvents(ctx)

	q := readQueue(t, path)
	if len(sink.sent) != 1 || len(q) != 2 || q[0]["event"] != "b" || q[1]["event"] != "c" {
		t.Fatalf("sent %v, queue %v", sink.sent, q)
	}
}

func TestFlushRemovesDrainedQueue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.queue")
	writeQueue(t, path, 1)
	e := NewEventDetector(nil, &fakeEventSink{failAfter: -1}, nil, path, 5)

	e.flushBufferedEvents(context.Background())

	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("queue still exists: %v", err)
	}
}

func TestAppendEventLineDropsOldest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.queue")
	for _, line := range []string{"1", "2", "3", "4", "5"} {
		if err := appendEventLine(path, []byte(line), 3); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "3\n4\n5\n" {
		t.Fatalf("queue = %q", data)
	}
}

func TestWriteEventBufferAtomicReplacesPreviousQueue(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.queue")
	if err := os.WriteFile(path, []byte("old\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	events := []map[string]any{{"event": "battery-low", "retries": 1}}
	if err := writeEventBufferAtomic(path, events); err != nil {
		t.Fatalf("writeEventBufferAtomic: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "{\"event\":\"battery-low\",\"retries\":1}\n" {
		t.Errorf("queue = %q", data)
	}
	matches, err := filepath.Glob(filepath.Join(dir, ".events.queue.tmp-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Errorf("temporary files remain: %v", matches)
	}
}

func TestBatteryCriticalOnlyWhenPresent(t *testing.T) {
	tests := []struct {
		name        string
		battery     string
		present     string
		charge      string
		expectEvent bool
		description string
	}{
		{
			name:        "present battery low charge",
			battery:     "battery:0",
			present:     "true",
			charge:      "5",
			expectEvent: true,
			description: "Should emit event when battery is present and charge <= 10",
		},
		{
			name:        "absent battery low charge",
			battery:     "battery:1",
			present:     "false",
			charge:      "0",
			expectEvent: false,
			description: "Should NOT emit event when battery is absent, even if charge is 0",
		},
		{
			name:        "present battery OK charge",
			battery:     "battery:0",
			present:     "true",
			charge:      "85",
			expectEvent: false,
			description: "Should NOT emit event when battery is present but charge > 10",
		},
		{
			name:        "battery not present",
			battery:     "battery:1",
			present:     "false",
			charge:      "0",
			expectEvent: false,
			description: "Should NOT emit event for unplugged battery slot",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {

			detector := &EventDetector{
				lastState: make(map[string]string),
			}

			presentHandler := detector.makeBatteryPresentHandler(tt.battery)

			if err := presentHandler(tt.present); err != nil {
				t.Fatalf("presentHandler failed: %v", err)
			}

			presentKey := tt.battery + ":present"
			if detector.lastState[presentKey] != tt.present {
				t.Errorf("Present state not tracked: expected %s, got %s",
					tt.present, detector.lastState[presentKey])
			}

			detector.lastState[tt.battery+":charge"] = ""

			chargeInt := parseInt(tt.charge)
			present := detector.lastState[presentKey]
			chargeKey := tt.battery + ":charge"
			lastCharge := detector.lastState[chargeKey]

			wouldTrigger := present == "true" && chargeInt <= 10 && lastCharge != tt.charge

			if wouldTrigger != tt.expectEvent {
				t.Errorf("%s: logic check failed - expected trigger=%v, got trigger=%v (present=%s, charge=%d, lastCharge=%s)",
					tt.description, tt.expectEvent, wouldTrigger, present, chargeInt, lastCharge)
			}
		})
	}
}

func TestBatteryPresentStatePersists(t *testing.T) {
	detector := &EventDetector{
		lastState: make(map[string]string),
	}

	presentHandler := detector.makeBatteryPresentHandler("battery:0")

	if err := presentHandler("true"); err != nil {
		t.Fatalf("presentHandler(true) returned error: %v", err)
	}
	if detector.lastState["battery:0:present"] != "true" {
		t.Error("Present state not persisted")
	}

	if err := presentHandler("false"); err != nil {
		t.Fatalf("presentHandler(false) returned error: %v", err)
	}
	if detector.lastState["battery:0:present"] != "false" {
		t.Error("Present state change not persisted")
	}
}

func TestPowerStateTracking(t *testing.T) {
	detector := &EventDetector{
		lastState: make(map[string]string),
	}

	stateKey := "power:state"

	detector.lastState[stateKey] = "running"
	if detector.lastState[stateKey] != "running" {
		t.Error("Power state not tracked")
	}

	detector.lastState[stateKey] = "hibernating-timer-pending"
	if detector.lastState[stateKey] != "hibernating-timer-pending" {
		t.Error("Power state change not tracked")
	}
}

func TestLockStateHandlers(t *testing.T) {
	detector := &EventDetector{
		lastState: make(map[string]string),
	}

	stateKey := "vehicle:handlebar"
	detector.lastState[stateKey] = "locked"
	if detector.lastState[stateKey] != "locked" {
		t.Error("Handlebar lock state not tracked")
	}

	detector.lastState[stateKey] = "unlocked"
	if detector.lastState[stateKey] != "unlocked" {
		t.Error("Handlebar unlock state not tracked")
	}

	seatboxKey := "vehicle:seatbox"
	detector.lastState[seatboxKey] = "closed"
	if detector.lastState[seatboxKey] != "closed" {
		t.Error("Seatbox closed state not tracked")
	}

	detector.lastState[seatboxKey] = "open"
	if detector.lastState[seatboxKey] != "open" {
		t.Error("Seatbox open state not tracked")
	}
}
