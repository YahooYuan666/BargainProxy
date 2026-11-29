package server

import (
	"bytes"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// BP-364 (CLIProxyAPI 173baf1de4 + sub2api ca236afc8c): the Gemini face's
// keepalive is client-dependent. genai-Go/python-genai reject comment lines;
// js-genai < 1.32 (Gemini CLI) wedges on any frame; everything else skips
// empty frames.
func TestGeminiKeepalivePolicy(t *testing.T) {
	for _, tc := range []struct {
		ua, client     string
		wantIdle       string
		wantSuppress   bool
	}{
		// go-genai: comments rejected, empty frames skipped
		{"google-genai-sdk/1.71.0 gl-go/go1.28", "", "\n\n", false},
		{"", "google-genai-sdk/1.71.0 gl-python/3.12", "\n\n", false},
		// Gemini CLI: SDK version lives in X-Goog-Api-Client, not the UA
		{"GeminiCLI/v0.70.0", "google-genai-sdk/1.30.0 gl-node/v24.22.3", "", true},
		{"", "google-genai-sdk/1.31.9 gl-node/v22", "", true},
		// 1.32.0 fixed the parser — frames come back
		{"GeminiCLI/v0.71.0", "google-genai-sdk/1.32.0 gl-node/v24", "\n\n", false},
		{"", "google-genai-sdk/2.0.0 gl-node/v24", "\n\n", false},
		// no SDK hint: empty frames, never comments
		{"curl/8.0", "", "\n\n", false},
		{"", "", "\n\n", false},
		// unparseable version reads as new (default stays "send frames")
		{"", "google-genai-sdk/gl-node/v24", "\n\n", false},
	} {
		idle, suppress := geminiKeepalivePolicy(tc.ua, tc.client)
		if idle != tc.wantIdle || suppress != tc.wantSuppress {
			t.Fatalf("policy(ua=%q, client=%q) = (%q,%v), want (%q,%v)",
				tc.ua, tc.client, idle, suppress, tc.wantIdle, tc.wantSuppress)
		}
	}
}

func TestSuppressPolicyWritesNothing(t *testing.T) {
	rec := httptest.NewRecorder()
	// idleFrame is deliberately NON-empty: with "" a broken suppress flag
	// still writes zero bytes and the assertion below would pass anyway.
	_, ka := newStreamKeepaliveFace(rec, "", "MUST-NOT-APPEAR", true)
	defer ka.Stop()
	deadline := time.Now().Add(time.Hour)
	if !ka.silenceTick(0, &deadline) {
		t.Fatal("silenceTick should keep the loop alive on a healthy writer")
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("suppressed face wrote %q, want silence", rec.Body.String())
	}
}

func TestEmptyFramePolicyWritesEmptyFrame(t *testing.T) {
	rec := httptest.NewRecorder()
	_, ka := newStreamKeepaliveFace(rec, "", "\n\n", false)
	defer ka.Stop()
	deadline := time.Now().Add(time.Hour)
	if !ka.silenceTick(0, &deadline) {
		t.Fatal("silenceTick should keep the loop alive on a healthy writer")
	}
	if rec.Body.String() != "\n\n" {
		t.Fatalf("gemini idle frame = %q, want the empty SSE frame", rec.Body.String())
	}
	if strings.HasPrefix(rec.Body.String(), ":") || bytes.Contains(rec.Body.Bytes(), []byte(": keepalive")) {
		t.Fatal("the Gemini face must never emit comment lines")
	}
}
