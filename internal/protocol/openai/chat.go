// Package openai implements the OpenAI Chat Completions protocol: request
// parsing into IR, and response/SSE rendering from IR. It also handles the
// OpenAI Responses API surface in responses.go.
package openai

import (
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"

	"bargainproxy/internal/ir"
	"bargainproxy/internal/sessionfp"
)

// ChatRequest is the wire shape of POST /v1/chat/completions (subset we
// support: text, images, tools, reasoning effort, stream options).
type ChatRequest struct {
	Model         string        `json:"model"`
	Messages      []WireMessage `json:"messages"`
	Tools         []WireTool    `json:"tools,omitempty"`
	ToolChoice    any           `json:"tool_choice,omitempty"`
	Temperature   *float64      `json:"temperature,omitempty"`
	TopP          *float64      `json:"top_p,omitempty"`
	MaxTokens     int           `json:"max_tokens,omitempty"`
	MaxCompletion int           `json:"max_completion_tokens,omitempty"`
	// n / logprobs change the response SHAPE. This gateway serves one choice
	// and cannot emit logprobs; silently collapsing n>1 to one choice is the
	// inconsistency, so the ingress rejects them honestly.
	N               *int           `json:"n,omitempty"`
	Logprobs        *bool          `json:"logprobs,omitempty"`
	TopLogprobs     *int           `json:"top_logprobs,omitempty"`
	Stop            any            `json:"stop,omitempty"` // string | []string
	Stream          bool           `json:"stream,omitempty"`
	StreamOptions   *StreamOptions `json:"stream_options,omitempty"`
	ReasoningEffort string         `json:"reasoning_effort,omitempty"`
	// Reasoning carries the Responses-style {"effort": "..."} object some
	// Chat clients (OpenRouter shape, magpie adb5bcf7) send instead of the
	// flat reasoning_effort. Same meaning, alternate wire spelling.
	Reasoning *WireReasoning `json:"reasoning,omitempty"`
	// ParallelToolCalls is OpenAI's explicit switch. false must reach
	// DisableParallel so an agent that needs serial tool rounds does not get
	// a parallel batch it cannot execute.
	ParallelToolCalls *bool          `json:"parallel_tool_calls,omitempty"`
	Metadata          map[string]any `json:"metadata,omitempty"`
	ConversationID    string         `json:"conversation_id,omitempty"`
	PromptCacheKey    string         `json:"prompt_cache_key,omitempty"`
	Thinking          *WireThinking  `json:"thinking,omitempty"`
	// ResponseFormat asks the model for JSON output. It used to be dropped at
	// this struct (and logged as unknown); it now rides IR so Qoder's
	// StructuredOutput trick can honor it. Other drivers still ignore it.
	ResponseFormat *WireResponseFormat `json:"response_format,omitempty"`
}

// WireResponseFormat is OpenAI's response_format: {"type":"json_schema",
// "json_schema":{"name":...,"schema":...,"strict":...}} or {"type":"json_object"}.
type WireResponseFormat struct {
	Type       string `json:"type"`
	JSONSchema *struct {
		Name   string         `json:"name"`
		Schema map[string]any `json:"schema"`
		Strict bool           `json:"strict,omitempty"`
	} `json:"json_schema,omitempty"`
}

// StreamOptions mirrors OpenAI's include_usage.
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage,omitempty"`
}

// WireReasoning is the reasoning:{effort} object form (OpenRouter-style Chat
// clients send it beside or instead of reasoning_effort).
type WireReasoning struct {
	Effort string `json:"effort,omitempty"`
}

// WireThinking accepts Anthropic-style thinking blocks some clients send.
type WireThinking struct {
	Type         string `json:"type,omitempty"`
	BudgetTokens int    `json:"budget_tokens,omitempty"`
}

