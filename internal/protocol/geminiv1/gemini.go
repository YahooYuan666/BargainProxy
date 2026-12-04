// Package geminiv1 implements the native Gemini v1beta generateContent API
// surface: contents/systemInstruction parsing into IR and Gemini-shaped
// responses (streamed as ready-to-pass GenerateContentResponse JSON frames —
// no [DONE] sentinel, per protocol).
package geminiv1

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"bargainproxy/internal/ir"
	"bargainproxy/internal/sessionfp"
)

// GenerateRequest is the wire shape of :generateContent / :streamGenerateContent.
type GenerateRequest struct {
	Contents          []Content         `json:"contents"`
	SystemInstruction *Content          `json:"systemInstruction,omitempty"`
	Tools             []ToolGroup       `json:"tools,omitempty"`
	ToolConfig        *ToolConfig       `json:"toolConfig,omitempty"`
	GenerationConfig  *GenerationConfig `json:"generationConfig,omitempty"`
}

// Content is a Gemini content block.
type Content struct {
	Role  string `json:"role,omitempty"`
	Parts []Part `json:"parts"`
}

// Part is a Gemini part (text / inlineData / functionCall / functionResponse).
type Part struct {
	Text         string          `json:"text,omitempty"`
	Thought      bool            `json:"thought,omitempty"`
	InlineData   *Blob           `json:"inlineData,omitempty"`
	FunctionCall *FunctionCall   `json:"functionCall,omitempty"`
	FunctionResp *FunctionResult `json:"functionResponse,omitempty"`
}

// UnmarshalJSON accepts both spellings of the part keys: some clients emit
// snake_case, and encoding/json's case-folding does not cover the underscore
// (BP-271, CLIProxyAPI #7186/#7187; BP-335 extends it to the media keys,
// CLIProxyAPI 08098d24).
//
// BP-335 correction: the earlier comment here claimed "inlineData keeps its
// single camelCase form" and scoped the aliases to the two function keys.
// CLIProxyAPI 08098d24 (2026-11-22) shows real clients DO send `inline_data`
// (and `mime_type` inside it); without the alias the image was dropped by
// json.Unmarshal with no error, so the model silently never saw it.
func (p *Part) UnmarshalJSON(data []byte) error {
	type partAlias Part
	var a partAlias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*p = Part(a)
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil // not an object; the alias pass above already errored if it mattered
	}
	if p.FunctionCall == nil {
		if v, ok := raw["function_call"]; ok {
			var fc FunctionCall
			if err := json.Unmarshal(v, &fc); err == nil {
				p.FunctionCall = &fc
			}
		}
	}
	if p.FunctionResp == nil {
		if v, ok := raw["function_response"]; ok {
			var fr FunctionResult
			if err := json.Unmarshal(v, &fr); err == nil {
				p.FunctionResp = &fr
			}
		}
	}
	if p.InlineData == nil {
		if v, ok := raw["inline_data"]; ok {
			var b Blob
			if err := json.Unmarshal(v, &b); err == nil {
				p.InlineData = &b
			}
		}
	}
	return nil
}

// UnmarshalJSON accepts `mime_type` as well as `mimeType` inside an
// inlineData blob (BP-335, CLIProxyAPI 08098d24): the snake_case spelling was
// silently discarded, leaving the MIME type empty and the image unusable.
func (b *Blob) UnmarshalJSON(data []byte) error {
	type blobAlias Blob
	var a blobAlias
	if err := json.Unmarshal(data, &a); err != nil {
		return err
	}
	*b = Blob(a)
	if b.MIMEType != "" {
		return nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}
	if v, ok := raw["mime_type"]; ok {
		var s string
		if err := json.Unmarshal(v, &s); err == nil {
			b.MIMEType = s
		}
	}
	return nil
}

