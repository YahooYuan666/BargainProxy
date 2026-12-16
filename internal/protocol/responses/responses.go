// Package responses implements the OpenAI Responses API surface: parsing
// `input`/`instructions` into IR, and rendering both the non-streamed
// response object and the evented SSE state machine
// (response.created -> in_progress -> output_item.added ->
// content_part.added -> output_text.delta* -> output_text.done ->
// output_item.done -> response.completed).
package responses

import (
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"bargainproxy/internal/ir"
	"bargainproxy/internal/sessionfp"
)

// Request is the wire shape of POST /v1/responses (the subset we support).
type Request struct {
	Model        string          `json:"model"`
	Input        json.RawMessage `json:"input"` // string | []item
	Instructions string          `json:"instructions,omitempty"`
	Tools        []WireTool      `json:"tools,omitempty"`
	ToolChoice   any             `json:"tool_choice,omitempty"`
	Stream       bool            `json:"stream,omitempty"`
	MaxOutput    int             `json:"max_output_tokens,omitempty"`
	Temperature  *float64        `json:"temperature,omitempty"`
	TopP         *float64        `json:"top_p,omitempty"`
	Reasoning    *WireReasoning  `json:"reasoning,omitempty"`
	// ParallelToolCalls mirrors OpenAI: false means the client cannot run
	// parallel tool rounds. Carried into IR so serial-only agents keep serial.
	ParallelToolCalls *bool          `json:"parallel_tool_calls,omitempty"`
	Metadata          map[string]any `json:"metadata,omitempty"`
	PreviousID        string         `json:"previous_response_id,omitempty"`
	Store             *bool          `json:"store,omitempty"`
	// Stop is the Responses `stop` field: a string or an array of strings.
	// It used to be dropped entirely (BP-335, sub2api #8963), so an upstream
	// that honours stop sequences returned the marker AND the text after it.
	Stop json.RawMessage `json:"stop,omitempty"`
	// Text carries the structured-output format (text.format). Only
	// text.format is read; the rest of the block is not implemented.
	Text *WireText `json:"text,omitempty"`
	// Truncation asks the server to fit an over-long input. This gateway
	// cannot truncate, so "auto" is refused honestly instead of silently
	// sending the full input into a context-overflow error.
	Truncation string `json:"truncation,omitempty"`
	// Include asks for extra output fields (e.g. reasoning.encrypted_content).
	// The gateway can produce none of them; they are named in the log rather
	// than failing the request, because clients commonly send include
	// unconditionally.
	Include []string `json:"include,omitempty"`
}

// WireText is the Responses `text` block. Only `format` (structured output)
// is read; other subfields are not implemented and stay silent.
type WireText struct {
	Format *WireTextFormat `json:"format,omitempty"`
}

// WireTextFormat is Responses' structured-output shape:
// {"type":"json_schema","name":...,"schema":...} or {"type":"json_object"}.
type WireTextFormat struct {
	Type   string         `json:"type"`
	Name   string         `json:"name,omitempty"`
	Schema map[string]any `json:"schema,omitempty"`
	Strict bool           `json:"strict,omitempty"`
}

// WireReasoning carries the Responses reasoning effort.
type WireReasoning struct {
	Effort  string `json:"effort,omitempty"`
	Summary string `json:"summary,omitempty"`
}

// customToolNote is appended to a bridged custom tool's description so the
// model puts the complete raw freeform text into the single `input` argument.
const customToolNote = "Freeform custom tool: put the complete raw text input in the `input` string field; the client restores it verbatim."

// customToolInput extracts the raw custom-tool input from the bridged chat
// function arguments ({"input":"..."}). Anything else falls back to the
// arguments string itself so bytes are never lost.
func customToolInput(args string) string {
	var v struct {
		Input *string `json:"input"`
	}
	if json.Unmarshal([]byte(args), &v) == nil && v.Input != nil {
		return *v.Input
	}
	return args
}

// WireTool: Responses uses flat {"type":"function","name":...,"parameters":...}.
type WireTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name,omitempty"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

