// 2026-12-09 上游巡检（qoder2api-hub 27a3ca4a）：每日积分只认
// benefit.kind ""/CREDITS，且每一张可领的都 claim。旧实现不判 kind、单变量
// 只保留最后一张，可能把兑换券当积分领，也可能漏领。
package qoder

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"bargainproxy/internal/config"
)

func TestScan1209CampaignsFilterKindAndClaimEach(t *testing.T) {
	var mu sync.Mutex
	claimed := map[string]int{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/daily-check-in/status"):
			fmt.Fprint(w, `{"status":"DISABLED"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns") && r.Method == http.MethodGet:
			fmt.Fprint(w, `{"campaigns":[
				{"id":"c1","actionType":"CLAIM_BENEFIT","claimStatus":"CLAIMABLE","benefit":{"amount":100,"kind":"CREDITS"}},
				{"id":"c2","actionType":"CLAIM_BENEFIT","claimStatus":"CLAIMABLE","benefit":{"amount":50,"kind":""}},
				{"id":"c3","actionType":"CLAIM_BENEFIT","claimStatus":"CLAIMABLE","benefit":{"amount":500,"kind":"COUPON"}}
			]}`)
		case strings.Contains(r.URL.Path, "/campaigns/") && strings.HasSuffix(r.URL.Path, "/claim"):
			parts := strings.Split(strings.TrimSuffix(r.URL.Path, "/claim"), "/")
			id := parts[len(parts)-1]
			mu.Lock()
			claimed[id]++
			mu.Unlock()
			fmt.Fprintf(w, `{"status":"CLAIMED","benefit":{"amount":%d,"kind":"CREDITS"}}`, map[string]int{"c1": 100, "c2": 50, "c3": 500}[id])
		case strings.HasSuffix(r.URL.Path, "/jobToken/exchange"):
			fmt.Fprintf(w, `{"token":"bearer-%d","expires_in":7200}`, time.Now().Unix())
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	defer srv.Close()

	d := New(config.QoderSettings{GatewayBase: srv.URL, OpenBase: srv.URL}, nil)
	checkedIn, credits, enable, err := d.Checkin(context.Background(), testQoderAccount(t))
	if err != nil {
		t.Fatalf("checkin: %v", err)
	}
	if checkedIn {
		t.Fatal("a fresh claim reports checkedIn=false so the ledger books the reward")
	}
	if !enable {
		t.Fatal("a landed claim settles the day (enable=true)")
	}
	if credits != 150 {
		t.Fatalf("credits = %d, want 150 (both CREDITS rows claimed)", credits)
	}
	mu.Lock()
	defer mu.Unlock()
	if claimed["c3"] != 0 {
		t.Fatalf("a COUPON row must not be claimed as daily credits: %v", claimed)
	}
	if claimed["c1"] != 1 || claimed["c2"] != 1 {
		t.Fatalf("each claimable row must be claimed exactly once: %v", claimed)
	}
}

// When only a coupon exists, the day has NO daily share. This harness uses the
// derived device identity, so the answer is the retryable "identity might be
// the reason" one — what matters here is that the coupon is NEVER claimed as
// if it paid the daily credits.
func TestScan1209CouponOnlyIsNeverClaimed(t *testing.T) {
	claims := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/daily-check-in/status"):
			fmt.Fprint(w, `{"status":"DISABLED"}`)
		case strings.HasSuffix(r.URL.Path, "/campaigns") && r.Method == http.MethodGet:
			fmt.Fprint(w, `{"campaigns":[{"id":"x","actionType":"CLAIM_BENEFIT","claimStatus":"CLAIMABLE","benefit":{"amount":500,"kind":"COUPON"}}]}`)
		case strings.Contains(r.URL.Path, "/claim"):
			claims++
			fmt.Fprint(w, `{"status":"CLAIMED","benefit":{"amount":500,"kind":"COUPON"}}`)
		case strings.HasSuffix(r.URL.Path, "/jobToken/exchange"):
			fmt.Fprintf(w, `{"token":"bearer-%d","expires_in":7200}`, time.Now().Unix())
		default:
			fmt.Fprint(w, `{}`)
		}
	}))
	defer srv.Close()

	d := New(config.QoderSettings{GatewayBase: srv.URL, OpenBase: srv.URL}, nil)
	_, credits, _, err := d.Checkin(context.Background(), testQoderAccount(t))
	if claims != 0 {
		t.Fatalf("a COUPON-only document must not be claimed (%d claims)", claims)
	}
	if credits != 0 {
		t.Fatalf("credits = %d, want 0", credits)
	}
	if err == nil {
		t.Fatal("coupon-only is not a settled daily answer; the identity-retryable error is expected in this harness")
	}
	if _, retryable := err.(*campaignRetryableError); !retryable {
		t.Fatalf("err = %v, want the retryable identity error", err)
	}
}
