package responses

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"bargainproxy/internal/ir"
)

func TestBP375ParallelToolCalls(t *testing.T) {
	body := []byte(`{"model":"m","input":"hi","parallel_tool_calls":false}`)
	req, err := ParseRequest(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !req.DisableParallel {
		t.Fatal("parallel_tool_calls:false must set DisableParallel")
	}
}

func TestBP375RenderToolOnlySkipsEmptyMessage(t *testing.T) {
	resp := &ir.ChatResponse{
		Message:    ir.Message{ToolCalls: []ir.ToolCall{{ID: "call_1", Name: "f", Arguments: "{}"}}},
		StopReason: ir.StopToolUse,
	}
	out := Render("resp", "m", 1, resp, "")
	if len(out.Output) != 1 {
		t.Fatalf("output items = %d, want 1 function_call", len(out.Output))
	}
	item, _ := out.Output[0].(map[string]any)
	if item["type"] != "function_call" {
		t.Fatalf("item type = %v, want function_call", item["type"])
	}
}

// BP-375: the terminal response event must carry the output items, not [].
func TestBP375TerminalEventCarriesOutput(t *testing.T) {
	var buf bytes.Buffer
	sw := NewStreamWriter(&buf, nil, "resp_1", "m")
	if err := sw.Send(ir.StreamEvent{Kind: ir.EvText, Delta: "hello"}); err != nil {
		t.Fatal(err)
	}
	if err := sw.Send(ir.StreamEvent{Kind: ir.EvDone, Stop: ir.StopEnd}); err != nil {
		t.Fatal(err)
	}
	text := buf.String()
	idx := strings.LastIndex(text, "event: response.completed")
	if idx < 0 {
		t.Fatalf("no response.completed in %s", text)
	}
	line := ""
	for _, l := range strings.Split(text[idx:], "\n") {
		if strings.HasPrefix(l, "data: ") {
			line = strings.TrimPrefix(l, "data: ")
			break
		}
	}
	var ev struct {
		Response struct {
			Output []map[string]any `json:"output"`
		} `json:"response"`
	}
	if err := json.Unmarshal([]byte(line), &ev); err != nil {
		t.Fatalf("terminal json: %v (%s)", err, line)
	}
	if len(ev.Response.Output) == 0 {
		t.Fatal("response.completed output is empty")
	}
	if ev.Response.Output[0]["type"] != "message" {
		t.Fatalf("first output type = %v", ev.Response.Output[0]["type"])
	}
}
