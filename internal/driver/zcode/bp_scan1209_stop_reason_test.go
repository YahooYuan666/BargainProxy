// 2026-12-09 上游巡检：ZCode（Anthropic 线）把 message_delta 的 stop_reason
// 丢了，一律按 StopEnd 结束 —— max_tokens 截断被当成正常完成，客户端既不
// 续写也不压缩。
package zcode

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"bargainproxy/internal/driver"
	"bargainproxy/internal/ir"
)

func TestScan1209StopReasonFromMessageDelta(t *testing.T) {
	cases := []struct {
		name string
		wire string
		want ir.StopReason
	}{
		{"max_tokens", "max_tokens", ir.StopLength},
		{"refusal", "refusal", ir.StopContentFilter},
		{"end_turn", "end_turn", ir.StopEnd},
		{"tool_use", "tool_use", ir.StopEnd}, // no tool block arrived; the literal stays a normal end
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintln(w, `data: {"type":"message_start","message":{"usage":{"input_tokens":5}}}`)
				fmt.Fprintln(w, `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"half"}}`)
				fmt.Fprintf(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"%s\"},\"usage\":{\"output_tokens\":2}}\n", c.wire)
				fmt.Fprintln(w, `data: {"type":"message_stop"}`)
			}))
			defer upstream.Close()

			d := testDriver(upstream.URL)
			resp, err := d.Stream(context.Background(), driver.ChatCall{
				Account:       testAccount(),
				UpstreamModel: "glm-5.3",
				Request:       &ir.ChatRequest{Model: "glm-5.3", Messages: []ir.Message{{Role: ir.RoleUser, Content: []ir.ContentPart{{Kind: "text", Text: "hi"}}}}},
			}, func(ir.StreamEvent) error { return nil })
			if err != nil {
				t.Fatalf("stream: %v", err)
			}
			if resp.StopReason != c.want {
				t.Fatalf("stop_reason = %s, want %s", resp.StopReason, c.want)
			}
		})
	}
}

// A stream with no stop_reason at all still ends as StopEnd: absence is not a
// truncation signal, and inventing StopLength would make clients continue a
// finished answer.
func TestScan1209MissingStopReasonStaysEnd(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintln(w, `data: {"type":"message_start","message":{"usage":{"input_tokens":5}}}`)
		fmt.Fprintln(w, `data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"done"}}`)
		fmt.Fprintln(w, `data: {"type":"message_delta","usage":{"output_tokens":2}}`)
		fmt.Fprintln(w, `data: {"type":"message_stop"}`)
	}))
	defer upstream.Close()

	d := testDriver(upstream.URL)
	resp, err := d.Stream(context.Background(), driver.ChatCall{
		Account:       testAccount(),
		UpstreamModel: "glm-5.3",
		Request:       &ir.ChatRequest{Model: "glm-5.3", Messages: []ir.Message{{Role: ir.RoleUser, Content: []ir.ContentPart{{Kind: "text", Text: "hi"}}}}},
	}, func(ir.StreamEvent) error { return nil })
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if resp.StopReason != ir.StopEnd {
		t.Fatalf("stop_reason = %s, want stop", resp.StopReason)
	}
}
