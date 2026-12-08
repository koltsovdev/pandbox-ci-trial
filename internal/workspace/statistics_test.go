package workspace

import (
	"testing"
	"time"
)

func TestStatisticsMailboxCoalescesAndYieldsToInventory(t *testing.T) {
	const limit = 110 << 10
	sub := &Subscription{
		manager:         &Manager{cfg: Config{ClientQueueBytes: limit}},
		queue:           make(chan Frame, 8),
		statisticsReady: make(chan struct{}, 1),
	}
	sub.SetStatisticsFrame("statistics.snapshot", []byte("first"), 0)
	sub.SetStatisticsFrame("statistics.snapshot", []byte("latest"), 0)
	frame, err := sub.NextFrame(t.Context())
	if err != nil || string(frame.Payload) != "latest" {
		t.Fatalf("mailbox = %+v, %v", frame, err)
	}
	sub.SetStatisticsFrame("statistics.snapshot", make([]byte, 100<<10), 0)
	if !sub.enqueueLocked(Frame{Type: "resource.upsert", Payload: make([]byte, 16<<10)}, limit) {
		t.Fatal("Statistics backlog closed the inventory queue")
	}
	if frame, err := sub.NextFrame(t.Context()); err != nil || frame.Type != "resource.upsert" {
		t.Fatalf("inventory frame = %+v, %v", frame, err)
	}
	sub.SetStatisticsFrame("statistics.snapshot", []byte("after inventory"), 0)
	if frame, err := sub.NextFrame(t.Context()); err != nil || string(frame.Payload) != "after inventory" {
		t.Fatalf("new statistics frame = %+v, %v", frame, err)
	}
	if sub.closed || sub.queuedBytes != 0 {
		t.Fatal("inventory queue did not stay available")
	}
}

func TestStatisticsHeartbeatPreservesFreshness(t *testing.T) {
	frame := encodeFrame(Message{Type: "heartbeat", FreshForMS: map[string]int64{"runtime": (10 * time.Second).Milliseconds()}})
	advertised := frame.WithStatisticsCapability()
	if string(advertised.Payload) != `{"capabilities":{"statistics":true},"fresh_for_ms":{"runtime":10000},"type":"heartbeat"}` ||
		string(frame.Payload) != `{"fresh_for_ms":{"runtime":10000},"type":"heartbeat"}` {
		t.Fatalf("heartbeat=%s advertised=%s", frame.Payload, advertised.Payload)
	}
}
