package responses

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"bargainproxy/internal/ir"
)

// toolItemState is the per-tool-call state the streamed wire needs. The
// Responses protocol identifies a function_call by item id in some events and
// by output_index in others; one state keeps the id, call_id, name and the
// accumulated arguments consistent across added/delta/done (BP-69).
type toolItemState struct {
	itemID    string
	callID    string
	name      string
	args      strings.Builder
	announced bool
	// custom marks a Responses `custom` (freeform) tool bridged to a chat
	// function: its deltas are buffered and emitted as
	// custom_tool_call_input events on finish, never as function_call ones.
	custom bool
}

// StreamWriter drives the Responses SSE state machine from IR events.
type StreamWriter struct {
	w       io.Writer
	flusher interface{ Flush() }
	id      string
	model   string
	created int64

	mu        sync.Mutex
	created0  bool
	completed bool
	seq       int
	itemOpen  bool
	partOpen  bool
	textBuf   string
	usage     *Usage
	toolItems map[int]*toolItemState
	// customTools names the Responses `custom` (freeform) tools: a call to
	// one of them streams as custom_tool_call / custom_tool_call_input events.
	customTools map[string]bool
	// reasoning enables the Responses reasoning-summary event surface. It is
	// requested by `reasoning.summary`; without it EvThinking stays dropped.
	reasoning     bool
	reasoningOpen bool
	reasoningDone bool
	reasoningBuf  strings.Builder
	// outputs accumulates closed items (message + function_call) so the
	// terminal response object carries the full output list. OpenAI SDKs read
	// get_final_response() from that event; an empty list is an empty answer.
	outputs []any
}

// NewStreamWriter builds a stream writer.
func NewStreamWriter(w io.Writer, flusher interface{ Flush() }, id, model string) *StreamWriter {
	return &StreamWriter{w: w, flusher: flusher, id: id, model: model, created: time.Now().Unix(), toolItems: map[int]*toolItemState{}}
}

// EnableReasoningSummary turns EvThinking into the Responses reasoning-summary
// event family. Call it only when the request carried reasoning.summary.
func (s *StreamWriter) EnableReasoningSummary() { s.reasoning = true }

// SetCustomTools names the Responses `custom` (freeform) tools bridged on
// ingress. A tool call whose name is in the set is written back as
// custom_tool_call with its raw input instead of function_call.
func (s *StreamWriter) SetCustomTools(names map[string]bool) { s.customTools = names }

// msgOutputIndex keeps the message after the reasoning item when a summary
// was requested; without reasoning the old index 0 is preserved.
func (s *StreamWriter) msgOutputIndex() int {
	if s.reasoningOpen || s.reasoningDone {
		return 1
	}
	return 0
}

func (s *StreamWriter) toolOutputIndex(toolIndex int) int {
	return s.msgOutputIndex() + 1 + toolIndex
}

func toolItemID(index int, callID string) string {
	if callID != "" {
		return "fc_" + callID
	}
	return "fc_" + strconv.Itoa(index)
}

func (s *StreamWriter) event(name string, payload map[string]any) error {
	payload["type"] = name
	payload["sequence_number"] = s.seq
	s.seq++
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", name, raw); err != nil {
		return err
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	return nil
}

func (s *StreamWriter) responseEnvelope(status string) map[string]any {
	return map[string]any{
		"id":         s.id,
		"object":     "response",
		"created_at": s.created,
		"status":     status,
		"model":      s.model,
		"output":     []any{},
	}
}

func (s *StreamWriter) ensureCreated() error {
	if s.created0 {
		return nil
	}
	s.created0 = true
	env := s.responseEnvelope("in_progress")
	env["output"] = []any{}
	if err := s.event("response.created", map[string]any{"response": env}); err != nil {
		return err
	}
	return s.event("response.in_progress", map[string]any{"response": s.responseEnvelope("in_progress")})
}

