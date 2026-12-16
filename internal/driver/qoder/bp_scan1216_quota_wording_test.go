// 2026-12-16 上游巡检 P2-2（plugins 266bf864 #2332）：Qoder 国际版额度用完
// 的 403/401 文案 "Daily allowance exhausted" / "User quota exhausted" 是
// 当日额度墙（429 配额级冷却、保留登录），不是登录失效；code=105 才是登录失效。
package qoder

import (
	"testing"
	"time"

	"bargainproxy/internal/uperr"
)

func TestScan1216QoderQuotaWordingIsHardCredit(t *testing.T) {
	said := "Daily allowance exhausted. Confirm to continue at 0.8 times the normal model price using credits."
	cases := []struct {
		name       string
		status     int
		body       string
		wantClass  string
		wantCode   string
		wantHardCr bool
	}{
		{"403 plain", 403, said, uperr.ClassHardCredit, "110", true},
		{"401 plain", 401, said, uperr.ClassHardCredit, "110", true},
		{"403 json no code", 403, `{"message":"` + said + `"}`, uperr.ClassHardCredit, "110", true},
		{"403 unknown code", 403, `{"code":"999","message":"` + said + `"}`, uperr.ClassHardCredit, "110", true},
		{"403 user quota exhausted", 403, `{"message":"User quota exhausted"}`, uperr.ClassHardCredit, "110", true},
		{"403 billing daily", 403, `{"message":"Billing daily count exceeded"}`, uperr.ClassHardCredit, "110", true},
		{"403 code 110 own wording", 403, `{"code":"110","message":"` + said + `"}`, uperr.ClassHardCredit, "110", true},
		{"403 code 105 stays auth", 403, `{"code":"105","message":"` + said + `"}`, uperr.ClassAuth, "", false},
		{"403 login expired", 403, `{"message":"Login expired"}`, uperr.ClassAuth, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := classifyQoder(c.status, c.body)
			if e.Class != c.wantClass {
				t.Fatalf("class = %s, want %s (msg=%q)", e.Class, c.wantClass, e.Message)
			}
			if c.wantCode != "" && e.Code != c.wantCode {
				t.Fatalf("code = %q, want %q", e.Code, c.wantCode)
			}
			if c.wantHardCr {
				if e.Status != 429 {
					t.Fatalf("status = %d, want 429", e.Status)
				}
				if !e.ResetAt.After(time.Now()) {
					t.Fatalf("quota wall must carry a future ResetAt, got %v", e.ResetAt)
				}
			}
		})
	}
}