// normalizeGeminiRole maps a Gemini content role onto the IR's user/assistant
// split (BP-271, CLIProxyAPI #7186): explicit roles win — "model"/"assistant"
// is the model, "user"/"function"/"tool" is the user side, exactly the old
// mapping. An omitted or unrecognized role is inferred from the parts (a
// functionCall turn is the model asking for a tool, a functionResponse turn
// is the answer coming back) and otherwise alternates from the previous
// turn — the shape the Gemini API requires anyway, so a plain unlabeled
// exchange reads user/assistant instead of user/user.
func normalizeGeminiRole(raw string, parts []Part, prev ir.Role) ir.Role {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "model", "assistant":
		return ir.RoleAssistant
	case "user", "function", "tool":
		return ir.RoleUser
	}
	for _, p := range parts {
		if p.FunctionCall != nil {
			return ir.RoleAssistant
		}
	}
	for _, p := range parts {
		if p.FunctionResp != nil {
			return ir.RoleUser
		}
	}
	if prev == ir.RoleUser {
		return ir.RoleAssistant
	}
	return ir.RoleUser
}

// Blob is inline binary data.
type Blob struct {
	MIMEType string `json:"mimeType"`
	Data     string `json:"data"`
}

// FunctionCall is a model-issued function call.
type FunctionCall struct {
	ID   string         `json:"id,omitempty"`
	Name string         `json:"name"`
	Args map[string]any `json:"args"`
}

// FunctionResult is a function response.
type FunctionResult struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

// ToolGroup is the Gemini tools wrapper.
type ToolGroup struct {
	FunctionDeclarations []FunctionDeclaration `json:"functionDeclarations"`
}

// FunctionDeclaration is one function declaration.
type FunctionDeclaration struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

// ToolConfig carries the calling mode.
type ToolConfig struct {
	FunctionCallingConfig struct {
		Mode string `json:"mode,omitempty"`
	} `json:"functionCallingConfig"`
}

// GenerationConfig carries generation parameters.
type GenerationConfig struct {
	Temperature     *float64       `json:"temperature,omitempty"`
	TopP            *float64       `json:"topP,omitempty"`
	MaxOutputTokens int            `json:"maxOutputTokens,omitempty"`
	StopSequences   []string       `json:"stopSequences,omitempty"`
	ThinkingConfig  map[string]any `json:"thinkingConfig,omitempty"`
}

