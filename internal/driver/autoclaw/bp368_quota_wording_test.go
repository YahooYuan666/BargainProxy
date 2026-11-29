package autoclaw

import (
	"testing"
	"time"

	"bargainproxy/internal/pool"
	"bargainproxy/internal/uperr"
)

// BP-368 (plugins/autoclaw 0.2.26 e98df8e23b): the free-allowance wall in its
// WORDING shape is per-model. The official refusal TEMPLATE names a model that
// was not asked for (asking for Flash, it says 「GLM5.3 免费额度已用完」), so
// only the requested model is a trustworthy attribution — a sibling model's
// 200 clears the hold instead of the whole account resting.
func TestFreeAllowanceWordingIsModelScoped(t *testing.T) {
	// Asking for flash; the template names GLM5.3 anyway.
	e := classifyHTTPFor(403, []byte(`{"error":{"message":"GLM5.3 免费额度已用完，请订阅后继续使用"}}`), "glm-5.4")
	if e == nil {
		t.Fatal("wording body must classify")
	}
	if e.Model != "glm-5.4" {
		t.Fatalf("Model = %q, want the REQUESTED model glm-5.4 (never the text's name, never account-wide)", e.Model)
	}
	if e.Class != uperr.ClassHardCredit {
		t.Fatalf("class = %v, want HardCredit", e.Class)
	}
	if e.ResetAt.IsZero() || !e.ResetHard {
		t.Fatalf("ResetAt=%v ResetHard=%v, want the day boundary (parity with the 810000 code path)", e.ResetAt, e.ResetHard)
	}
	if want := pool.NextDay4AM(time.Now()); !e.ResetAt.Equal(want) {
		t.Fatalf("ResetAt = %s, want next 04:00 %s", e.ResetAt, want)
	}
}

// The code path (810000) keeps its model scoping and day boundary; a codeless
// "810000" string in the body rides the wording family now.
func TestCodePath810000Unchanged(t *testing.T) {
	e := classifyHTTPFor(403, []byte(`{"error":{"code":"810000","message":"free allowance used up"}}`), "glm-5.4")
	if e == nil {
		t.Fatal("810000 body must classify")
	}
	if e.Model != "glm-5.4" || !e.ResetHard {
		t.Fatalf("Model=%q ResetHard=%v, want scoped+hard", e.Model, e.ResetHard)
	}
	e2 := classifyHTTPFor(403, []byte(`raw body mentioning 810000 without an envelope`), "glm-5.4")
	if e2 == nil || e2.Model != "glm-5.4" {
		t.Fatalf("codeless 810000 wording: Model=%v, want scoped to glm-5.4", e2)
	}
}