// knownRequestFields are the keys this ingress implements. Anything else is
// dropped by encoding/json without a word; naming it in the log is how a
// caller learns that text.format/include/truncation never left the gateway.
var knownRequestFields = map[string]bool{
	"model": true, "input": true, "instructions": true, "tools": true,
	"tool_choice": true, "stream": true, "max_output_tokens": true,
	"temperature": true, "top_p": true, "reasoning": true, "metadata": true,
	"previous_response_id": true, "store": true, "stop": true,
	"parallel_tool_calls": true, "text": true, "truncation": true, "include": true,
}

func warnUnknownFields(body []byte) {
	var raw map[string]json.RawMessage
	if json.Unmarshal(body, &raw) != nil {
		return
	}
	var dropped []string
	for k := range raw {
		if !knownRequestFields[k] {
			dropped = append(dropped, k)
		}
	}
	if len(dropped) == 0 {
		return
	}
	sort.Strings(dropped)
	log.Printf("responses: ignoring request field(s) this gateway does not implement: %s", strings.Join(dropped, ", "))
}

// ParseRequest converts a Responses request into IR.
func ParseRequest(body []byte) (*ir.ChatRequest, error) {
	warnUnknownFields(body)
	var w Request
	if err := json.Unmarshal(body, &w); err != nil {
		return nil, fmt.Errorf("responses: parse request: %w", err)
	}
	// The gateway is stateless: it cannot reconstruct the omitted prefix of a
	// previous_response_id chain. Silently ignoring the id would drop context
	// and produce wrong answers, so fail loudly and ask for the full history.
	if strings.TrimSpace(w.PreviousID) != "" {
		return nil, fmt.Errorf("responses: previous_response_id is not supported (stateless gateway); send the full input history")
	}
	req := &ir.ChatRequest{
		Model:       strings.TrimSpace(w.Model),
		Stream:      w.Stream,
		Temperature: w.Temperature,
		TopP:        w.TopP,
		MaxTokens:   w.MaxOutput,
	}
	// BP-335: carry `stop` through. Responses accepts a string or an array;
	// the chat ingress has parsed both forms for a long time (chat.go:165) —
	// this surface simply never read the field.
	if stops, err := parseStopSequences(w.Stop); err != nil {
		return nil, fmt.Errorf("responses: stop: %w", err)
	} else if len(stops) > 0 {
		req.Stop = stops
	}
	if w.Reasoning != nil && w.Reasoning.Effort != "" {
		req.RequestedEffort = w.Reasoning.Effort
	}
	if w.Reasoning != nil && w.Reasoning.Summary != "" && w.Reasoning.Summary != "none" {
		req.ReasoningSummary = w.Reasoning.Summary
	}
	if w.Text != nil && w.Text.Format != nil {
		switch w.Text.Format.Type {
		case "json_schema":
			req.ResponseFormat = &ir.ResponseFormat{
				Type:   "json_schema",
				Name:   w.Text.Format.Name,
				Schema: w.Text.Format.Schema,
				Strict: w.Text.Format.Strict,
			}
		case "json_object":
			req.ResponseFormat = &ir.ResponseFormat{Type: "json_object"}
		}
	}
	// truncation=auto asks the server to trim an over-long input. This
	// gateway does not do server-side truncation, and silently ignoring the
	// request makes the caller blame the model for a context overflow. Refuse
	// it plainly; truncation=disabled (the default) changes nothing.
	switch strings.ToLower(strings.TrimSpace(w.Truncation)) {
	case "", "disabled":
	case "auto":
		return nil, fmt.Errorf("responses: truncation=\"auto\" is not supported (this gateway does not truncate the input); send a shorter input or set truncation=\"disabled\"")
	default:
		return nil, fmt.Errorf("responses: invalid truncation %q (want \"auto\" or \"disabled\")", w.Truncation)
	}
	// include names extra OUTPUT fields (reasoning.encrypted_content,
	// message.output_text.logprobs, file_search_call.results). The gateway
	// produces none of them; name the loss in the log rather than failing the
	// request, because clients commonly send include unconditionally.
	if len(w.Include) > 0 {
		log.Printf("responses: ignoring include entries this gateway cannot produce: %s", strings.Join(w.Include, ", "))
	}
	if w.Instructions != "" {
		req.Messages = append(req.Messages, ir.Message{Role: ir.RoleSystem, Content: []ir.ContentPart{{Kind: "text", Text: w.Instructions}}})
	}
	msgs, err := parseInput(w.Input)
	if err != nil {
		return nil, err
	}
	req.Messages = append(req.Messages, msgs...)
	for _, t := range w.Tools {
		switch t.Type {
		case "", "function":
			req.Tools = append(req.Tools, ir.ToolDef{Name: t.Name, Description: t.Description, Parameters: t.Parameters})
		case "custom":
			// 2026-12-16 scan (Coding2API 42f30efb / new-api f165fba6): a
			// Responses freeform tool (Codex apply_patch, type "custom") is
			// bridged to a chat function taking one string `input`; the
			// Responses egress restores a call by name as custom_tool_call.
			name := strings.TrimSpace(t.Name)
			if name == "" {
				continue
			}
			desc := t.Description
			if desc != "" {
				desc += "\n\n"
			}
			desc += customToolNote
			req.Tools = append(req.Tools, ir.ToolDef{
				Name:        name,
				Description: desc,
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"input": map[string]any{"type": "string"},
					},
					"required":             []string{"input"},
					"additionalProperties": false,
				},
			})
			if req.CustomTools == nil {
				req.CustomTools = map[string]bool{}
			}
			req.CustomTools[name] = true
		}
	}
	req.ToolChoice, req.ToolChoiceName, req.DisableParallel = ir.NormalizeToolChoice(w.ToolChoice)
	if w.ParallelToolCalls != nil && !*w.ParallelToolCalls {
		req.DisableParallel = true
	}
	// Session identity, three-level fallback: explicit metadata ids →
	// cache_control marked part digest → system/instructions + first-user
	// prefix digest. Model-independent, so switching models mid-conversation
	// keeps the binding.
	req.SessionKey = sessionKeyFrom(w.Metadata)
	if req.SessionKey == "" {
		req.SessionKey = cacheControlKey(w.Input)
	}
	if req.SessionKey == "" {
		req.SessionKey = sessionfp.FromMessages(req.Messages)
	}
	return req, nil
}

