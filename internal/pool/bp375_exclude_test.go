package pool

import (
	"context"
	"testing"
	"time"

	"bargainproxy/internal/model"
	"bargainproxy/internal/uperr"
)

// BP-375d: a sibling-account retry excludes the accounts this request already
// paid for. The sticky binding sitting on an excluded account must be dropped,
// or the pool would hand the same account back forever.
func TestBP375AcquireExcludingSkipsTriedAccount(t *testing.T) {
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	p := New(Params{Now: fixedNow(now)}, map[string]int{model.ChannelQoder: 2}, nil)
	p.Upsert(mkAccount("a-1", model.ChannelQoder))
	p.Upsert(mkAccount("b-1", model.ChannelQoder))

	lease, err := p.Acquire(context.Background(), model.ChannelQoder, "m", "conv-1")
	if err != nil {
		t.Fatalf("warm-up acquire: %v", err)
	}
	bound := lease.Account.ID
	lease.Release()

	next, err := p.AcquireExcluding(context.Background(), model.ChannelQoder, "m", "conv-1",
		map[string]bool{bound: true}, false)
	if err != nil {
		t.Fatalf("acquire excluding %s: %v", bound, err)
	}
	if next.Account.ID == bound {
		t.Fatalf("excluded account %s was handed back", bound)
	}
	next.Release()

	if id, ok := p.SessionBinding(model.ChannelQoder, "conv-1"); !ok || id == bound {
		t.Fatalf("session binding = %q, ok=%v; want rebound off %s", id, ok, bound)
	}
}

// BP-375d: the channel+model pause an upstream queue-full records is for
// FOLLOW-UP requests. The same request's sibling attempt must bypass it, or
// the pause would block the only account that can still serve the turn.
func TestBP375AcquireExcludingBypassesChannelBusy(t *testing.T) {
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	p := New(Params{Now: fixedNow(now), UpstreamBusyCooldown: 45 * time.Second},
		map[string]int{model.ChannelQoder: 2}, nil)
	a := mkAccount("a-1", model.ChannelQoder)
	b := mkAccount("b-1", model.ChannelQoder)
	p.Upsert(a)
	p.Upsert(b)

	// Record a queue-full pause on the channel+model, as ApplyResult does.
	p.ApplyResult(a, "m", &uperr.Error{Class: uperr.ClassUpstreamBusy, Model: "m"})

	if _, err := p.Acquire(context.Background(), model.ChannelQoder, "m", ""); err == nil {
		t.Fatal("a follow-up request must still be refused by the channel pause")
	}

	lease, err := p.AcquireExcluding(context.Background(), model.ChannelQoder, "m", "",
		map[string]bool{a.ID: true}, true)
	if err != nil {
		t.Fatalf("sibling retry with allowChannelBusy: %v", err)
	}
	if lease.Account.ID != b.ID {
		t.Fatalf("sibling retry got %s, want %s", lease.Account.ID, b.ID)
	}
	lease.Release()
}