// WireMessage is the OpenAI message shape (content string or array).
type WireMessage struct {
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content,omitempty"`
	ToolCalls  []WireToolCall  `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Name       string          `json:"name,omitempty"`
	// Reasoning fields some clients send back on assistant turns (BP-159):
	// DeepSeek/Grok Build use reasoning_content, WorkBuddy's own converter
	// sets reasoning, and some SDKs wrap the text in reasoning_details.
	ReasoningContent  string          `json:"reasoning_content,omitempty"`
	Reasoning         string          `json:"reasoning,omitempty"`
	ReasoningTextData string          `json:"reasoning_text,omitempty"`
	ReasoningDetails  json.RawMessage `json:"reasoning_details,omitempty"`
}

// ReasoningText normalizes the three reasoning shapes into one text. The
// first the client set wins (plugins wb 7f99447e), and a details array
// contributes its text entries.
func (m *WireMessage) ReasoningText() string {
	if m.ReasoningContent != "" {
		return m.ReasoningContent
	}
	if m.Reasoning != "" {
		return m.Reasoning
	}
	if m.ReasoningTextData != "" {
		return m.ReasoningTextData
	}
	if len(m.ReasoningDetails) == 0 {
		return ""
	}
	var details []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(m.ReasoningDetails, &details) != nil {
		return ""
	}
	for _, d := range details {
		if d.Text != "" {
			return d.Text
		}
	}
	return ""
}

// ReasoningBlocks parses reasoning_details into replayable thinking blocks,
// carrying each entry's signature. The Chat wire has no other field for a
// Gemini thoughtSignature, so this is where a client sends it back.
func (m *WireMessage) ReasoningBlocks() []ir.ThinkingBlock {
	if len(m.ReasoningDetails) == 0 {
		return nil
	}
	var details []struct {
		Type      string `json:"type"`
		Text      string `json:"text"`
		Signature string `json:"signature"`
	}
	if json.Unmarshal(m.ReasoningDetails, &details) != nil {
		return nil
	}
	var out []ir.ThinkingBlock
	for _, d := range details {
		if d.Text != "" || d.Signature != "" {
			out = append(out, ir.ThinkingBlock{Text: d.Text, Signature: d.Signature})
		}
	}
	return out
}

// hasThinkingSignature reports whether any block carries an upstream
// signature. Without one, reasoning_details text keeps its old behaviour
// (Reasoning only) instead of being replayed as a thinking block.
func hasThinkingSignature(blocks []ir.ThinkingBlock) bool {
	for _, b := range blocks {
		if b.Signature != "" {
			return true
		}
	}
	return false
}

// WireToolCall is an assistant tool call in wire form.
type WireToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// WireTool is a tool declaration.
type WireTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description,omitempty"`
		Parameters  map[string]any `json:"parameters,omitempty"`
	} `json:"function"`
}

// knownRequestFields are the top-level keys ChatRequest declares. Anything
// else in the body is dropped by encoding/json without a word, which is how a
// caller's response_format used to disappear: the client set a JSON-mode
// constraint, got plain prose back, and nothing anywhere said the field never
// left the gateway.
var knownRequestFields = map[string]bool{
	"model": true, "messages": true, "tools": true, "tool_choice": true,
	"temperature": true, "top_p": true, "max_tokens": true,
	"max_completion_tokens": true, "stop": true, "stream": true,
	"stream_options": true, "reasoning_effort": true, "reasoning": true, "metadata": true,
	"conversation_id": true, "prompt_cache_key": true, "thinking": true,
	"parallel_tool_calls": true, "n": true, "logprobs": true, "top_logprobs": true,
	"response_format": true,
}

// warnUnknownFields names the request keys this gateway cannot honour, so the
// loss is visible in the log instead of silent. It only names them: receiving
// a field is not an error, and rejecting the request over one the caller
// considers optional would be worse than ignoring it.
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
	log.Printf("openai: ignoring request field(s) this gateway does not implement: %s", strings.Join(dropped, ", "))
}

