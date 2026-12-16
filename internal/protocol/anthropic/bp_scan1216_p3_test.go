package anthropic

import (
	"encoding/json"
	"strings"
	"testing"

	"bargainproxy/internal/ir"
)

// BP-377 P3-13: output_config.effort sent without a thinking block (or with
// thinking off) was dropped entirely. Read it as the requested gear without
// turning thinking on.
func TestOutputConfigEffortWithoutThinking(t *testing.T) {
	for _, body := range []string{
		`{"model":"m","max_tokens":100,"output_config":{"effort":"max"},"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"m","max_tokens":100,"thinking":{"type":"disabled"},"output_config":{"effort":" Max "},"messages":[{"role":"user","content":"hi"}]}`,
	} {
		req, err := ParseMessagesRequest([]byte(body))
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if req.RequestedEffort != "max" {
			t.Fatalf("RequestedEffort = %q, want max (%s)", req.RequestedEffort, body)
		}
		if req.Thinking != nil {
			t.Fatalf("thinking must stay off/nil when client sent no enabled thinking block: %+v", req.Thinking)
		}
	}
}

// BP-377 P3-10: Anthropic cache_creation_input_tokens is a separate bucket
// from input_tokens and must be rendered back instead of being folded into
// input_tokens forever.
func TestUsageFromIRCarriesCacheCreation(t *testing.T) {
	out := UsageFromIR(ir.Usage{
		InputTokens: 100, OutputTokens: 7,
		CachedInputTokens: 75, CacheKnown: true,
		CacheCreationTokens: 5, CacheCreationKnown: true,
	})
	if out.InputTokens != 20 {
		t.Fatalf("input_tokens = %d, want 20 (100-75-5)", out.InputTokens)
	}
	if out.CacheCreationInputTokens == nil || *out.CacheCreationInputTokens != 5 {
		t.Fatalf("cache_creation_input_tokens = %v, want 5", out.CacheCreationInputTokens)
	}
	if out.CacheReadInputTokens == nil || *out.CacheReadInputTokens != 75 {
		t.Fatalf("cache_read_input_tokens = %v, want 75", out.CacheReadInputTokens)
	}

	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"cache_creation_input_tokens":5`) {
		t.Fatalf("wire missing cache_creation_input_tokens: %s", raw)
	}

	// Unknown creation stays absent; reported zero stays explicit.
	unknown := UsageFromIR(ir.Usage{InputTokens: 10, CachedInputTokens: 4, CacheKnown: true})
	if unknown.CacheCreationInputTokens != nil || unknown.InputTokens != 6 {
		t.Fatalf("unknown creation: %+v", unknown)
	}
	raw, _ = json.Marshal(unknown)
	if strings.Contains(string(raw), "cache_creation_input_tokens") {
		t.Fatalf("unknown creation must stay absent: %s", raw)
	}
	zero := UsageFromIR(ir.Usage{InputTokens: 10, CacheKnown: true, CacheCreationKnown: true})
	if zero.CacheCreationInputTokens == nil || *zero.CacheCreationInputTokens != 0 {
		t.Fatalf("reported zero creation must be explicit: %+v", zero)
	}
}