// cacheControlKey scans input content parts for the first cache_control
// marker and returns its digest (level-2 session identity). Empty when no
// part is marked.
func cacheControlKey(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		return ""
	}
	for _, item := range items {
		parts, ok := item["content"].([]any)
		if !ok {
			continue
		}
		for _, p := range parts {
			m, ok := p.(map[string]any)
			if !ok {
				continue
			}
			if v, ok := m["cache_control"]; !ok || v == nil {
				continue
			}
			if t, ok := m["text"].(string); ok && t != "" {
				return sessionfp.CacheControl(t)
			}
		}
	}
	return ""
}

// parseStopSequences accepts the two shapes the Responses `stop` field takes —
// a bare string or an array of strings — and returns the non-empty entries.
// An absent/empty field yields no sequences. A malformed value is an error
// rather than a silent drop: forwarding a request whose stop sequences were
// quietly discarded produces output the client explicitly asked not to see.
func parseStopSequences(raw json.RawMessage) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		if single == "" {
			return nil, nil
		}
		return []string{single}, nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		out := make([]string, 0, len(list))
		for _, s := range list {
			if s != "" {
				out = append(out, s)
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("must be a string or an array of strings")
}

func sessionKeyFrom(metadata map[string]any) string {
	if metadata == nil {
		return ""
	}
	for _, key := range []string{"conversation_id", "session_id"} {
		if v, ok := metadata[key].(string); ok && v != "" {
			return "meta:" + v
		}
	}
	if raw, ok := metadata["user_id"].(string); ok && raw != "" {
		var parsed struct {
			SessionID string `json:"session_id"`
		}
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil && parsed.SessionID != "" {
			return "user:" + parsed.SessionID
		}
	}
	return ""
}

// parseInput handles input as a plain string or an item array. Item forms:
// {role, content} messages (content: string or parts), function_call,
// function_call_output.
func parseInput(raw json.RawMessage) ([]ir.Message, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if s == "" {
			return nil, nil
		}
		return []ir.Message{{Role: ir.RoleUser, Content: []ir.ContentPart{{Kind: "text", Text: s}}}}, nil
	}
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("responses: input: %w", err)
	}
	var out []ir.Message
	for _, item := range items {
		typ, _ := item["type"].(string)
		switch typ {
		case "function_call":
			callID, _ := item["call_id"].(string)
			name, _ := item["name"].(string)
			args, _ := item["arguments"].(string)
			out = appendAssistant(out, ir.Message{
				Role:      ir.RoleAssistant,
				ToolCalls: []ir.ToolCall{{ID: callID, Name: name, Arguments: args}},
			})
		case "custom_tool_call":
			// Bridged freeform tool call: the raw input rides in the chat
			// function's single `input` argument.
			callID, _ := item["call_id"].(string)
			name, _ := item["name"].(string)
			if name == "" {
				return nil, fmt.Errorf("responses: custom_tool_call.name must be a non-empty string")
			}
			input := ""
			if v, present := item["input"]; present && v != nil {
				s, ok := v.(string)
				if !ok {
					return nil, fmt.Errorf("responses: custom_tool_call.input must be a string")
				}
				input = s
			}
			args, _ := json.Marshal(map[string]string{"input": input})
			out = appendAssistant(out, ir.Message{
				Role:      ir.RoleAssistant,
				ToolCalls: []ir.ToolCall{{ID: callID, Name: name, Arguments: string(args)}},
			})
		case "function_call_output", "custom_tool_call_output":
			callID, _ := item["call_id"].(string)
			text := outputTextOf(item)
			// BP-335 (sub2api #8929): VS Code / Codex send IDE context as a
			// STANDALONE function_call_output with NO call_id (the active file,
			// the selection, the open tabs). As a tool message it has no call to
			// pair with, so RepairToolPairing drops it as an orphan and the
			// model silently never sees the context. With no call_id there is
			// nothing tool-shaped about it — carry it as plain user text.
			if callID == "" {
				if text != "" {
					out = append(out, ir.Message{Role: ir.RoleUser, Content: []ir.ContentPart{{Kind: "text", Text: text}}})
				}
				continue
			}
			out = append(out, ir.Message{Role: ir.RoleTool, ToolCallID: callID, Content: []ir.ContentPart{{Kind: "text", Text: text}}})
		case "reasoning", "item_reference":
			// Reasoning items carry provider-encrypted state that only the
			// issuing Responses backend can replay; the gateway has no
			// equivalent. Dropping is safe — treating them as messages would
			// inject an empty user turn and make upstreams reject the request
			// (BP-69).
			continue
		default:
			role, _ := item["role"].(string)
			parts, err := parseContent(item["content"])
			if err != nil {
				return nil, err
			}
			// Unknown item shapes must never become empty messages. A message
			// with no usable content is not a turn the upstream can use.
			if len(parts) == 0 {
				continue
			}
			r := ir.RoleUser
			if role == "assistant" {
				r = ir.RoleAssistant
			} else if role == "system" || role == "developer" {
				r = ir.RoleSystem
			}
			if role == "assistant" {
				out = appendAssistant(out, ir.Message{Role: ir.RoleAssistant, Content: parts})
				continue
			}
			out = append(out, ir.Message{Role: r, Content: parts})
		}
	}
	return out, nil
}