// ParseChatRequest converts a wire request into IR.
func ParseChatRequest(body []byte) (*ir.ChatRequest, error) {
	warnUnknownFields(body)
	var w ChatRequest
	if err := json.Unmarshal(body, &w); err != nil {
		return nil, fmt.Errorf("openai: parse request: %w", err)
	}
	if w.N != nil && *w.N > 1 {
		return nil, fmt.Errorf("openai: n>1 is not supported (this gateway returns one choice); omit n or set n=1")
	}
	if w.Logprobs != nil && *w.Logprobs {
		return nil, fmt.Errorf("openai: logprobs is not supported; omit it or set logprobs=false")
	}
	if w.TopLogprobs != nil && *w.TopLogprobs > 0 {
		return nil, fmt.Errorf("openai: top_logprobs is not supported; omit it or set it to 0")
	}
	effort := strings.TrimSpace(w.ReasoningEffort)
	if effort == "" && w.Reasoning != nil {
		effort = strings.TrimSpace(w.Reasoning.Effort)
	}
	req := &ir.ChatRequest{
		Model:           strings.TrimSpace(w.Model),
		Stream:          w.Stream,
		Temperature:     w.Temperature,
		TopP:            w.TopP,
		RequestedEffort: effort,
	}
	if w.MaxCompletion > 0 {
		req.MaxTokens = w.MaxCompletion
	} else {
		req.MaxTokens = w.MaxTokens
	}
	switch v := w.Stop.(type) {
	case string:
		if v != "" {
			req.Stop = []string{v}
		}
	case []any:
		for _, s := range v {
			if str, ok := s.(string); ok && str != "" {
				req.Stop = append(req.Stop, str)
			}
		}
	case []string:
		// Strongly-typed callers (convert paths reusing the wire struct)
		// hand over []string directly; JSON decoding always produces []any,
		// but the typed branch used to be dropped silently (new-api bc795cc).
		for _, s := range v {
			if s != "" {
				req.Stop = append(req.Stop, s)
			}
		}
	}
	if w.Thinking != nil && (w.Thinking.Type == "enabled" || w.Thinking.BudgetTokens > 0) {
		req.Thinking = &ir.ThinkingConfig{Enabled: true, BudgetTokens: w.Thinking.BudgetTokens}
	}
	for _, m := range w.Messages {
		msg := ir.Message{Role: ir.Role(m.Role)}
		if msg.Role == "developer" {
			msg.Role = ir.RoleSystem
		}
		parts, err := parseContent(m.Role, w.Model, m.Content)
		if err != nil {
			return nil, err
		}
		msg.Content = parts
		for _, tc := range m.ToolCalls {
			msg.ToolCalls = append(msg.ToolCalls, ir.ToolCall{ID: tc.ID, Name: tc.Function.Name, Arguments: tc.Function.Arguments})
		}
		msg.ToolCallID = m.ToolCallID
		msg.ToolName = m.Name
		msg.Reasoning = m.ReasoningText()
		// A signature-bearing reasoning_details entry is a replayable thought
		// block; ordinary reasoning text stays in Reasoning only (no driver
		// behaviour change unless the upstream actually signed it).
		if msg.Role == ir.RoleAssistant {
			if blocks := m.ReasoningBlocks(); hasThinkingSignature(blocks) {
				msg.Thinking = blocks
			}
		}
		req.Messages = append(req.Messages, msg)
	}
	for _, t := range w.Tools {
		if t.Type != "" && t.Type != "function" {
			continue
		}
		req.Tools = append(req.Tools, ir.ToolDef{Name: t.Function.Name, Description: t.Function.Description, Parameters: t.Function.Parameters})
	}
	req.ToolChoice, req.ToolChoiceName, req.DisableParallel = ir.NormalizeToolChoice(w.ToolChoice)
	if w.ParallelToolCalls != nil && !*w.ParallelToolCalls {
		req.DisableParallel = true
	}
	req.ResponseFormat = responseFormatFromChat(w.ResponseFormat)
	// Session identity, three-level fallback: explicit ids → cache_control
	// marked part digest → system+first-user prefix digest. Model-independent
	// so switching models inside a conversation keeps the binding.
	req.SessionKey = SessionKeyFrom(w.Metadata, w.ConversationID, w.PromptCacheKey)
	if req.SessionKey == "" {
		req.SessionKey = cacheControlKey(w.Messages)
	}
	if req.SessionKey == "" {
		req.SessionKey = sessionfp.FromMessages(req.Messages)
	}
	req.Raw = map[string]any{
		"include_usage": w.StreamOptions != nil && w.StreamOptions.IncludeUsage,
	}
	return req, nil
}

