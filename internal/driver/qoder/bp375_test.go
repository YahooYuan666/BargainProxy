package qoder

import (
	"testing"

	"bargainproxy/internal/uperr"
)

// BP-375: Qoder 406 is a content-safety refusal, not a plain bad request.
func TestBP375Qoder406IsContentBlocked(t *testing.T) {
	e := classifyQoder(400, `{"code":406,"message":"Session blocked"}`)
	if e.Class != uperr.ClassContentBlocked {
		t.Fatalf("body code 406 class = %s, want content_blocked", e.Class)
	}
	if e.Code != "406" {
		t.Fatalf("code = %q, want 406", e.Code)
	}
	e = classifyQoder(406, "blocked")
	if e.Class != uperr.ClassContentBlocked {
		t.Fatalf("HTTP 406 class = %s, want content_blocked", e.Class)
	}
	// Other request codes stay request-level bad_request.
	e = classifyQoder(400, `{"code":80411,"message":"unsupported"}`)
	if e.Class != uperr.ClassBadRequest {
		t.Fatalf("80411 class = %s, want bad_request", e.Class)
	}
}
