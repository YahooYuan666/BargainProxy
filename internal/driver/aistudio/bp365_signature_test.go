package aistudio

import (
	"encoding/json"
	"testing"

	"bargainproxy/internal/ir"
)

// BP-365 (sub2api cd3a998434): the validator on the AI Studio plane rejects a
// replayed functionCall with no thought signature — 400 "Function call is
// missing a thought_signature in functionCall parts". An OpenAI-face client
// has nowhere to keep one, so every replayed call carries the documented
// sentinel.
func TestReplayedToolCallsCarrySignatureSentinel(t *testing.T) {
	req := &ir.ChatRequest{
		Model:  "gemini-4-hydrogen",
		Stream: true,
		Messages: []ir.Message{
			{Role: ir.RoleUser, Content: []ir.ContentPart{{Kind: "text", Text: "list the files"}}},
			{Role: ir.RoleAssistant, ToolCalls: []ir.ToolCall{{
				ID: "call_1", Name: "ls", Arguments: `{"path":"."}`,
			}}},
			{Role: ir.RoleTool, ToolCallID: "call_1", Content: []ir.ContentPart{{Kind: "text", Text: `{"files":["a"]}`}}},
			{Role: ir.RoleUser, Content: []ir.ContentPart{{Kind: "text", Text: "thanks"}}},
		},
	}
	contents, _ := buildContents(req)
	var modelTurn *reqContent
	for i := range contents {
		if contents[i].Role == "model" {
			modelTurn = &contents[i]
		}
	}
	if modelTurn == nil {
		t.Fatal("no model turn built from the assistant tool call")
	}
	found := 0
	for _, p := range modelTurn.Parts {
		if p.FunctionCall != nil {
			found++
			if p.ThoughtSignature != skipThoughtSignatureValidator {
				t.Fatalf("functionCall %q carries signature %q, want the sentinel", p.FunctionCall.Name, p.ThoughtSignature)
			}
		}
	}
	if found != 1 {
		t.Fatalf("functionCall parts = %d, want 1", found)
	}
	if skipThoughtSignatureValidator != "skip_thought_signature_validator" {
		t.Fatalf("sentinel = %q, want skip_thought_signature_validator", skipThoughtSignatureValidator)
	}
	raw, _ := json.Marshal(modelTurn)
	if !json.Valid(raw) {
		t.Fatalf("contents do not marshal: %s", raw)
	}
}