// openMessageItem opens the assistant message output item and its
// output_text content part. Idempotent.
func (s *StreamWriter) openMessageItem() error {
	if s.itemOpen {
		return nil
	}
	if err := s.ensureCreated(); err != nil {
		return err
	}
	idx := s.msgOutputIndex()
	item := map[string]any{
		"type": "message", "id": "msg_" + s.id, "status": "in_progress",
		"role": "assistant", "content": []any{},
	}
	if err := s.event("response.output_item.added", map[string]any{"output_index": idx, "item": item}); err != nil {
		return err
	}
	part := map[string]any{"type": "output_text", "text": "", "annotations": []any{}}
	if err := s.event("response.content_part.added", map[string]any{"item_id": "msg_" + s.id, "output_index": idx, "content_index": 0, "part": part}); err != nil {
		return err
	}
	s.itemOpen = true
	s.partOpen = true
	return nil
}

// openReasoningItem opens the reasoning output item (output_index 0) and its
// summary part before the assistant message. Idempotent.
func (s *StreamWriter) openReasoningItem() error {
	if s.reasoningOpen || s.reasoningDone {
		return nil
	}
	if err := s.ensureCreated(); err != nil {
		return err
	}
	item := map[string]any{
		"type": "reasoning", "id": "rs_" + s.id, "summary": []any{},
	}
	if err := s.event("response.output_item.added", map[string]any{"output_index": 0, "item": item}); err != nil {
		return err
	}
	part := map[string]any{"type": "summary_text", "text": ""}
	if err := s.event("response.reasoning_summary_part.added", map[string]any{
		"item_id": "rs_" + s.id, "output_index": 0, "summary_index": 0, "part": part,
	}); err != nil {
		return err
	}
	s.reasoningOpen = true
	return nil
}

// closeReasoningItem emits the summary done events and stores the reasoning
// item in the terminal output list.
func (s *StreamWriter) closeReasoningItem() error {
	if !s.reasoningOpen {
		return nil
	}
	text := s.reasoningBuf.String()
	if err := s.event("response.reasoning_summary_text.done", map[string]any{
		"item_id": "rs_" + s.id, "output_index": 0, "summary_index": 0, "text": text,
	}); err != nil {
		return err
	}
	part := map[string]any{"type": "summary_text", "text": text}
	if err := s.event("response.reasoning_summary_part.done", map[string]any{
		"item_id": "rs_" + s.id, "output_index": 0, "summary_index": 0, "part": part,
	}); err != nil {
		return err
	}
	item := map[string]any{
		"type": "reasoning", "id": "rs_" + s.id, "summary": []any{part},
	}
	if err := s.event("response.output_item.done", map[string]any{"output_index": 0, "item": item}); err != nil {
		return err
	}
	s.outputs = append(s.outputs, item)
	s.reasoningOpen = false
	s.reasoningDone = true
	return nil
}

