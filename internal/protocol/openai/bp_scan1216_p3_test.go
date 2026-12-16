package openai

import (
	"encoding/json"
	"strings"
	"testing"

	"bargainproxy/internal/ir"
)

// BP-377 P3-13: some Chat clients name the effort in the Responses-style
// reasoning:{effort} object instead of the flat reasoning_effort field.
func TestChatReasoningObjectEffort(t *testing.T) {
	req, err := ParseChatRequest([]byte(`{
		"model":"m",
		"reasoning":{"effort":"high"},
		"messages":[{"role":"user","content":"hi"}]
	}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if req.RequestedEffort != "high" {
		t.Fatalf("RequestedEffort = %q, want high", req.RequestedEffort)
	}
	if !knownRequestFields["reasoning"] {
		t.Fatal("reasoning must be a known request field")
	}

	// Flat reasoning_effort keeps precedence when both are present.
	req, err = ParseChatRequest([]byte(`{
		"model":"m",
		"reasoning_effort":"low",
		"reasoning":{"effort":"high"},
		"messages":[{"role":"user","content":"hi"}]
	}`))
	if err != nil {
		t.Fatalf("parse both: %v", err)
	}
	if req.RequestedEffort != "low" {
		t.Fatalf("RequestedEffort = %q, want low (flat field wins)", req.RequestedEffort)
	}
}

// BP-377 P3-8: every choice (streamed and non-streamed) carries an explicit
// "logprobs": null key so strict OpenAI-schema clients accept the response.
func TestChatChoiceCarriesNullLogprobs(t *testing.T) {
	resp := &ir.ChatResponse{
		StopReason: ir.StopEnd,
		Message:    ir.Message{Role: ir.RoleAssistant, Content: []ir.ContentPart{{Kind: "text", Text: "ok"}}},
		Usage:      ir.Usage{InputTokens: 3, OutputTokens: 1},
	}
	raw, err := json.Marshal(RenderCompletion("id", "m", 1, resp))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"logprobs":null`) {
		t.Fatalf("non-stream choices missing logprobs null: %s", raw)
	}
	finish := "stop"
	raw, err = json.Marshal(RenderChunk("id", "m", 1, &RespDelta{Content: "ok"}, &finish))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"logprobs":null`) {
		t.Fatalf("stream choices missing logprobs null: %s", raw)
	}
}
