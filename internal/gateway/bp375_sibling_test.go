package gateway

import (
	"context"
	"testing"
	"time"

	"bargainproxy/internal/config"
	"bargainproxy/internal/driver"
	"bargainproxy/internal/ir"
	"bargainproxy/internal/model"
	"bargainproxy/internal/pool"
	"bargainproxy/internal/router"
	"bargainproxy/internal/store"
	"bargainproxy/internal/uperr"
)

func newSiblingGateway(t *testing.T, channel string, accounts []string, fail map[string]uperr.Error, params pool.Params) (*Gateway, *bp311Driver) {
	t.Helper()
	cfg := config.Default()
	cfg.Store = "memory"
	cfg.DataDir = t.TempDir()
	cfg.Models = []config.ModelBinding{{Canonical: "m", Channel: channel, UpstreamModel: "m"}}
	st := store.NewMemory()
	p := pool.New(params, nil, func(a *model.Account) { _ = st.SaveAccount(a) })
	for _, id := range accounts {
		p.Upsert(&model.Account{ID: id, Channel: channel, CredsJSON: []byte(`{}`)})
	}
	drv := &bp311Driver{channel: channel, calls: map[string]int{}, fail: fail}
	return New(cfg, p, router.New(cfg), map[string]driver.Driver{channel: drv}, st), drv
}

// warmToFailingAccount binds "conv-1" to whatever account the pool picks and
// makes that account the one the driver fails, so the test does not depend on
// the scheduler's pick order.
func warmToFailingAccount(t *testing.T, g *Gateway, drv *bp311Driver, channel string, ue uperr.Error) string {
	t.Helper()
	lease, err := g.pool.Acquire(context.Background(), channel, "m", "conv-1")
	if err != nil {
		t.Fatalf("warm-up acquire: %v", err)
	}
	bound := lease.Account.ID
	lease.Release()
	drv.fail = map[string]uperr.Error{bound: ue}
	return bound
}

// BP-375d: a Qoder 406 is a per-account refusal — the sibling account of the
// SAME channel must serve the turn before the request cascades.
func TestBP375SiblingFirstContentBlocked(t *testing.T) {
	g, drv := newSiblingGateway(t, model.ChannelQoder, []string{"a-1", "b-1"}, nil,
		pool.Params{MaxQueueWait: 2 * time.Second})
	bound := warmToFailingAccount(t, g, drv, model.ChannelQoder,
		*uperr.New(uperr.ClassContentBlocked, 406, "qoder: session blocked"))

	res, err := g.Execute(context.Background(), bp311Request(), func(ir.StreamEvent) error { return nil })
	if err != nil {
		t.Fatalf("Execute: %v — the sibling account must serve the turn", err)
	}
	if res.Account.ID == bound {
		t.Fatalf("served by the blocked account %s", bound)
	}
	if drv.calls[bound] != 1 {
		t.Fatalf("blocked account dispatched %d times, want 1", drv.calls[bound])
	}
	if id, ok := g.pool.SessionBinding(model.ChannelQoder, "conv-1"); ok && id == bound {
		t.Fatalf("session stayed bound to the blocked account %s", bound)
	}
}

// BP-375d: Qoder's 10605 queue-busy is also per-account. The channel pause it
// records must not stop THIS request from trying the sibling.
func TestBP375SiblingFirstUpstreamBusy(t *testing.T) {
	g, drv := newSiblingGateway(t, model.ChannelQoder, []string{"a-1", "b-1"}, nil,
		pool.Params{MaxQueueWait: 2 * time.Second, UpstreamBusyCooldown: 45 * time.Second})
	busy := *uperr.New(uperr.ClassUpstreamBusy, 503, "qoder: queued, ask again in 30s")
	busy.ResetAt = time.Now().Add(30 * time.Second) // deep wait: no same-account resend
	bound := warmToFailingAccount(t, g, drv, model.ChannelQoder, busy)

	res, err := g.Execute(context.Background(), bp311Request(), func(ir.StreamEvent) error { return nil })
	if err != nil {
		t.Fatalf("Execute: %v — the sibling account must serve the turn despite the channel pause", err)
	}
	if res.Account.ID == bound {
		t.Fatalf("served by the queued account %s", bound)
	}
	if drv.calls[bound] != 1 {
		t.Fatalf("queued account dispatched %d times, want 1", drv.calls[bound])
	}
}

// The sibling-first rule is Qoder-only on purpose: on the other channels a
// content block is usually the upstream's own surface, and the historical
// contract is to cascade instead of walking the pool.
func TestBP375SiblingFirstIsQoderOnly(t *testing.T) {
	g, drv := newSiblingGateway(t, model.ChannelWorkBuddy, []string{"a-1", "b-1"}, nil,
		pool.Params{MaxQueueWait: 2 * time.Second})
	bound := warmToFailingAccount(t, g, drv, model.ChannelWorkBuddy,
		*uperr.New(uperr.ClassContentBlocked, 403, "workbuddy: content policy"))

	_, err := g.Execute(context.Background(), bp311Request(), func(ir.StreamEvent) error { return nil })
	if err == nil {
		t.Fatal("non-Qoder content_blocked must not rotate to a sibling; it should cascade and fail here")
	}
	if drv.calls[bound] != 1 {
		t.Fatalf("failed account dispatched %d times, want 1", drv.calls[bound])
	}
	for id, n := range drv.calls {
		if id != bound && n > 0 {
			t.Fatalf("sibling %s was dispatched %d times on a non-Qoder channel", id, n)
		}
	}
}
