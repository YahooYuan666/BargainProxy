// 2026-12-16 上游巡检 P2-1（Coding2API 42f30efb / new-api f165fba6）：Responses
// 面的 `type:"custom"` 自由文本工具（Codex apply_patch 等）以前整套被丢：
// 定义不进 IR、custom_tool_call(_output) 进不了历史、出站只渲染 function_call。
// 现在桥接成单参数 input:string 的 chat function，出口按名称集合还原。
package responses

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"bargainproxy/internal/ir"
)

func TestScan1216ParseCustomToolAndItems(t *testing.T) {
	body := []byte(`{
	  "model":"m",
	  "input":[
	    {"type":"message","role":"user","content":[{"type":"input_text","text":"patch it"}]},
	    {"type":"message","role":"assistant","content":[{"type":"output_text","text":"applying"}]},
	    {"type":"custom_tool_call","call_id":"call_c1","name":"apply_patch","input":"*** Begin Patch\n-x\n+y\n*** End Patch"},
	    {"type":"custom_tool_call_output","call_id":"call_c1","output":"done"}
	  ],
	  "tools":[
	    {"type":"function","name":"f","parameters":{"type":"object"}},
	    {"type":"custom","name":"apply_patch","description":"patch files"}
	  ]
	}`)
	req, err := ParseRequest(body)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !req.CustomTools["apply_patch"] || req.CustomTools["f"] {
		t.Fatalf("CustomTools = %v", req.CustomTools)
	}
	var custom *ir.ToolDef
	for i := range req.Tools {
		if req.Tools[i].Name == "apply_patch" {
			custom = &req.Tools[i]
		}
	}
	if custom == nil {
		t.Fatalf("custom tool not bridged: %+v", req.Tools)
	}
	if !strings.Contains(custom.Description, "input") {
		t.Fatalf("description missing the input hint: %q", custom.Description)
	}
	props, _ := custom.Parameters["properties"].(map[string]any)
	if _, ok := props["input"]; !ok {
		t.Fatalf("parameters = %v, want single input:string property", custom.Parameters)
	}

	// Messages: user; then assistant message + custom_tool_call MERGED into one
	// assistant message (text + tool call); then tool output.
	if len(req.Messages) != 3 {
		t.Fatalf("messages = %d: %+v", len(req.Messages), req.Messages)
	}
	asst := req.Messages[1]
	if asst.Role != ir.RoleAssistant || len(asst.ToolCalls) != 1 || len(asst.Content) != 1 {
		t.Fatalf("assistant message not merged: %+v", asst)
	}
	tc := asst.ToolCalls[0]
	if tc.Name != "apply_patch" || tc.ID != "call_c1" {
		t.Fatalf("tool call = %+v", tc)
	}
	var args map[string]string
	if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
		t.Fatalf("bridged arguments = %q: %v", tc.Arguments, err)
	}
	if args["input"] != "*** Begin Patch\n-x\n+y\n*** End Patch" {
		t.Fatalf("raw input lost: %q", args["input"])
	}
	if req.Messages[2].Role != ir.RoleTool || req.Messages[2].ToolCallID != "call_c1" {
		t.Fatalf("custom_tool_call_output not mapped to tool: %+v", req.Messages[2])
	}
}

func TestScan1216ParseCustomToolRejectsNonStringInput(t *testing.T) {
	body := []byte(`{"model":"m","input":[{"type":"custom_tool_call","call_id":"c","name":"ap","input":123}]}`)
	if _, err := ParseRequest(body); err == nil {
		t.Fatal("non-string custom_tool_call.input must be refused, not coerced")
	}
}

func TestScan1216RenderCustomToolCall(t *testing.T) {
	resp := &ir.ChatResponse{
		StopReason: ir.StopToolUse,
		Message: ir.Message{Role: ir.RoleAssistant, ToolCalls: []ir.ToolCall{
			{ID: "call_c1", Name: "apply_patch", Arguments: `{"input":"*** Begin Patch\n*** End Patch"}`},
			{ID: "call_f1", Name: "f", Arguments: `{"x":1}`},
		}},
	}
	out := RenderWithCustom("resp_1", "m", 1, resp, "", map[string]bool{"apply_patch": true})
	if len(out.Output) != 2 {
		t.Fatalf("output = %+v", out.Output)
	}
	custom, _ := out.Output[0].(map[string]any)
	if custom["type"] != "custom_tool_call" || custom["input"] != "*** Begin Patch\n*** End Patch" || custom["call_id"] != "call_c1" {
		t.Fatalf("custom item = %+v", custom)
	}
	fn, _ := out.Output[1].(map[string]any)
	if fn["type"] != "function_call" || fn["arguments"] != `{"x":1}` {
		t.Fatalf("function item = %+v", fn)
	}
}

func TestScan1216StreamCustomToolEvents(t *testing.T) {
	var buf bytes.Buffer
	sw := NewStreamWriter(&buf, nil, "resp_1", "m")
	sw.SetCustomTools(map[string]bool{"apply_patch": true})
	events := []ir.StreamEvent{
		{Kind: ir.EvToolStart, ToolIndex: 0, ToolCall: &ir.ToolCall{ID: "call_c1", Name: "apply_patch"}},
		{Kind: ir.EvToolArgs, ToolIndex: 0, Delta: `{"input":`},
		{Kind: ir.EvToolArgs, ToolIndex: 0, Delta: `"*** Begin Patch\n*** End Patch"`},
		{Kind: ir.EvToolArgs, ToolIndex: 0, Delta: `}`},
		{Kind: ir.EvDone, Stop: ir.StopToolUse},
	}
	for _, ev := range events {
		if err := sw.Send(ev); err != nil {
			t.Fatalf("send: %v", err)
		}
	}
	out := buf.String()
	if strings.Contains(out, "response.function_call_arguments") {
		t.Fatalf("custom tool leaked function_call events:\n%s", out)
	}
	for _, want := range []string{
		"event: response.custom_tool_call_input.delta",
		"event: response.custom_tool_call_input.done",
		`"type":"custom_tool_call"`,
		`"input":"*** Begin Patch\n*** End Patch"`,
		`"id":"ctc_call_c1"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("stream missing %q:\n%s", want, out)
		}
	}
}
