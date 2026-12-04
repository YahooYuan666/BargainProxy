package httpx

import (
	"net/http"
	"testing"
	"time"

	"bargainproxy/internal/uperr"
)

// BP-375: a header-provided reset means the 429 is not "bare"; Retry-After-Ms
// is parsed too.
func TestBP375ApplyRetryAfterClearsRequestScoped(t *testing.T) {
	e := uperr.New(uperr.ClassSoftRate, 429, "bare")
	e.RequestScoped = true
	h := http.Header{}
	h.Set("Retry-After-Ms", "1500")
	ApplyRetryAfter(e, h)
	if e.ResetAt.IsZero() {
		t.Fatal("Retry-After-Ms not parsed")
	}
	if e.RequestScoped {
		t.Fatal("RequestScoped still true after a header reset")
	}
	if d := time.Until(e.ResetAt); d <= 0 || d > 5*time.Second {
		t.Fatalf("reset = %v", d)
	}
}

func TestBP375ApplyRetryAfterSeconds(t *testing.T) {
	e := uperr.New(uperr.ClassSoftRate, 429, "bare")
	e.RequestScoped = true
	h := http.Header{}
	h.Set("Retry-After", "120")
	ApplyRetryAfter(e, h)
	if e.ResetAt.IsZero() || e.RequestScoped {
		t.Fatalf("reset=%v scoped=%v", e.ResetAt, e.RequestScoped)
	}
}