// appendAssistant merges adjacent assistant items into ONE assistant message:
// Codex sends reasoning / message / function_call / custom_tool_call as SEPARATE
// consecutive items, and one chat assistant turn with text + tool_calls is what
// the upstream expects (2026-12-16 scan, Coding2API 42f30efb).
func appendAssistant(out []ir.Message, m ir.Message) []ir.Message {
	if n := len(out); n > 0 && out[n-1].Role == ir.RoleAssistant {
		prev := &out[n-1]
		prev.Content = append(prev.Content, m.Content...)
		prev.ToolCalls = append(prev.ToolCalls, m.ToolCalls...)
		prev.Thinking = append(prev.Thinking, m.Thinking...)
		return out
	}
	return append(out, m)
}

// outputTextOf renders a *_call_output item's output field as text: a string
// as is, anything else as compact JSON.
func outputTextOf(item map[string]any) string {
	switch ov := item["output"].(type) {
	case string:
		return ov
	case nil:
		return ""
	default:
		if b, err := json.Marshal(ov); err == nil {
			return string(b)
		}
		return ""
	}
}

func parseContent(content any) ([]ir.ContentPart, error) {
	switch cv := content.(type) {
	case string:
		if cv == "" {
			return nil, nil
		}
		return []ir.ContentPart{{Kind: "text", Text: cv}}, nil
	case []any:
		var parts []ir.ContentPart
		for _, item := range cv {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			typ, _ := m["type"].(string)
			switch typ {
			case "input_text", "output_text", "text":
				if t, _ := m["text"].(string); t != "" {
					parts = append(parts, ir.ContentPart{Kind: "text", Text: t})
				}
			case "input_image", "image_url":
				if u, _ := m["image_url"].(string); strings.HasPrefix(u, "data:") {
					if meta, data, ok := splitDataURL(u); ok {
						parts = append(parts, ir.ContentPart{Kind: "image", ImageMIME: meta, ImageB64: ir.StdBase64(data)})
					}
				} else if u, _ := m["image_url"].(string); u != "" {
					parts = append(parts, ir.ContentPart{Kind: "image_url_unsupported", Text: u})
				}
			}
		}
		return parts, nil
	default:
		return nil, nil
	}
}

