package trae

import (
	"testing"
	"time"

	"bargainproxy/internal/uperr"
)

// BP-125: 1005 means THIS MODEL is behind the account's plan paywall — the
// same account serves dozens of other models fine (traework2api-panel
// bb1059a/41217d3 field evidence; a 17-day account freeze came from treating
// it account-wide). Model-scoped hold with a 1h TTL now.
func Test1005IsModelScopedWithShortTTL(t *testing.T) {
	e := classifyBusiness(1005, "当前套餐不含该模型")
	if e.Class != uperr.ClassModelRate {
		t.Fatalf("class = %s, want model_rate", e.Class)
	}
	if ttl := time.Until(e.ResetAt); ttl <= 0 || ttl > 2*time.Hour {
		t.Fatalf("ResetAt ttl = %v, want about 1h (upstream planDeniedTTL)", ttl)
	}
	if e.Code != "1005" {
		t.Fatalf("e.Code = %q, want 1005 (ladder gate + panel rely on it)", e.Code)
	}
}

// The function ladder must still walk on a 1005: the class moved, the ladder
// gate reads the code.
func Test1005StillWalksTheLadder(t *testing.T) {
	e := classifyBusiness(1005, "当前套餐不含该模型")
	if !traeWrongFunction(e) {
		t.Fatal("1005 must remain a wrong-function signal for the ladder")
	}
}

// 4008 stays in the plan family; 4011 is a RATE LIMIT on both realms
// (CLIProxyAPI ca8c41bd, 2026-12-09 scan) and must be a short soft-rate hold
// instead of freezing the model for an hour.
func Test4008IsModelScopedAnd4011IsRateLimited(t *testing.T) {
	if e := classifyBusiness(4008, "plan entitlement"); e.Class != uperr.ClassModelRate {
		t.Fatalf("4008 class = %s, want model_rate", e.Class)
	}
	e := classifyBusiness(4011, "your requests have exceeded the rate limit")
	if e.Class != uperr.ClassSoftRate {
		t.Fatalf("4011 class = %s, want soft_rate", e.Class)
	}
	if ttl := time.Until(e.ResetAt); ttl > 2*time.Minute {
		t.Fatalf("4011 hold = %s, want a short pause", ttl)
	}
}