// responseFormatFromChat folds OpenAI's response_format into the IR shape.
// An unknown type is ignored: the key stops being "unknown" for the log, but
// it still changes nothing downstream.
func responseFormatFromChat(rf *WireResponseFormat) *ir.ResponseFormat {
	if rf == nil {
		return nil
	}
	switch rf.Type {
	case "json_schema":
		if rf.JSONSchema == nil {
			return nil
		}
		return &ir.ResponseFormat{
			Type:   "json_schema",
			Name:   rf.JSONSchema.Name,
			Schema: rf.JSONSchema.Schema,
			Strict: rf.JSONSchema.Strict,
		}
	case "json_object":
		return &ir.ResponseFormat{Type: "json_object"}
	}
	return nil
}

// SessionKeyFrom extracts an explicit session identity from OpenAI-side
// fields: metadata.user_id JSON (Claude-Code style), conversation_id, or
// prompt_cache_key. Empty when the client gave nothing stable.
func SessionKeyFrom(metadata map[string]any, conversationID, promptCacheKey string) string {
	if conversationID != "" {
		return "conv:" + conversationID
	}
	if md, ok := metadata["user_id"]; ok {
		switch v := md.(type) {
		case string:
			if sid := parseSessionFromUserID(v); sid != "" {
				return "user:" + sid
			}
		}
	}
	if promptCacheKey != "" {
		return "pck:" + promptCacheKey
	}
	return ""
}

func parseSessionFromUserID(raw string) string {
	var parsed struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err == nil && parsed.SessionID != "" {
		return parsed.SessionID
	}
	return ""
}

// cacheControlKey scans message content parts in document order for the
// first part carrying a cache_control marker and returns its digest. The
// first client-placed cache breakpoint is the stable prompt anchor; later
// breakpoints move with the conversation tail every turn. Empty when no
// part is marked (most OpenAI-native clients never mark).
func cacheControlKey(msgs []WireMessage) string {
	for _, m := range msgs {
		var parts []map[string]any
		if err := json.Unmarshal(m.Content, &parts); err != nil {
			continue // plain-string content cannot carry markers
		}
		for _, p := range parts {
			if v, ok := p["cache_control"]; !ok || v == nil {
				continue
			}
			if t, ok := p["text"].(string); ok && t != "" {
				return sessionfp.CacheControl(t)
			}
		}
	}
	return ""
}

func parseContent(role, model string, raw json.RawMessage) ([]ir.ContentPart, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	// String form.
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if s == "" {
			return nil, nil
		}
		return []ir.ContentPart{{Kind: "text", Text: s}}, nil
	}
	// Array form.
	var arr []map[string]any
	if err := json.Unmarshal(raw, &arr); err != nil {
		return nil, fmt.Errorf("openai: message content: %w", err)
	}
	var out []ir.ContentPart
	for _, item := range arr {
		typ, _ := item["type"].(string)
		switch typ {
		case "text", "input_text", "output_text":
			if t, ok := item["text"].(string); ok && t != "" {
				out = append(out, ir.ContentPart{Kind: "text", Text: t})
			}
		case "image_url":
			iu, _ := item["image_url"].(map[string]any)
			url, _ := iu["url"].(string)
			if url == "" {
				continue
			}
			if mime, b64, ok := ParseDataURL(url); ok {
				out = append(out, ir.ContentPart{Kind: "image", ImageMIME: mime, ImageB64: ir.StdBase64(b64)})
			}
			// External http(s) image URLs are rejected upstream-side by
			// policy (no server-side fetching). We keep them as a marker so
			// the gateway can produce a clear protocol error.
			if strings.HasPrefix(url, "http://") || strings.HasPrefix(url, "https://") {
				out = append(out, ir.ContentPart{Kind: "image_url_unsupported", Text: url})
			}
		default:
			// BP-277 (traework2api-panel a45bd4e): blocks the upstreams do not
			// understand (input_audio etc. — astrbot stuffs QQ voice straight
			// into content) used to vanish without a word, so a voice-only
			// message reached Trae as content:null and died as 4001 while the
			// client believed the model had heard it. Say what was dropped.
			log.Printf("WARN: openai ingress dropped unsupported content block type %q (role=%s model=%s)", typ, role, model)
		}
	}
	return out, nil
}

