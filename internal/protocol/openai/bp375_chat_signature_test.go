package openai

import (
	"encoding/json"
	"strings"
	"testing"

	"bargainproxy/internal/ir"
)

// BP-375: a reasoning_details entry carrying a signature is the Chat wire's
// only way to bring a Gemini thoughtSignature back. It must become a
// replayable thinking block, while the plain text still fills Reasoning.
func TestBP375ChatParsesReasoningDetailsSignature(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"assistant","content":"answer","reasoning_details":[{"type":"text","text":"plan","signature":"SIG"}]}]}`
	req, err := ParseChatRequest([]byte(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(req.Messages) != 1 {
		t.Fatalf("messages = %d", len(req.Messages))
	}
	msg := req.Messages[0]
	if len(msg.Thinking) != 1 || msg.Thinking[0].Text != "plan" || msg.Thinking[0].Signature != "SIG" {
		t.Fatalf("thinking = %+v, want plan/SIG", msg.Thinking)
	}
	if msg.Reasoning != "plan" {
		t.Fatalf("reasoning = %q", msg.Reasoning)
	}
}

// Without a signature, reasoning_details keeps the old behaviour: text only,
// no thinking block (so no driver starts replaying unsigned reasoning).
func TestBP375ChatUnsignedReasoningDetailsStaysTextOnly(t *testing.T) {
	body := `{"model":"m","messages":[{"role":"assistant","content":"answer","reasoning_details":[{"type":"text","text":"plan"}]}]}`
	req, err := ParseChatRequest([]byte(body))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	msg := req.Messages[0]
	if len(msg.Thinking) != 0 {
		t.Fatalf("unsigned details became thinking: %+v", msg.Thinking)
	}
	if msg.Reasoning != "plan" {
		t.Fatalf("reasoning = %q", msg.Reasoning)
	}
}

// BP-375: the non-streamed Chat response exposes the signature so the client
// can carry it into the next turn.
func TestBP375RenderCompletionCarriesReasoningDetails(t *testing.T) {
	resp := &ir.ChatResponse{
		Message:           ir.Message{Role: ir.RoleAssistant, Content: []ir.ContentPart{{Kind: "text", Text: "answer"}}},
		Thinking:          "plan",
		ThinkingSignature: "SIG",
		StopReason:        ir.StopEnd,
	}
	c := RenderCompletion("id", "m", 0, resp)
	msg := c.Choices[0].Message
	if msg.ReasoningContent != "plan" {
		t.Fatalf("reasoning_content = %q", msg.ReasoningContent)
	}
	if len(msg.ReasoningDetails) != 1 || msg.ReasoningDetails[0].Signature != "SIG" || msg.ReasoningDetails[0].Text != "plan" {
		t.Fatalf("reasoning_details = %+v", msg.ReasoningDetails)
	}
	raw, _ := json.Marshal(msg)
	if !strings.Contains(string(raw), `"signature":"SIG"`) {
		t.Fatalf("reasoning_details not on the wire: %s", raw)
	}
}

func TestBP375ReasoningDetailsDelta(t *testing.T) {
	d := ReasoningDetailsDelta("plan", "SIG")
	if len(d.ReasoningDetails) != 1 || d.ReasoningDetails[0].Signature != "SIG" || d.ReasoningDetails[0].Text != "plan" {
		t.Fatalf("delta = %+v", d)
	}
}