// ParseRequest converts a Gemini request into IR. sessionKey comes from the
// optional X-Session-Id header (Gemini has no in-body session field); the
// handler passes it in.
func ParseRequest(body []byte, sessionKey string) (*ir.ChatRequest, error) {
	var w GenerateRequest
	if err := json.Unmarshal(body, &w); err != nil {
		return nil, fmt.Errorf("gemini: parse request: %w", err)
	}
	req := &ir.ChatRequest{SessionKey: sessionKey}
	if w.SystemInstruction != nil {
		var text string
		for _, p := range w.SystemInstruction.Parts {
			text += p.Text
		}
		if text != "" {
			req.Messages = append(req.Messages, ir.Message{Role: ir.RoleSystem, Content: []ir.ContentPart{{Kind: "text", Text: text}}})
		}
	}
	type pendingCall struct {
		id, name string
		used     bool
	}
	var pending []pendingCall
	prevRole := ir.Role("")
	for ci, c := range w.Contents {
		var msg ir.Message
		if role := normalizeGeminiRole(c.Role, c.Parts, prevRole); role == ir.RoleAssistant {
			msg.Role = ir.RoleAssistant
			prevRole = role
		} else {
			msg.Role = ir.RoleUser
			prevRole = role
		}
		var results []ir.Message
		for pi, p := range c.Parts {
			switch {
			case p.Text != "":
				msg.Content = append(msg.Content, ir.ContentPart{Kind: "text", Text: p.Text})
			case p.InlineData != nil:
				msg.Content = append(msg.Content, ir.ContentPart{Kind: "image", ImageMIME: p.InlineData.MIMEType, ImageB64: ir.StdBase64(p.InlineData.Data)})
			case p.FunctionCall != nil:
				id := p.FunctionCall.ID
				if id == "" {
					id = fmt.Sprintf("gemini_call_%d_%d", ci, pi)
				}
				args, _ := json.Marshal(p.FunctionCall.Args)
				msg.ToolCalls = append(msg.ToolCalls, ir.ToolCall{ID: id, Name: p.FunctionCall.Name, Arguments: string(args)})
				pending = append(pending, pendingCall{id: id, name: p.FunctionCall.Name})
			case p.FunctionResp != nil:
				id := p.FunctionResp.ID
				for i := range pending {
					if !pending[i].used && ((id != "" && pending[i].id == id) || (id == "" && pending[i].name == p.FunctionResp.Name)) {
						id = pending[i].id
						pending[i].used = true
						break
					}
				}
				payload, _ := json.Marshal(p.FunctionResp.Response)
				results = append(results, ir.Message{Role: ir.RoleTool, ToolCallID: id, ToolName: p.FunctionResp.Name, Content: []ir.ContentPart{{Kind: "text", Text: string(payload)}}})
			}
		}
		req.Messages = append(req.Messages, results...)
		if len(msg.Content) > 0 || len(msg.ToolCalls) > 0 || len(results) == 0 {
			req.Messages = append(req.Messages, msg)
		}
	}
	for _, tg := range w.Tools {
		for _, fd := range tg.FunctionDeclarations {
			req.Tools = append(req.Tools, ir.ToolDef{Name: fd.Name, Description: fd.Description, Parameters: fd.Parameters})
		}
	}
	if w.GenerationConfig != nil {
		gc := w.GenerationConfig
		req.Temperature = gc.Temperature
		req.TopP = gc.TopP
		req.MaxTokens = gc.MaxOutputTokens
		req.Stop = gc.StopSequences
		if gc.ThinkingConfig != nil {
			req.Thinking = &ir.ThinkingConfig{Enabled: true}
			if b, ok := gc.ThinkingConfig["thinkingBudget"].(float64); ok {
				req.Thinking.BudgetTokens = int(b)
			}
			if lvl, ok := gc.ThinkingConfig["thinkingLevel"].(string); ok {
				req.Thinking.Level = strings.ToLower(lvl)
			}
			// Gemini opt-in: thought parts come back only when the client
			// asks for them (BP-41).
			if inc, ok := gc.ThinkingConfig["includeThoughts"].(bool); ok {
				req.Thinking.Include = inc
			}
		}
	}
	if w.ToolConfig != nil {
		req.ToolChoice, req.ToolChoiceName, req.DisableParallel = ir.NormalizeToolChoice(strings.ToLower(w.ToolConfig.FunctionCallingConfig.Mode))
	}
	// Session identity fallback: Gemini has no in-body session field, so a
	// missing X-Session-Id header falls back to the system+first-user prefix
	// digest (level 3), keeping the conversation on one account.
	if req.SessionKey == "" {
		req.SessionKey = sessionfp.FromMessages(req.Messages)
	}
	// The model comes from the URL path (:generateContent), filled by handler.
	return req, nil
}

// --- rendering ---

// Response is the Gemini response envelope (non-streamed).
type Response struct {
	Candidates    []Candidate    `json:"candidates"`
	UsageMetadata *UsageMetadata `json:"usageMetadata,omitempty"`
	ModelVersion  string         `json:"modelVersion,omitempty"`
}

// Candidate is one candidate in the response.
type Candidate struct {
	Content      Content `json:"content"`
	FinishReason string  `json:"finishReason"`
	Index        int     `json:"index"`
}

// UsageMetadata is the Gemini usage shape.
type UsageMetadata struct {
	PromptTokenCount        int `json:"promptTokenCount"`
	CandidatesTokenCount    int `json:"candidatesTokenCount"`
	TotalTokenCount         int `json:"totalTokenCount"`
	CachedContentTokenCount int `json:"cachedContentTokenCount,omitempty"`
	ThoughtsTokenCount      int `json:"thoughtsTokenCount,omitempty"`
}

