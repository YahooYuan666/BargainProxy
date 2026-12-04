package responses

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"bargainproxy/internal/ir"
)

func collectEvents(t *testing.T, text string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev); err != nil {
			t.Fatalf("bad event %q: %v", line, err)
		}
		out = append(out, ev)
	}
	return out
}

// BP-375: reasoning.summary must turn thinking into the Responses summary
// event family and put the reasoning item in the terminal output.
func TestBP375ReasoningSummaryEvents(t *testing.T) {
	var buf bytes.Buffer
	sw := NewStreamWriter(&buf, nil, "resp_1", "m")
	sw.EnableReasoningSummary()
	_ = sw.Send(ir.StreamEvent{Kind: ir.EvThinking, Delta: "think"})
	_ = sw.Send(ir.StreamEvent{Kind: ir.EvText, Delta: "hi"})
	_ = sw.Send(ir.StreamEvent{Kind: ir.EvDone, Stop: ir.StopEnd})

	events := collectEvents(t, buf.String())
	var sawDelta, sawDone bool
	var terminal map[string]any
	for _, ev := range events {
		switch ev["type"] {
		case "response.reasoning_summary_text.delta":
			sawDelta = ev["delta"] == "think"
		case "response.reasoning_summary_text.done":
			sawDone = ev["text"] == "think"
		case "response.completed":
			terminal = ev
		}
	}
	if !sawDelta || !sawDone {
		t.Fatalf("reasoning summary events missing: delta=%v done=%v", sawDelta, sawDone)
	}
	resp, _ := terminal["response"].(map[string]any)
	output, _ := resp["output"].([]any)
	if len(output) < 2 {
		t.Fatalf("terminal output = %#v, want reasoning + message", output)
	}
	first, _ := output[0].(map[string]any)
	if first["type"] != "reasoning" {
		t.Fatalf("first output type = %v, want reasoning", first["type"])
	}
}

func TestBP375ReasoningDroppedWithoutRequest(t *testing.T) {
	var buf bytes.Buffer
	sw := NewStreamWriter(&buf, nil, "resp_1", "m")
	_ = sw.Send(ir.StreamEvent{Kind: ir.EvThinking, Delta: "think"})
	_ = sw.Send(ir.StreamEvent{Kind: ir.EvText, Delta: "hi"})
	_ = sw.Send(ir.StreamEvent{Kind: ir.EvDone, Stop: ir.StopEnd})
	if strings.Contains(buf.String(), "reasoning_summary") {
		t.Fatal("reasoning events leaked without reasoning.summary")
	}
}

func TestBP375ParseReasoningSummary(t *testing.T) {
	req, err := ParseRequest([]byte(`{"model":"m","input":"hi","reasoning":{"effort":"high","summary":"auto"}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if req.RequestedEffort != "high" || req.ReasoningSummary != "auto" {
		t.Fatalf("effort=%q summary=%q", req.RequestedEffort, req.ReasoningSummary)
	}
	req, err = ParseRequest([]byte(`{"model":"m","input":"hi","reasoning":{"effort":"high","summary":"none"}}`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if req.ReasoningSummary != "" {
		t.Fatalf("summary none should disable, got %q", req.ReasoningSummary)
	}
}
