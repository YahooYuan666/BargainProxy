package qoder

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bargainproxy/internal/config"
	"bargainproxy/internal/driver"
	"bargainproxy/internal/driver/streamx"
	"bargainproxy/internal/ir"
	"bargainproxy/internal/model"
)

func TestBP375StructuredPlan(t *testing.T) {
	// json_schema object + no caller tools -> inject the tool.
	req := &ir.ChatRequest{ResponseFormat: &ir.ResponseFormat{Type: "json_schema", Schema: map[string]any{"type": "object"}}}
	if p := structuredOutputPlan(req); !p.Inject || p.Schema == nil {
		t.Fatalf("object schema = %+v, want inject", p)
	}
	// A schema that names only properties is still an object.
	req = &ir.ChatRequest{ResponseFormat: &ir.ResponseFormat{Type: "json_schema", Schema: map[string]any{"properties": map[string]any{}}}}
	if p := structuredOutputPlan(req); !p.Inject {
		t.Fatalf("properties-only schema = %+v, want inject", p)
	}
	// Caller tools present -> cannot force tool_choice, fall back to a hint.
	req = &ir.ChatRequest{
		ResponseFormat: &ir.ResponseFormat{Type: "json_schema", Schema: map[string]any{"type": "object"}},
		Tools:          []ir.ToolDef{{Name: "f"}},
	}
	if p := structuredOutputPlan(req); p.Inject || p.SystemHint == "" {
		t.Fatalf("caller tools = %+v, want system hint", p)
	}
	// json_object -> hint.
	req = &ir.ChatRequest{ResponseFormat: &ir.ResponseFormat{Type: "json_object"}}
	if p := structuredOutputPlan(req); p.Inject || !strings.Contains(p.SystemHint, "JSON object") {
		t.Fatalf("json_object = %+v, want system hint", p)
	}
	// Non-object schema -> hint.
	req = &ir.ChatRequest{ResponseFormat: &ir.ResponseFormat{Type: "json_schema", Schema: map[string]any{"type": "array"}}}
	if p := structuredOutputPlan(req); p.Inject {
		t.Fatalf("array schema = %+v, want hint", p)
	}
	// No format -> zero plan.
	if p := structuredOutputPlan(&ir.ChatRequest{}); p.Inject || p.SystemHint != "" {
		t.Fatalf("no format = %+v", p)
	}
}

func TestBP375ApplyStructuredOutput(t *testing.T) {
	payload := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	applyStructuredOutput(payload, structuredPlan{Inject: true, Schema: map[string]any{"type": "object"}})
	if payload["tool_choice"] != "required" {
		t.Fatalf("tool_choice = %v, want required", payload["tool_choice"])
	}
	tools, _ := payload["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %v", tools)
	}
	fn, _ := tools[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != structuredToolName {
		t.Fatalf("injected tool = %v", fn)
	}

	// No system message -> prepend one.
	payload = map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	applyStructuredOutput(payload, structuredPlan{SystemHint: "JSON ONLY"})
	msgs, _ := payload["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("messages = %v", msgs)
	}
	if sys, _ := msgs[0].(map[string]any); sys["role"] != "system" || sys["content"] != "JSON ONLY" {
		t.Fatalf("prepended system = %v", sys)
	}

	// Existing system message -> append to it.
	payload = map[string]any{"messages": []any{map[string]any{"role": "system", "content": "sys"}}}
	applyStructuredOutput(payload, structuredPlan{SystemHint: "JSON ONLY"})
	msgs, _ = payload["messages"].([]any)
	if got, _ := msgs[0].(map[string]any)["content"].(string); !strings.Contains(got, "sys") || !strings.Contains(got, "JSON ONLY") {
		t.Fatalf("appended system = %q", got)
	}
}

func TestBP375StructuredArgsFromCalls(t *testing.T) {
	if got := structuredArgsFromCalls([]streamx.FoldedCall{{Slot: 0, Name: structuredToolName, Args: `{"a":1}`}}); got != `{"a":1}` {
		t.Fatalf("named call = %q", got)
	}
	if got := structuredArgsFromCalls([]streamx.FoldedCall{{Slot: 0, Name: "Other", Args: `{"b":2}`}}); got != `{"b":2}` {
		t.Fatalf("other call = %q", got)
	}
	if got := structuredArgsFromCalls(nil); got != "" {
		t.Fatalf("no calls = %q", got)
	}
}

