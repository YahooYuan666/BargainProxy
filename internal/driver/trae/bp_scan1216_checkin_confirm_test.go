// 2026-12-16 上游巡检 P2-10（trae2api-hub c53f13c2 #31）：claim 回 code 0 但
// 状态页还没翻转时，等一次（默认 20s）再 claim 一次 —— 同出口短时间重复
// claim 可能被静默丢弃/状态滞后；两次仍未入账才如实报 9101。
package trae

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestScan1216CheckinConfirmReclaimLands(t *testing.T) {
	oldDelay := checkinConfirmDelay
	checkinConfirmDelay = 0
	t.Cleanup(func() { checkinConfirmDelay = oldDelay })

	claims := 0
	landed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/checkin_credits/status"):
			fmt.Fprintf(w, `{"checked_in":%v,"credits":%d,"enable":true}`, landed, map[bool]int{true: 200, false: 100}[landed])
		case strings.HasSuffix(r.URL.Path, "/checkin_credits/claim"):
			claims++
			if claims >= 2 {
				landed = true // only the confirm re-claim registers
			}
			fmt.Fprint(w, `{"code":0}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	d := testDriver(srv.URL, srv.URL)
	ok, credits, enable, err := d.Checkin(context.Background(), testAccount())
	if err != nil {
		t.Fatalf("checkin: %v", err)
	}
	if !ok || !enable || credits != 200 {
		t.Fatalf("got ok=%v credits=%d enable=%v, want true/200/true", ok, credits, enable)
	}
	if claims != 2 {
		t.Fatalf("claims = %d, want 2 (initial + one confirm)", claims)
	}
}

// A context deadline while waiting for the confirm window must not turn into
// a fake success or hang.
func TestScan1216CheckinConfirmHonorsContext(t *testing.T) {
	oldDelay := checkinConfirmDelay
	checkinConfirmDelay = 5 * time.Second
	t.Cleanup(func() { checkinConfirmDelay = oldDelay })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/checkin_credits/status") {
			fmt.Fprint(w, `{"checked_in":false,"credits":100,"enable":true}`)
			return
		}
		fmt.Fprint(w, `{"code":0}`)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	d := testDriver(srv.URL, srv.URL)
	_, _, _, err := d.Checkin(ctx, testAccount())
	if err == nil {
		t.Fatal("a canceled wait must surface as an error, not success")
	}
}
