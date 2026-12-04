package qoder

import (
	"strings"

	"bargainproxy/internal/driver/streamx"
	"bargainproxy/internal/ir"
)

// structuredToolName is the single tool the upstream Qoder plugin injects to
// carry a JSON-schema answer (magpie plugins qoder 0.2.86 a7b7cea). Qoder's
// wire does not honor a bare response_format, so the schema is exposed as a
// forced tool call and its arguments become the answer text.
const structuredToolName = "StructuredOutput"

// structuredPlan is how one structured-output request is delivered on Qoder's
// wire:
//
//   - Inject: the schema becomes the StructuredOutput tool and the request
//     forces tool_choice=required. When the model calls it, the driver turns
//     the arguments into the response text and suppresses the tool call.
//   - SystemHint: Qoder cannot force a tool here (json_object, a non-object
//     schema, or the caller already brought tools), so the instruction is
//     appended to the system message instead.
//
// A zero plan means "no structured output requested".
type structuredPlan struct {
	Inject     bool
	Schema     map[string]any
	SystemHint string
}

// structuredOutputPlan mirrors the upstream plugin's decision. Only a
// json_schema whose top level is an object, and only when the caller brought
// no tools of its own, can be forced through the StructuredOutput tool.
func structuredOutputPlan(req *ir.ChatRequest) structuredPlan {
	rf := req.ResponseFormat
	if rf == nil {
		return structuredPlan{}
	}
	if rf.Type == "json_schema" && len(req.Tools) == 0 && schemaIsObject(rf.Schema) {
		return structuredPlan{Inject: true, Schema: rf.Schema}
	}
	return structuredPlan{SystemHint: structuredJSONHint(rf.Type)}
}

// schemaIsObject reports whether a JSON schema describes an object. Qoder can
// only force the StructuredOutput tool for object schemas; everything else
// falls back to the system instruction.
func schemaIsObject(schema map[string]any) bool {
	if schema == nil {
		return false
	}
	if t, _ := schema["type"].(string); strings.EqualFold(t, "object") {
		return true
	}
	// A schema that names only `properties` is an object in practice.
	_, hasProps := schema["properties"]
	return hasProps
}

func structuredJSONHint(formatType string) string {
	if formatType == "json_object" {
		return "Return exactly one JSON object as the entire response. Do not add prose or markdown fences."
	}
	return "Return exactly one JSON value that conforms to the requested JSON schema as the entire response. Do not add prose or markdown fences."
}

// applyStructuredOutput mutates the OpenAI-shaped payload from irPayload.
// It runs before the messages are extracted and before applyToolConfig, so
// both the injected tool and the system hint reach the wire.
func applyStructuredOutput(payload map[string]any, plan structuredPlan) {
	if plan.Inject {
		tools, _ := payload["tools"].([]any)
		tools = append(tools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        structuredToolName,
				"description": "Return the final answer as a JSON object matching the requested schema.",
				"parameters":  plan.Schema,
			},
		})
		payload["tools"] = tools
		payload["tool_choice"] = "required"
		return
	}
	if plan.SystemHint != "" {
		appendSystemHint(payload, plan.SystemHint)
	}
}

// appendSystemHint joins the instruction to the first system message, or adds
// one at the head when the caller sent no system message.
func appendSystemHint(payload map[string]any, hint string) {
	msgs, _ := payload["messages"].([]any)
	for _, m := range msgs {
		mm, ok := m.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := mm["role"].(string); role != string(ir.RoleSystem) {
			continue
		}
		switch c := mm["content"].(type) {
		case string:
			if strings.TrimSpace(c) == "" {
				mm["content"] = hint
			} else {
				mm["content"] = c + "\n\n" + hint
			}
		case []any:
			mm["content"] = append(c, map[string]any{"type": "text", "text": hint})
		default:
			mm["content"] = hint
		}
		return
	}
	sys := map[string]any{"role": string(ir.RoleSystem), "content": hint}
	payload["messages"] = append([]any{sys}, msgs...)
}

// structuredArgsFromCalls picks the answer text from the folded tool calls.
// The forced call is named StructuredOutput; if the model ignored the forcing
// and called something else, its arguments are still the best JSON we have.
func structuredArgsFromCalls(calls []streamx.FoldedCall) string {
	for _, c := range calls {
		if strings.EqualFold(c.Name, structuredToolName) && c.Args != "" {
			return c.Args
		}
	}
	if len(calls) > 0 {
		return calls[0].Args
	}
	return ""
}
