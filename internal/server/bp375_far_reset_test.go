package server

import (
	"net/http/httptest"
	"testing"
	"time"

	"bargainproxy/internal/protocol/geminiv1"
	"bargainproxy/internal/protocol/responses"
	"bargainproxy/internal/uperr"
)

// BP-375: a far 429 is a quota wall, not a short throttle: no blind retry,
// and the protocol bodies name the wait.
func TestBP375FarResetShape(t *testing.T) {
	e := uperr.New(uperr.ClassSoftRate, 429, "quota wall")
	e.ResetAt = time.Now().Add(6 * time.Hour)

	w := httptest.NewRecorder()
	withRetryAfter(w, 429, e)
	if got := w.Header().Get("X-Should-Retry"); got != "false" {
		t.Fatalf("X-Should-Retry = %q, want false", got)
	}

	body := openAIError(e)
	if body.Error.Code != "insufficient_quota" {
		t.Fatalf("openai code = %v, want insufficient_quota", body.Error.Code)
	}

	rb := responses.RenderRateLimit("quota wall", e.ResetAt)
	if rb.Error.Type != "usage_limit_reached" || rb.Error.Code != "insufficient_quota" {
		t.Fatalf("responses shape = %+v", rb.Error)
	}
	if rb.Error.ResetsInSeconds <= 0 {
		t.Fatalf("resets_in_seconds = %d", rb.Error.ResetsInSeconds)
	}

	gb := geminiv1.RenderRateLimit(429, "RESOURCE_EXHAUSTED", "quota wall", e.ResetAt)
	if len(gb.Error.Details) != 1 {
		t.Fatalf("gemini details = %v", gb.Error.Details)
	}
}

func TestBP375ShortResetStillPlainRateLimit(t *testing.T) {
	e := uperr.New(uperr.ClassSoftRate, 429, "short")
	e.ResetAt = time.Now().Add(90 * time.Second)
	w := httptest.NewRecorder()
	withRetryAfter(w, 429, e)
	if got := w.Header().Get("X-Should-Retry"); got != "" {
		t.Fatalf("short reset got X-Should-Retry=%q", got)
	}
	if body := openAIError(e); body.Error.Code == "insufficient_quota" {
		t.Fatal("short reset mislabeled as insufficient_quota")
	}
}