func splitDataURL(u string) (string, string, bool) {
	if !strings.HasPrefix(u, "data:") {
		return "", "", false
	}
	rest := strings.TrimPrefix(u, "data:")
	comma := strings.Index(rest, ",")
	if comma < 0 {
		return "", "", false
	}
	meta, data := rest[:comma], rest[comma+1:]
	meta = strings.TrimSuffix(meta, ";base64")
	if meta == "" {
		meta = "application/octet-stream"
	}
	return meta, data, true
}

// --- rendering ---

// ResponseObject is the non-streamed response body.
type ResponseObject struct {
	ID         string `json:"id"`
	Object     string `json:"object"`
	CreatedAt  int64  `json:"created_at"`
	Status     string `json:"status"`
	Model      string `json:"model"`
	Output     []any  `json:"output"`
	OutputText string `json:"output_text,omitempty"`
	Usage      *Usage `json:"usage,omitempty"`
	// IncompleteDetails (BP-181) names why a turn ended incomplete.
	IncompleteDetails *IncompleteDetails `json:"incomplete_details,omitempty"`
}

// IncompleteDetails is the Responses API's standard truncation reason shape.
type IncompleteDetails struct {
	Reason string `json:"reason"`
}

// Usage is the Responses usage shape.
type Usage struct {
	InputTokens         int                  `json:"input_tokens"`
	InputTokensDetails  *InputTokensDetails  `json:"input_tokens_details,omitempty"`
	OutputTokens        int                  `json:"output_tokens"`
	OutputTokensDetails *OutputTokensDetails `json:"output_tokens_details,omitempty"`
	TotalTokens         int                  `json:"total_tokens"`
}

// InputTokensDetails carries the prefix-cache subset. ZCode reads
// input_tokens_details.cached_tokens; omitting it makes every hit look like a
// miss on the client side (BP-69).
type InputTokensDetails struct {
	CachedTokens int `json:"cached_tokens"`
}

// OutputTokensDetails carries the reasoning-token subset.
type OutputTokensDetails struct {
	ReasoningTokens int `json:"reasoning_tokens"`
}

func usageFromIR(u ir.Usage) *Usage {
	out := &Usage{
		InputTokens:  u.InputTokens,
		OutputTokens: u.OutputTokens,
		TotalTokens:  u.InputTokens + u.OutputTokens,
	}
	if u.CacheKnown {
		out.InputTokensDetails = &InputTokensDetails{CachedTokens: u.CachedInputTokens}
	}
	if u.ReasoningTokens > 0 {
		out.OutputTokensDetails = &OutputTokensDetails{ReasoningTokens: u.ReasoningTokens}
	}
	return out
}

// Render builds a non-streamed response object.
func Render(id, model string, createdAt int64, resp *ir.ChatResponse, outputText string) *ResponseObject {
	return RenderWithCustom(id, model, createdAt, resp, outputText, nil)
}

