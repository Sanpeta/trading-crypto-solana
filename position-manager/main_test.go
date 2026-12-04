package main

import "testing"

func TestShouldSendSell(t *testing.T) {
	p := &Position{}
	if !shouldSendSell(p, 1000, 30) {
		t.Fatal("first SELL must be sent")
	}
	p.SellPendingSince = 1000
	for _, c := range []struct {
		now  int64
		want bool
	}{
		{1002, false}, // next tick: no duplicate
		{1029, false},
		{1030, true}, // retry after SELL_RETRY_SECONDS
		{1100, true},
	} {
		if got := shouldSendSell(p, c.now, 30); got != c.want {
			t.Errorf("now=%d: got %v, want %v", c.now, got, c.want)
		}
	}
}

func TestDryTag(t *testing.T) {
	if (&Position{DryRun: true}).tag() != "[DRY] " || (&Position{}).tag() != "" {
		t.Fatal("unexpected tag")
	}
}