func (s *StreamWriter) Send(ev ir.StreamEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.completed {
		return nil
	}
	switch ev.Kind {
	case ir.EvAttemptReset:
		// BP-123: a failed gateway attempt is being retried on this same
		// client stream. This writer streams tool deltas immediately, so a
		// retry after tool fragments never happens (the gateway refuses to
		// cascade once content was delivered) — but the usage-only drop path
		// can still land here, and stale tool items would then collide with
		// the next attempt's indexes. Cheap to clear.
		s.toolItems = map[int]*toolItemState{}
		s.reasoningOpen = false
		s.reasoningDone = false
		s.reasoningBuf.Reset()
		return nil
	case ir.EvText:
		if s.reasoningOpen {
			if err := s.closeReasoningItem(); err != nil {
				return err
			}
		}
		if err := s.openMessageItem(); err != nil {
			return err
		}
		s.textBuf += ev.Delta
		return s.event("response.output_text.delta", map[string]any{
			"item_id": "msg_" + s.id, "output_index": s.msgOutputIndex(), "content_index": 0, "delta": ev.Delta,
		})
	case ir.EvThinking:
		if !s.reasoning || s.reasoningDone || s.itemOpen {
			return nil
		}
		if err := s.openReasoningItem(); err != nil {
			return err
		}
		s.reasoningBuf.WriteString(ev.Delta)
		return s.event("response.reasoning_summary_text.delta", map[string]any{
			"item_id": "rs_" + s.id, "output_index": 0, "summary_index": 0, "delta": ev.Delta,
		})
	case ir.EvToolStart:
		if err := s.ensureCreated(); err != nil {
			return err
		}
		if s.reasoningOpen {
			if err := s.closeReasoningItem(); err != nil {
				return err
			}
		}
		if s.itemOpen {
			if err := s.closeMessageItem(); err != nil {
				return err
			}
		}
		st := s.toolItems[ev.ToolIndex]
		if st == nil {
			st = &toolItemState{}
			s.toolItems[ev.ToolIndex] = st
		}
		if ev.ToolCall != nil {
			if ev.ToolCall.ID != "" {
				st.callID = ev.ToolCall.ID
			}
			if ev.ToolCall.Name != "" {
				st.name = ev.ToolCall.Name
				if s.customTools[ev.ToolCall.Name] {
					st.custom = true
				}
			}
		} else if s.customTools[st.name] {
			st.custom = true
		}
		if st.itemID == "" {
			st.itemID = toolItemID(ev.ToolIndex, st.callID)
			if st.custom && strings.HasPrefix(st.itemID, "fc_") {
				st.itemID = "ctc_" + strings.TrimPrefix(st.itemID, "fc_")
			}
		}
		return s.announceToolItem(ev.ToolIndex, st)
	case ir.EvToolArgs:
		st := s.toolItems[ev.ToolIndex]
		if st == nil {
			// Arguments before their start event: never drop the text — the
			// done event still carries the full call. The added event has no
			// name yet; drivers emit EvToolStart first in practice.
			st = &toolItemState{itemID: toolItemID(ev.ToolIndex, "")}
			s.toolItems[ev.ToolIndex] = st
		}
		if err := s.announceToolItem(ev.ToolIndex, st); err != nil {
			return err
		}
		st.args.WriteString(ev.Delta)
		if st.custom {
			// custom_tool_call_input deltas are emitted from the decoded
			// input on finish; the bridged JSON fragments never leave.
			return nil
		}
		return s.event("response.function_call_arguments.delta", map[string]any{
			"item_id": st.itemID, "output_index": s.toolOutputIndex(ev.ToolIndex), "delta": ev.Delta,
		})
	case ir.EvUsage:
		s.usage = usageFromIR(*ev.Usage)
		return nil
	case ir.EvDone:
		// BP-181: a length-capped turn ends incomplete, not completed —
		// Codex-class clients read the status to decide whether to continue.
		// 2026-12-16 scan: a content_filter refusal is incomplete too, with
		// its own details reason (sub2api f80c2771).
		return s.finish(ev.Stop)
	}
	return nil
}

func (s *StreamWriter) closeMessageItem() error {
	if !s.itemOpen {
		return nil
	}
	idx := s.msgOutputIndex()
	if err := s.event("response.output_text.done", map[string]any{
		"item_id": "msg_" + s.id, "output_index": idx, "content_index": 0, "text": s.textBuf,
	}); err != nil {
		return err
	}
	part := map[string]any{"type": "output_text", "text": s.textBuf, "annotations": []any{}}
	if err := s.event("response.content_part.done", map[string]any{
		"item_id": "msg_" + s.id, "output_index": idx, "content_index": 0, "part": part,
	}); err != nil {
		return err
	}
	item := map[string]any{
		"type": "message", "id": "msg_" + s.id, "status": "completed",
		"role": "assistant", "content": []any{part},
	}
	if err := s.event("response.output_item.done", map[string]any{"output_index": idx, "item": item}); err != nil {
		return err
	}
	s.outputs = append(s.outputs, item)
	s.itemOpen = false
	s.partOpen = false
	return nil
}

// announceToolItem emits the output_item.added event once per tool call.
func (s *StreamWriter) announceToolItem(toolIndex int, st *toolItemState) error {
	if st.announced {
		return nil
	}
	st.announced = true
	if st.custom {
		item := map[string]any{
			"type": "custom_tool_call", "id": st.itemID, "call_id": st.callID,
			"name": st.name, "input": "", "status": "in_progress",
		}
		return s.event("response.output_item.added", map[string]any{"output_index": s.toolOutputIndex(toolIndex), "item": item})
	}
	item := map[string]any{
		"type": "function_call", "id": st.itemID, "call_id": st.callID,
		"name": st.name, "arguments": "", "status": "in_progress",
	}
	return s.event("response.output_item.added", map[string]any{"output_index": s.toolOutputIndex(toolIndex), "item": item})
}

