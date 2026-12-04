package openai

import (
	"encoding/json"
	"testing"
)

// BP-375: the Chat ingress must read reasoning_text (the fourth alias some
// OpenAI-compatible clients send back).
func TestBP375ReasoningTextAlias(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"assistant","content":"","reasoning_text":"thought"}]}`)
	req, err := ParseChatRequest(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := req.Messages[0].Reasoning; got != "thought" {
		t.Fatalf("reasoning = %q, want thought", got)
	}
}

// BP-375: parallel_tool_calls:false must become DisableParallel; true/absent
// must leave it false.
func TestBP375ParallelToolCalls(t *testing.T) {
	cases := []struct {
		body string
		want bool
	}{
		{`{"model":"m","messages":[{"role":"user","content":"x"}],"parallel_tool_calls":false}`, true},
		{`{"model":"m","messages":[{"role":"user","content":"x"}],"parallel_tool_calls":true}`, false},
		{`{"model":"m","messages":[{"role":"user","content":"x"}]}`, false},
	}
	for _, tc := range cases {
		req, err := ParseChatRequest([]byte(tc.body))
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if req.DisableParallel != tc.want {
			t.Fatalf("body=%s DisableParallel=%v want %v", tc.body, req.DisableParallel, tc.want)
		}
	}
}

// BP-375: the usage-only chunk carries one empty delta choice (strict
// clients reject choices:[]).
func TestBP375UsageChunkHasOneEmptyChoice(t *testing.T) {
	c := RenderUsageChunk("id", "m", 1, &Usage{PromptTokens: 3, CompletionTokens: 2})
	if len(c.Choices) != 1 {
		t.Fatalf("choices = %d, want 1", len(c.Choices))
	}
	if c.Choices[0].Delta == nil {
		t.Fatal("choice delta is nil")
	}
	raw, _ := json.Marshal(c)
	var back map[string]any
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("json: %v", err)
	}
	if _, ok := back["usage"]; !ok {
		t.Fatal("usage missing")
	}
}

// BP-375: n>1 / logprobs / top_logprobs change the response shape, and a
// gateway that can only return one choice must reject them instead of
// silently collapsing them.
func TestBP375RejectsUnsupportedShapeFields(t *testing.T) {
	for _, body := range []string{
		`{"model":"m","messages":[{"role":"user","content":"x"}],"n":2}`,
		`{"model":"m","messages":[{"role":"user","content":"x"}],"logprobs":true}`,
		`{"model":"m","messages":[{"role":"user","content":"x"}],"top_logprobs":3}`,
	} {
		if _, err := ParseChatRequest([]byte(body)); err == nil {
			t.Fatalf("body %s must be rejected", body)
		}
	}
	// Defaults and n=1 stay accepted.
	for _, body := range []string{
		`{"model":"m","messages":[{"role":"user","content":"x"}],"n":1}`,
		`{"model":"m","messages":[{"role":"user","content":"x"}],"logprobs":false}`,
		`{"model":"m","messages":[{"role":"user","content":"x"}],"top_logprobs":0}`,
	} {
		if _, err := ParseChatRequest([]byte(body)); err != nil {
			t.Fatalf("body %s rejected: %v", body, err)
		}
	}
}
