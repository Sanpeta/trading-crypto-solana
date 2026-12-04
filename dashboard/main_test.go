package main

import (
	"encoding/json"
	"testing"
	"time"
)

func TestHubRingBuffer(t *testing.T) {
	h := NewHub(3)
	for i := 0; i < 5; i++ {
		h.Add(Event{Type: "fill", Ts: int64(i), Data: json.RawMessage(`{}`)})
	}
	evs, _ := h.Snapshot()
	if len(evs) != 3 || evs[0].Ts != 2 || evs[2].Ts != 4 {
		t.Fatalf("expected last 3 events (2..4), got %+v", evs)
	}
}

func TestHubBroadcast(t *testing.T) {
	h := NewHub(10)
	c := h.subscribe()
	defer h.unsubscribe(c)
	h.Add(Event{Type: "decision", Data: json.RawMessage(`{"pass":true}`)})
	select {
	case e := <-c:
		if e.Type != "decision" {
			t.Fatalf("got %q", e.Type)
		}
	case <-time.After(time.Second):
		t.Fatal("no broadcast")
	}
}

func TestToEventWrapsPlainStrings(t *testing.T) {
	e := toEvent("decision", "NotJsonMint", time.UnixMilli(5))
	if string(e.Data) != `"NotJsonMint"` || e.Ts != 5 {
		t.Fatalf("got %s / %d", e.Data, e.Ts)
	}
	e = toEvent("fill", `{"mint":"M"}`, time.Now())
	if string(e.Data) != `{"mint":"M"}` {
		t.Fatalf("json payload changed: %s", e.Data)
	}
}

func TestPositionFromHash(t *testing.T) {
	p := positionFromHash("M", map[string]string{
		"amount": "100", "entryUsd": "2.5", "entryTs": "1700000000",
		"peakPnlPct": "0.12", "lastPnlPct": "-0.03", "dryRun": "true",
	})
	if p.Amount != "100" || p.EntryUsd != 2.5 || p.EntryTs != 1700000000 || !p.DryRun {
		t.Fatalf("unexpected: %+v", p)
	}
	if p.LastPnlPct == nil || *p.LastPnlPct != -0.03 {
		t.Fatalf("lastPnlPct: %v", p.LastPnlPct)
	}
	if p.LastUsd != nil {
		t.Fatalf("lastUsd should be nil when missing")
	}
}