// RenderWithCustom is Render plus the set of Responses `custom` (freeform)
// tool names bridged on ingress: a call to one of them is restored as a
// `custom_tool_call` item carrying the raw input (2026-12-16 scan).
func RenderWithCustom(id, model string, createdAt int64, resp *ir.ChatResponse, outputText string, custom map[string]bool) *ResponseObject {
	out := &ResponseObject{
		ID:        id,
		Object:    "response",
		CreatedAt: createdAt,
		Status:    "completed",
		Model:     model,
	}
	// BP-181: a length-capped turn reports incomplete/max_output_tokens
	// instead of a completed status that claims the answer is whole.
	// 2026-12-16 scan (sub2api f80c2771 PR #9411): a content-filter refusal is
	// the same "not a finished answer" — report incomplete/content_filter
	// instead of completed, so the client knows the model was filtered.
	// (Refusal text carrying is a separate item; here only the status.)
	if resp != nil {
		switch resp.StopReason {
		case ir.StopLength:
			out.Status = "incomplete"
			out.IncompleteDetails = &IncompleteDetails{Reason: "max_output_tokens"}
		case ir.StopContentFilter:
			out.Status = "incomplete"
			out.IncompleteDetails = &IncompleteDetails{Reason: "content_filter"}
		}
	}
	// BP-350 (magpie 33b04b64, #7565): a function_call with "name":"" is
	// replayed by the client and 400s the turn — and every later turn of the
	// session. Drop it; the reply then ends as an ordinary turn if nothing
	// callable is left.
	_, _, calls := ir.SplitNameless(resp.Message.ToolCalls)
	// A tool-only turn has no assistant message. Appending an empty
	// output_text item before the function_call items makes clients render an
	// empty answer and is not what the Chat→Responses reference emits.
	// A filtered turn with no text must not get a synthetic empty message
	// either: the incomplete status is the honest output.
	filteredNoText := resp != nil && resp.StopReason == ir.StopContentFilter && outputText == ""
	if (outputText != "" || len(calls) == 0) && !filteredNoText {
		msgItem := map[string]any{
			"type":   "message",
			"id":     "msg_" + id,
			"status": "completed",
			"role":   "assistant",
			"content": []map[string]any{
				{"type": "output_text", "text": outputText, "annotations": []any{}},
			},
		}
		out.Output = append(out.Output, msgItem)
	}
	for _, tc := range calls {
		if custom[tc.Name] {
			out.Output = append(out.Output, map[string]any{
				"type":    "custom_tool_call",
				"id":      "ctc_" + tc.ID,
				"call_id": tc.ID,
				"name":    tc.Name,
				"input":   customToolInput(tc.Arguments),
				"status":  "completed",
			})
			continue
		}
		out.Output = append(out.Output, map[string]any{
			"type":      "function_call",
			"id":        "fc_" + tc.ID,
			"call_id":   tc.ID,
			"name":      tc.Name,
			"arguments": tc.Arguments,
			"status":    "completed",
		})
	}
	out.OutputText = outputText
	out.Usage = usageFromIR(resp.Usage)
	return out
}

// ErrorBody is the Responses-compatible error envelope (same as OpenAI).
type ErrorBody struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code,omitempty"`
		// A far quota wall is not a rate limit: the client must not sleep the
		// whole Retry-After. OpenAI's usage-limit shape names the reset.
		ResetsAt        int64 `json:"resets_at,omitempty"`
		ResetsInSeconds int64 `json:"resets_in_seconds,omitempty"`
	} `json:"error"`
}

// RenderRateLimit builds the "you hit your usage limit" envelope for a far
// reset (BP-375).
func RenderRateLimit(message string, resetAt time.Time) *ErrorBody {
	e := RenderError("usage_limit_reached", message)
	e.Error.Code = "insufficient_quota"
	if !resetAt.IsZero() {
		e.Error.ResetsAt = resetAt.Unix()
		if d := int64(time.Until(resetAt).Seconds()); d > 0 {
			e.Error.ResetsInSeconds = d
		}
	}
	return e
}

// RenderError builds the error envelope.
func RenderError(kind, message string) *ErrorBody {
	e := &ErrorBody{}
	e.Error.Type = kind
	e.Error.Message = message
	return e
}

// RenderContextOverflow builds the envelope for "the prompt did not fit".
//
// BP-244 (magpie 2cca1117, #4425): the code must be `context_length_exceeded`.
// That is the one code Codex acts on — it compacts and retries. With any other
// code (we used to send `upstream_error` with a bad_request class) Codex
// treated it as an unexpected failure, resent the identical oversized body five
// times ("reconnecting 5/5"), and never compacted. The type is
// `invalid_request_error` because the request, not the account or the gateway,
// is what did not fit.
func RenderContextOverflow(message string) *ErrorBody {
	e := RenderError("invalid_request_error", message)
	e.Error.Code = "context_length_exceeded"
	return e
}
