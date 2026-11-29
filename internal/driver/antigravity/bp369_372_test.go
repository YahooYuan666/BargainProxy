package antigravity

import (
	"encoding/json"
	"testing"

	"bargainproxy/internal/ir"
)

// BP-369 (CLIProxyAPI 54ed2ba201): Google's validator rejects empty and
// whitespace-only enum members with "enum[N]: cannot be empty".
func TestSchemaEnumStripsEmptyMembers(t *testing.T) {
	in := map[string]any{
		"type": "string",
		"enum": []any{"red", "", "   ", nil, "blue"},
	}
	out := cleanGeminiSchema(in).(map[string]any)
	enum, _ := out["enum"].([]any)
	if len(enum) != 2 {
		t.Fatalf("enum = %v, want [red blue] (empty/whitespace/null stripped)", enum)
	}
	if enum[0] != "red" || enum[1] != "blue" {
		t.Fatalf("enum = %v, order/values wrong", enum)
	}
	// A list emptied out by the strip is dropped entirely, like any
	// non-string enum was.
	out = cleanGeminiSchema(map[string]any{"type": "string", "enum": []any{"", "  "}}).(map[string]any)
	if _, ok := out["enum"]; ok {
		t.Fatalf("enum = %v, want the key dropped when every member is empty", out["enum"])
	}
	// A valid enum passes through untouched.
	out = cleanGeminiSchema(map[string]any{"type": "string", "enum": []any{"a", "b"}}).(map[string]any)
	if len(out["enum"].([]any)) != 2 {
		t.Fatalf("valid enum mangled: %v", out["enum"])
	}
}

// BP-372 (CLIProxyAPI b11aacdd2b): a Claude thinking budget must sit BELOW the
// output cap, and one squeezed under 1024 means the thinkingConfig goes away
// entirely rather than being sent invalid. Asserted on the REAL request body
// (buildRequest) — a helper that copies the logic would keep passing after the
// production path regressed.
func TestClaudeThinkingBudgetClamp(t *testing.T) {
	build := func(maxTokens, budget int) map[string]any {
		req := &ir.ChatRequest{
			Model: "claude-sonnet-4-6", Stream: true, MaxTokens: maxTokens,
			Messages: []ir.Message{{Role: ir.RoleUser, Content: []ir.ContentPart{{Kind: "text", Text: "hi"}}}},
		}
		if budget > 0 {
			req.Thinking = &ir.ThinkingConfig{Enabled: true, BudgetTokens: budget}
		}
		raw, err := buildRequest("proj-1", "claude-sonnet-4-6", req, nil)
		if err != nil {
			t.Fatalf("buildRequest: %v", err)
		}
		var doc struct {
			Request struct {
				GenerationConfig map[string]any `json:"generationConfig"`
			} `json:"request"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("wire: %v", err)
		}
		tc, _ := doc.Request.GenerationConfig["thinkingConfig"].(map[string]any)
		return tc
	}
	// Normal: budget under the cap passes through.
	if got := numOf(build(16384, 4096)["thinkingBudget"]); got != 4096 {
		t.Fatalf("budget = %v, want 4096", got)
	}
	// Budget at the cap is clamped to cap-1.
	if got := numOf(build(4096, 4096)["thinkingBudget"]); got != 4095 {
		t.Fatalf("budget = %v, want 4095 (below the output cap)", got)
	}
	// Clamped below the floor: the whole thinkingConfig is dropped.
	if tc := build(1024, 4096); tc != nil {
		t.Fatalf("thinkingConfig = %v, want nil (budget clamped below 1024)", tc)
	}
	// A budget already below the floor with no cap to clamp against.
	if tc := build(0, 512); tc != nil {
		t.Fatalf("thinkingConfig = %v, want nil (budget under the floor)", tc)
	}
}

// numOf reads a JSON-decoded number as int (float64 on the wire).
func numOf(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	}
	return -1
}