// Render builds a non-streamed response from IR. includeThoughts mirrors the
// request's includeThoughts: thought parts are only added when the client
// opted in (BP-41).
func Render(model string, resp *ir.ChatResponse, includeThoughts bool) *Response {
	var parts []Part
	if includeThoughts && resp.Thinking != "" {
		parts = append(parts, Part{Text: resp.Thinking, Thought: true})
	}
	if text := textOf(resp.Message.Content); text != "" {
		parts = append(parts, Part{Text: text})
	}
	// BP-350 (magpie 33b04b64, #7565): a functionCall naming no function is
	// unusable — the client replays it and the turn (and every later one)
	// 400s. Drop it before rendering.
	named, nameless, calls := ir.SplitNameless(resp.Message.ToolCalls)
	for _, tc := range calls {
		var args map[string]any
		_ = json.Unmarshal([]byte(tc.Arguments), &args)
		if args == nil {
			args = map[string]any{}
		}
		parts = append(parts, Part{FunctionCall: &FunctionCall{ID: tc.ID, Name: tc.Name, Args: args}})
	}
	stop := resp.StopReason
	if nameless {
		stop = ir.ReplyStopForNameless(stop, named, nameless)
	}
	return &Response{
		ModelVersion: model,
		Candidates: []Candidate{{
			Content:      Content{Role: "model", Parts: parts},
			FinishReason: mapFinish(stop),
			Index:        0,
		}},
		UsageMetadata: &UsageMetadata{
			PromptTokenCount:     resp.Usage.InputTokens,
			CandidatesTokenCount: resp.Usage.OutputTokens,
			TotalTokenCount:      resp.Usage.InputTokens + resp.Usage.OutputTokens,
		},
	}
}

func mapFinish(r ir.StopReason) string {
	switch r {
	case ir.StopLength:
		return "MAX_TOKENS"
	case ir.StopContentFilter:
		return "SAFETY"
	default:
		return "STOP"
	}
}

// ErrorBody is the Google RPC error envelope.
type ErrorBody struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
		// Gemini CLI only stops retrying a 429 that carries RetryInfo; without
		// it a far quota wall is retried every few minutes (BP-375).
		Details []map[string]any `json:"details,omitempty"`
	} `json:"error"`
}

// RenderRateLimit builds a 429 with the google.rpc.RetryInfo detail a Gemini
// client reads as the real wait.
func RenderRateLimit(status int, state, message string, resetAt time.Time) *ErrorBody {
	e := RenderError(status, state, message)
	if !resetAt.IsZero() {
		secs := int64(time.Until(resetAt).Seconds())
		if secs < 1 {
			secs = 1
		}
		e.Error.Details = []map[string]any{{
			"@type":      "type.googleapis.com/google.rpc.RetryInfo",
			"retryDelay": fmt.Sprintf("%ds", secs),
		}}
	}
	return e
}

// RenderError builds a Google RPC error body.
func RenderError(status int, state, message string) *ErrorBody {
	e := &ErrorBody{}
	e.Error.Code = status
	e.Error.Message = message
	e.Error.Status = state
	return e
}

// StreamWriter emits Gemini SSE frames: each event is a full
// GenerateContentResponse JSON (no [DONE] — native SDKs parse each data line
// as a response and stop at stream end).
type StreamWriter struct {
	w       io.Writer
	flusher interface{ Flush() }
	model   string
	// includeThoughts (set from the request) turns EvThinking into thought
	// parts; without it thinking deltas are dropped as before (BP-41).
	includeThoughts bool

	mu        sync.Mutex
	sent      bool
	textBuf   strings.Builder
	usage     *UsageMetadata
	finish    string
	done      bool
	tools     map[int]*geminiToolState
	toolOrder []int
	// toolIndexBase shifts incoming driver tool indexes after a mid-call
	// truncation (BP-139, see the EvToolRestart branch).
	toolIndexBase int
}

type geminiToolState struct {
	id, name string
	args     strings.Builder
}

// NewStreamWriter builds a Gemini stream writer. includeThoughts comes from
// the request's thinkingConfig.includeThoughts.
func NewStreamWriter(w io.Writer, flusher interface{ Flush() }, model string, includeThoughts bool) *StreamWriter {
	return &StreamWriter{w: w, flusher: flusher, model: model, includeThoughts: includeThoughts}
}