func (s *StreamWriter) finish(stop ir.StopReason) error {
	incomplete := stop == ir.StopLength || stop == ir.StopContentFilter
	if err := s.ensureCreated(); err != nil {
		return err
	}
	if s.reasoningOpen {
		if err := s.closeReasoningItem(); err != nil {
			return err
		}
	}
	// Close open tool items in output order: the done events carry the full
	// call (name/call_id/arguments). Clients such as ZCode assemble their
	// final tool-call from exactly these fields (BP-69).
	idxs := make([]int, 0, len(s.toolItems))
	for idx := range s.toolItems {
		idxs = append(idxs, idx)
	}
	sort.Ints(idxs)
	for _, toolIdx := range idxs {
		st := s.toolItems[toolIdx]
		args := st.args.String()
		if args == "" {
			args = "{}"
		}
		callID := st.callID
		if callID == "" {
			callID = st.itemID
		}
		if st.custom {
			input := customToolInput(st.args.String())
			if err := s.event("response.custom_tool_call_input.delta", map[string]any{
				"item_id": st.itemID, "output_index": s.toolOutputIndex(toolIdx), "delta": input,
			}); err != nil {
				return err
			}
			if err := s.event("response.custom_tool_call_input.done", map[string]any{
				"item_id": st.itemID, "output_index": s.toolOutputIndex(toolIdx), "input": input,
			}); err != nil {
				return err
			}
			item := map[string]any{
				"type": "custom_tool_call", "id": st.itemID, "call_id": callID,
				"name": st.name, "input": input, "status": "completed",
			}
			if err := s.event("response.output_item.done", map[string]any{
				"output_index": s.toolOutputIndex(toolIdx), "item": item,
			}); err != nil {
				return err
			}
			s.outputs = append(s.outputs, item)
			continue
		}
		if err := s.event("response.function_call_arguments.done", map[string]any{
			"item_id": st.itemID, "output_index": s.toolOutputIndex(toolIdx), "arguments": args,
		}); err != nil {
			return err
		}
		item := map[string]any{
			"type": "function_call", "id": st.itemID, "call_id": callID,
			"name": st.name, "arguments": args, "status": "completed",
		}
		if err := s.event("response.output_item.done", map[string]any{
			"output_index": s.toolOutputIndex(toolIdx), "item": item,
		}); err != nil {
			return err
		}
		s.outputs = append(s.outputs, item)
	}
	if s.itemOpen {
		if err := s.closeMessageItem(); err != nil {
			return err
		}
	}
	status := "completed"
	event := "response.completed"
	if incomplete {
		// BP-181 (sub2api 9b540744): the terminal object carries the real
		// status plus the standard incomplete_details reason.
		status = "incomplete"
		event = "response.incomplete"
	}
	env := s.responseEnvelope(status)
	outputs := s.outputs
	if outputs == nil {
		outputs = []any{}
	}
	env["output"] = outputs
	if incomplete {
		reason := "max_output_tokens"
		if stop == ir.StopContentFilter {
			reason = "content_filter"
		}
		env["incomplete_details"] = map[string]any{"reason": reason}
	}
	if s.usage != nil {
		env["usage"] = s.usage
	}
	if err := s.event(event, map[string]any{"response": env}); err != nil {
		return err
	}
	s.completed = true
	return nil
}

// FinishWithError closes the stream with a failed status after a mid-stream
// upstream failure.
func (s *StreamWriter) FinishWithError(msg string) error {
	return s.FinishWithErrorCode("stream_error", msg)
}

// FinishWithErrorCode is FinishWithError with an explicit error code.
//
// BP-244 (magpie 2cca1117, #4425): the code is what a client branches on, and
// a context overflow needs `context_length_exceeded` — the one code Codex
// compacts on. It used to always be `stream_error`, so an oversized prompt
// looked like a transient stream fault and Codex reconnected with the identical
// body five times instead of compacting.
func (s *StreamWriter) FinishWithErrorCode(code, msg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.completed {
		return nil
	}
	if s.reasoningOpen {
		_ = s.closeReasoningItem()
	}
	_ = s.openMessageItemLocked()
	env := s.responseEnvelope("failed")
	outputs := s.outputs
	if outputs == nil {
		outputs = []any{}
	}
	env["output"] = outputs
	env["error"] = map[string]any{"code": code, "message": msg}
	if err := s.event("response.failed", map[string]any{"response": env}); err != nil {
		return err
	}
	s.completed = true
	return nil
}

func (s *StreamWriter) openMessageItemLocked() error {
	return s.openMessageItem()
}