// decodeQoderBody reverses gatewayEncode so a test can read what reached the
// upstream.
func decodeQoderBody(t *testing.T, enc string) []byte {
	t.Helper()
	std := make([]byte, len(enc))
	for i, ch := range []byte(enc) {
		if !c2sOK[ch] {
			t.Fatalf("char out of alphabet: %q", ch)
		}
		std[i] = c2s[ch]
	}
	n := len(std)
	a := n / 3
	orig := make([]byte, n)
	copy(orig[:a], std[n-a:])
	copy(orig[a:n-a], std[a:n-a])
	copy(orig[n-a:], std[:a])
	decoded, err := base64.StdEncoding.DecodeString(string(orig))
	if err != nil {
		t.Fatalf("decode body: %v", err)
	}
	return decoded
}

// BP-375 end-to-end: a json_schema request must reach the upstream as the
// forced StructuredOutput tool, and its streamed arguments must come back to
// the client as plain text with no tool-call events.
func TestBP375StructuredStreamEndToEnd(t *testing.T) {
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/algo/api/v3/user/jobToken":
			fmt.Fprint(w, jobTokenJSON)
		case "/algo/api/v2/model/list":
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"error":"fallback"}`)
		case "/algo/api/v2/service/pro/sse/agent_chat_generation":
			gotBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			inner := map[string]any{
				"choices": []any{map[string]any{
					"delta": map[string]any{
						"tool_calls": []any{map[string]any{
							"index": 0, "id": "call_1",
							"function": map[string]any{"name": structuredToolName, "arguments": `{"name":"Ada"}`},
						}},
					},
					"finish_reason": "tool_calls",
				}},
			}
			innerRaw, _ := json.Marshal(inner)
			outer, _ := json.Marshal(map[string]any{"body": string(innerRaw), "statusCodeValue": 200})
			fmt.Fprintf(w, "data: %s\n\n", outer)
			fmt.Fprintln(w, "data: [DONE]")
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	d := New(config.QoderSettings{Enabled: true, GatewayBase: srv.URL, OpenBase: srv.URL, MaxInFlight: 1}, nil)
	acc := &model.Account{ID: "qoder:u1", CredsJSON: []byte(`{"pat":"pt-test","machine_id":"m","machine_token":"mt","machine_type":"mtype"}`)}
	call := driver.ChatCall{
		Account:       acc,
		UpstreamModel: "GLM-5.3",
		Request: &ir.ChatRequest{
			Model:    "GLM-5.3",
			Messages: []ir.Message{{Role: ir.RoleUser, Content: []ir.ContentPart{{Kind: "text", Text: "hi"}}}},
			Stream:   true,
			ResponseFormat: &ir.ResponseFormat{
				Type:   "json_schema",
				Name:   "person",
				Schema: map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}}},
			},
		},
	}
	var text strings.Builder
	toolStarts := 0
	resp, err := d.Stream(context.Background(), call, func(ev ir.StreamEvent) error {
		switch ev.Kind {
		case ir.EvText:
			text.WriteString(ev.Delta)
		case ir.EvToolStart:
			toolStarts++
		}
		return nil
	})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if text.String() != `{"name":"Ada"}` {
		t.Fatalf("text = %q, want the tool arguments", text.String())
	}
	if toolStarts != 0 {
		t.Fatalf("tool starts = %d, want 0 (suppressed)", toolStarts)
	}
	if resp.StopReason != ir.StopEnd {
		t.Fatalf("stop = %s, want stop", resp.StopReason)
	}
	if len(resp.Message.ToolCalls) != 0 {
		t.Fatalf("tool calls leaked: %+v", resp.Message.ToolCalls)
	}
	if len(resp.Message.Content) != 1 || resp.Message.Content[0].Text != `{"name":"Ada"}` {
		t.Fatalf("content = %+v", resp.Message.Content)
	}

	plain := string(decodeQoderBody(t, string(gotBody)))
	if !strings.Contains(plain, structuredToolName) {
		t.Fatalf("upstream body has no %s tool: %s", structuredToolName, plain)
	}
	if !strings.Contains(plain, `"tool_choice":"required"`) {
		t.Fatalf("upstream body has no forced tool_choice: %s", plain)
	}
}
