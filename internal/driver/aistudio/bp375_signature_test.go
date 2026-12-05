package aistudio

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"bargainproxy/internal/config"
	"bargainproxy/internal/driver"
	"bargainproxy/internal/ir"
)

// BP-375: AI Studio used to drop every upstream thoughtSignature. The
// signature on a thought part must reach ChatResponse.ThinkingSignature (and
// the thinking-signature event), and the signature on an answer text part must
// reach ContentPart.Signature.
func TestBP375CapturesThoughtAndTextSignatures(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `data: {"candidates":[{"content":{"parts":[{"text":"plan","thought":true,"thoughtSignature":"TS"}]}}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"candidates":[{"content":{"parts":[{"text":"Hello","thoughtSignature":"TX"}]}}]}`+"\n\n")
		_, _ = io.WriteString(w, `data: {"candidates":[{"content":{"parts":[{"text":" world"}]},"finishReason":"STOP"}]}`+"\n\n")
	}))
	defer srv.Close()

	d := New(config.AIStudioSettings{BaseURL: srv.URL}, nil)
	req := &ir.ChatRequest{
		Model:    "gemini-4-hydrogen",
		Messages: []ir.Message{{Role: ir.RoleUser, Content: []ir.ContentPart{{Kind: "text", Text: "hi"}}}},
	}
	var sigEvents []string
	out, err := d.Stream(context.Background(), driver.ChatCall{
		Account: bp326Account(t, "K-test"), UpstreamModel: "gemini-4-hydrogen", Request: req,
	}, func(ev ir.StreamEvent) error {
		if ev.Kind == ir.EvThinkingSignature {
			sigEvents = append(sigEvents, ev.Delta)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if out.ThinkingSignature != "TS" {
		t.Fatalf("ThinkingSignature = %q, want TS", out.ThinkingSignature)
	}
	if len(sigEvents) != 1 || sigEvents[0] != "TS" {
		t.Fatalf("thinking-signature events = %v, want [TS]", sigEvents)
	}
	if len(out.Message.Content) != 1 || out.Message.Content[0].Signature != "TX" {
		t.Fatalf("text signature = %+v, want TX", out.Message.Content)
	}
	if out.Thinking != "plan" || out.Message.Content[0].Text != "Hello world" {
		t.Fatalf("text/thinking changed: thinking=%q text=%q", out.Thinking, out.Message.Content[0].Text)
	}
}

// BP-375: replayed assistant history must carry the signatures back on the
// right part — thinking on the thought part, text on the answer part, and the
// documented sentinel on a functionCall (the client never sees a tool
// signature).
func TestBP375ReplaysTextAndThinkingSignatures(t *testing.T) {
	req := &ir.ChatRequest{
		Model: "m",
		Messages: []ir.Message{
			{Role: ir.RoleUser, Content: []ir.ContentPart{{Kind: "text", Text: "hi"}}},
			{
				Role:     ir.RoleAssistant,
				Thinking: []ir.ThinkingBlock{{Text: "plan", Signature: "TS"}},
				Content:  []ir.ContentPart{{Kind: "text", Text: "answer", Signature: "TX"}},
				ToolCalls: []ir.ToolCall{
					{ID: "c1", Name: "f", Arguments: `{}`},
				},
			},
		},
		Tools: []ir.ToolDef{{Name: "f"}},
	}
	contents, _ := buildContents(req)
	if len(contents) != 2 {
		t.Fatalf("contents = %d, want 2", len(contents))
	}
	parts := contents[1].Parts
	var sawThought, sawText, sawCall bool
	for _, p := range parts {
		switch {
		case p.Text == "plan" && p.Thought:
			sawThought = p.ThoughtSignature == "TS"
		case p.Text == "answer":
			sawText = p.ThoughtSignature == "TX"
		case p.FunctionCall != nil:
			sawCall = p.ThoughtSignature == skipThoughtSignatureValidator
		}
	}
	if !sawThought || !sawText || !sawCall {
		t.Fatalf("replayed parts: thought=%v text=%v call=%v (%+v)", sawThought, sawText, sawCall, parts)
	}
}

func TestBP375NoTextSignatureStaysOmitted(t *testing.T) {
	if got := firstTextSignature([]ir.ContentPart{{Kind: "text", Text: "x"}}); got != "" {
		t.Fatalf("firstTextSignature = %q, want empty", got)
	}
}
