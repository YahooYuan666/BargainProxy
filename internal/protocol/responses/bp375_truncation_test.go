package responses

import (
	"strings"
	"testing"
)

// BP-375: truncation=auto asks the gateway to trim an over-long input. It
// cannot, so it must refuse honestly instead of silently sending the full
// input into a context-overflow error. disabled/absent are the default and
// must keep working.
func TestBP375TruncationHandling(t *testing.T) {
	for _, body := range []string{
		`{"model":"m","input":"x"}`,
		`{"model":"m","input":"x","truncation":"disabled"}`,
	} {
		if _, err := ParseRequest([]byte(body)); err != nil {
			t.Fatalf("body %s rejected: %v", body, err)
		}
	}
	_, err := ParseRequest([]byte(`{"model":"m","input":"x","truncation":"auto"}`))
	if err == nil || !strings.Contains(err.Error(), "truncation") {
		t.Fatalf("truncation=auto error = %v, want an honesty refusal", err)
	}
	_, err = ParseRequest([]byte(`{"model":"m","input":"x","truncation":"bogus"}`))
	if err == nil || !strings.Contains(err.Error(), "invalid truncation") {
		t.Fatalf("truncation=bogus error = %v", err)
	}
}

// BP-375: include asks for extra output fields the gateway cannot produce.
// It is optional enrichment, so it must not fail a request clients send
// unconditionally; the loss is logged instead.
func TestBP375IncludeDoesNotFail(t *testing.T) {
	body := `{"model":"m","input":"x","include":["reasoning.encrypted_content","message.output_text.logprobs"]}`
	if _, err := ParseRequest([]byte(body)); err != nil {
		t.Fatalf("include rejected: %v", err)
	}
}