// ParseDataURL splits a data: URL into (mime, base64).
func ParseDataURL(u string) (string, string, bool) {
	if !strings.HasPrefix(u, "data:") {
		return "", "", false
	}
	rest := strings.TrimPrefix(u, "data:")
	comma := strings.Index(rest, ",")
	if comma < 0 {
		return "", "", false
	}
	meta, data := rest[:comma], rest[comma+1:]
	if !strings.HasSuffix(meta, ";base64") {
		return "", "", false
	}
	mime := strings.TrimSuffix(meta, ";base64")
	if mime == "" {
		mime = "application/octet-stream"
	}
	return mime, data, true
}

// --- response rendering ---

// ChatCompletion is the non-streamed response body.
type ChatCompletion struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   *Usage   `json:"usage,omitempty"`
}

// Choice is one completion choice.
type Choice struct {
	Index        int          `json:"index"`
	Message      *RespMessage `json:"message,omitempty"`
	Delta        *RespDelta   `json:"delta,omitempty"`
	// Logprobs is emitted as an explicit null (this gateway never returns
	// probabilities) so strict OpenAI-schema clients that require the key
	// do not reject the response.
	Logprobs     any     `json:"logprobs"`
	FinishReason *string `json:"finish_reason"`
}

// RespMessage is the assistant message in non-streamed form.
type RespMessage struct {
	Role             string            `json:"role"`
	Content          string            `json:"content,omitempty"`
	ReasoningContent string            `json:"reasoning_content,omitempty"`
	ReasoningDetails []ReasoningDetail `json:"reasoning_details,omitempty"`
	ToolCalls        []RespToolCall    `json:"tool_calls,omitempty"`
}

// RespDelta is the streaming delta shape.
type RespDelta struct {
	Role             string            `json:"role,omitempty"`
	Content          string            `json:"content,omitempty"`
	ReasoningContent string            `json:"reasoning_content,omitempty"`
	ReasoningDetails []ReasoningDetail `json:"reasoning_details,omitempty"`
	ToolCalls        []RespToolCall    `json:"tool_calls,omitempty"`
}

// ReasoningDetail is one reasoning_details entry. Signature carries the
// upstream's opaque proof (Gemini thoughtSignature) so an OpenAI Chat client
// can store it with the conversation and send it back on the next turn; the
// Chat wire has no other field for it.
type ReasoningDetail struct {
	Type      string `json:"type"`
	Text      string `json:"text,omitempty"`
	Signature string `json:"signature,omitempty"`
}

// RespToolCall is the OpenAI tool_call render shape.
type RespToolCall struct {
	Index    *int   `json:"index,omitempty"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments,omitempty"`
	} `json:"function"`
}