func (s *StreamWriter) frame(parts []Part, finish string, usage *UsageMetadata) error {
	resp := Response{
		ModelVersion: s.model,
		Candidates: []Candidate{{
			Content: Content{Role: "model", Parts: parts},
			Index:   0,
		}},
	}
	if finish != "" {
		resp.Candidates[0].FinishReason = finish
	}
	if usage != nil {
		resp.UsageMetadata = usage
	}
	raw, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(s.w, "data: %s\n\n", raw); err != nil {
		return err
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	return nil
}

// Send routes one IR event.
func (s *StreamWriter) Send(ev ir.StreamEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return nil
	}
	switch ev.Kind {
	case ir.EvAttemptReset:
		// BP-123: a failed gateway attempt is being retried on this same
		// client stream. Tool calls are held until finalize (they go out as
		// one functionCall part), so the dead attempt's fragments must be
		// dropped before the next attempt writes over the same indexes.
		s.tools = nil
		s.toolOrder = nil
		return nil
	case ir.EvText:
		s.sent = true
		s.textBuf.WriteString(ev.Delta)
		return s.frame([]Part{{Text: ev.Delta}}, "", nil)
	case ir.EvThinking:
		// Thought parts only when the client opted in (includeThoughts);
		// otherwise the delta is dropped as before.
		if !s.includeThoughts || ev.Delta == "" {
			return nil
		}
		return s.frame([]Part{{Text: ev.Delta, Thought: true}}, "", nil)
	case ir.EvToolRestart:
		// BP-139: a continuation is splicing in after a mid-call truncation.
		// Retire the partial buffers (the finalize step would otherwise parse
		// the truncated half-JSON and fail the whole turn) and shift the index
		// space for the continuation's fresh call.
		s.toolIndexBase += len(s.toolOrder)
		s.tools = nil
		s.toolOrder = nil
		return nil
	case ir.EvToolStart:
		if s.tools == nil {
			s.tools = map[int]*geminiToolState{}
		}
		idx := ev.ToolIndex + s.toolIndexBase
		if _, ok := s.tools[idx]; !ok {
			s.toolOrder = append(s.toolOrder, idx)
		}
		st := &geminiToolState{id: ev.ToolCall.ID, name: ev.ToolCall.Name}
		st.args.WriteString(ev.ToolCall.Arguments)
		s.tools[idx] = st
		return nil
	case ir.EvToolArgs:
		if st := s.tools[ev.ToolIndex+s.toolIndexBase]; st != nil {
			st.args.WriteString(ev.Delta)
		}
		return nil
	case ir.EvUsage:
		s.usage = &UsageMetadata{
			PromptTokenCount:     ev.Usage.InputTokens,
			CandidatesTokenCount: ev.Usage.OutputTokens,
			TotalTokenCount:      ev.Usage.InputTokens + ev.Usage.OutputTokens,
		}
		return nil
	case ir.EvDone:
		s.finish = mapFinish(ev.Stop)
		return s.finalize()
	}
	return nil
}

func (s *StreamWriter) finalize() error {
	var parts []Part
	for _, idx := range s.toolOrder {
		st := s.tools[idx]
		if ir.NamesNoFunction(st.name) {
			// BP-350 (magpie 33b04b64, #7565): a functionCall naming no
			// function is unusable — drop it rather than hand the client a
			// call it will replay into a 400 on every later turn. (This
			// surface has no separate tool finish reason, so nothing else
			// changes.)
			continue
		}
		raw := st.args.String()
		if raw == "" {
			raw = "{}"
		}
		var args map[string]any
		if err := json.Unmarshal([]byte(raw), &args); err != nil || args == nil {
			return fmt.Errorf("gemini: incomplete arguments for tool %s", st.name)
		}
		parts = append(parts, Part{FunctionCall: &FunctionCall{ID: st.id, Name: st.name, Args: args}})
	}
	if len(parts) > 0 {
		if err := s.frame(parts, "", nil); err != nil {
			return err
		}
		s.sent = true
	}

	// Ensure at least one frame is sent so clients receive finishReason.
	if !s.sent {
		if err := s.frame([]Part{{Text: ""}}, s.finish, nil); err != nil {
			return err
		}
	} else if err := s.frame(nil, s.finish, s.usage); err != nil {
		return err
	}
	s.done = true
	return nil
}

// FinishWithError emits a Google RPC error instead of model-generated text.
func (s *StreamWriter) FinishWithError(msg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return nil
	}
	raw, err := json.Marshal(RenderError(502, "UNAVAILABLE", msg))
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(s.w, "data: %s\n\n", raw); err != nil {
		return err
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	s.done = true
	return nil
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