// Usage is the OpenAI usage block.
type Usage struct {
	PromptTokens            int                      `json:"prompt_tokens"`
	CompletionTokens        int                      `json:"completion_tokens"`
	TotalTokens             int                      `json:"total_tokens"`
	PromptTokensDetails     *PromptTokensDetails     `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails *CompletionTokensDetails `json:"completion_tokens_details,omitempty"`
}

// PromptTokensDetails carries the prefix-cache subset (ZCode reads
// prompt_tokens_details.cached_tokens).
type PromptTokensDetails struct {
	CachedTokens int `json:"cached_tokens"`
}

// CompletionTokensDetails carries the reasoning-token subset.
type CompletionTokensDetails struct {
	ReasoningTokens int `json:"reasoning_tokens"`
}

// UsageFromIR converts normalized usage. Cache accounting is emitted only
// when the upstream reported it (unknown must stay absent — BP-53/BP-69).
func UsageFromIR(u ir.Usage) *Usage {
	out := &Usage{
		PromptTokens:     u.InputTokens,
		CompletionTokens: u.OutputTokens,
		TotalTokens:      u.InputTokens + u.OutputTokens,
	}
	if u.CacheKnown {
		out.PromptTokensDetails = &PromptTokensDetails{CachedTokens: u.CachedInputTokens}
	}
	if u.ReasoningTokens > 0 {
		out.CompletionTokensDetails = &CompletionTokensDetails{ReasoningTokens: u.ReasoningTokens}
	}
	return out
}

// FinishReason translates the normalized stop reason into the OpenAI wire
// vocabulary. IR uses Anthropic's word for a tool round ("tool_use"); OpenAI
// spells the same state "tool_calls". Emitting the raw IR value made strict
// clients reject a perfectly complete tool round — OpenMausBot throws
// "provider tool calls were truncated or malformed" for any finish_reason
// other than "tool_calls"/"stop" (BP-216).
func FinishReason(r ir.StopReason) string {
	switch r {
	case ir.StopLength:
		return "length"
	case ir.StopToolUse:
		return "tool_calls"
	case ir.StopContentFilter:
		return "content_filter"
	case ir.StopEnd:
		return "stop"
	default:
		return "stop"
	}
}

// RenderCompletion renders a full ChatCompletion.
func RenderCompletion(id, model string, created int64, resp *ir.ChatResponse) *ChatCompletion {
	named, nameless, calls := ir.SplitNameless(resp.Message.ToolCalls)
	finish := FinishReason(ir.ReplyStopForNameless(resp.StopReason, named, nameless))
	msg := &RespMessage{Role: "assistant", Content: textOf(resp.Message.Content)}
	// Aggregated reasoning surfaces as reasoning_content — DeepSeek-style
	// clients expect it in non-streamed completions too (BP-41).
	if resp.Thinking != "" {
		msg.ReasoningContent = resp.Thinking
	}
	// The Gemini thoughtSignature has no field of its own on the Chat wire;
	// reasoning_details is where an OpenAI-compatible client can carry it back.
	if resp.ThinkingSignature != "" {
		msg.ReasoningDetails = []ReasoningDetail{{
			Type: "text", Text: resp.Thinking, Signature: resp.ThinkingSignature,
		}}
	}
	for _, tc := range calls {
		var rtc RespToolCall
		rtc.ID = tc.ID
		rtc.Type = "function"
		rtc.Function.Name = tc.Name
		rtc.Function.Arguments = tc.Arguments
		msg.ToolCalls = append(msg.ToolCalls, rtc)
	}
	return &ChatCompletion{
		ID:      id,
		Object:  "chat.completion",
		Created: created,
		Model:   model,
		Choices: []Choice{{Index: 0, Message: msg, FinishReason: &finish}},
		Usage:   UsageFromIR(resp.Usage),
	}
}

// Chunk is the streamed response shape.
type Chunk struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   *Usage   `json:"usage,omitempty"`
}

// RenderChunk renders one streaming chunk.
func RenderChunk(id, model string, created int64, delta *RespDelta, finish *string) *Chunk {
	return &Chunk{
		ID:      id,
		Object:  "chat.completion.chunk",
		Created: created,
		Model:   model,
		Choices: []Choice{{Index: 0, Delta: delta, FinishReason: finish}},
	}
}

// ReasoningDetailsDelta builds the one delta that carries a thinking signature
// to a Chat client. It is emitted once, at the end of the stream, because the
// signature is only known after the thought text has streamed.
func ReasoningDetailsDelta(text, signature string) *RespDelta {
	return &RespDelta{ReasoningDetails: []ReasoningDetail{{
		Type: "text", Text: text, Signature: signature,
	}}}
}

// RenderUsageChunk renders the final usage-only chunk (include_usage).
// ChatGPT accepts choices:[] here, but strict OpenAI-compatible clients
// (Google Antigravity style) reject a chunk with no choices; one empty delta
// choice is the compatible shape upstream hubs converged on.
func RenderUsageChunk(id, model string, created int64, u *Usage) *Chunk {
	return &Chunk{ID: id, Object: "chat.completion.chunk", Created: created, Model: model,
		Choices: []Choice{{Index: 0, Delta: &RespDelta{}}}, Usage: u}
}

// ErrorBody is the OpenAI error envelope.
type ErrorBody struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    any    `json:"code,omitempty"`
		Param   string `json:"param,omitempty"`
	} `json:"error"`
}

// RenderError builds the OpenAI error envelope.
func RenderError(message, typ string, code any) *ErrorBody {
	e := &ErrorBody{}
	e.Error.Message = message
	e.Error.Type = typ
	e.Error.Code = code
	return e
}

func textOf(parts []ir.ContentPart) string {
	var b strings.Builder
	for _, p := range parts {
		if p.Kind == "text" {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}
