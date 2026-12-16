// 2026-12-16 上游巡检 P2-5（sub2api f80c2771 PR #9411）：Responses 面在
// finish_reason=content_filter（模型被内容过滤）时必须报 incomplete /
// incomplete_details.reason=content_filter，而不是 completed（甚至合成一条
// 空 output_text）。
package responses

import (
	"bytes"
	"strings"
	"testing"

	"bargainproxy/internal/ir"
)

func TestScan1216ContentFilterRendersIncomplete(t *testing.T) {
	resp := &ir.ChatResponse{
		StopReason: ir.StopContentFilter,
		Message:    ir.Message{Role: ir.RoleAssistant},
	}
	out := Render("resp_cf", "m", 1, resp, "")
	if out.Status != "incomplete" || out.IncompleteDetails == nil || out.IncompleteDetails.Reason != "content_filter" {
		t.Fatalf("status=%q details=%+v, want incomplete/content_filter", out.Status, out.IncompleteDetails)
	}
	if len(out.Output) != 0 {
		t.Fatalf("a filtered turn with no text must not synthesize an empty message: %+v", out.Output)
	}

	// Length still wins its own reason.
	outLen := Render("resp_len", "m", 1, &ir.ChatResponse{StopReason: ir.StopLength}, "")
	if outLen.Status != "incomplete" || outLen.IncompleteDetails == nil || outLen.IncompleteDetails.Reason != "max_output_tokens" {
		t.Fatalf("length = %+v", outLen.IncompleteDetails)
	}
}

func TestScan1216ContentFilterStreamIncomplete(t *testing.T) {
	var buf bytes.Buffer
	sw := NewStreamWriter(&buf, nil, "resp_cf", "m")
	for _, ev := range []ir.StreamEvent{
		{Kind: ir.EvText, Delta: "partial"},
		{Kind: ir.EvDone, Stop: ir.StopContentFilter},
	} {
		if err := sw.Send(ev); err != nil {
			t.Fatal(err)
		}
	}
	out := buf.String()
	if !strings.Contains(out, "event: response.incomplete") {
		t.Fatalf("stream must end with response.incomplete:\n%s", out)
	}
	if !strings.Contains(out, `"reason":"content_filter"`) {
		t.Fatalf("stream incomplete_details reason missing:\n%s", out)
	}
	if strings.Contains(out, "event: response.completed") {
		t.Fatalf("filtered stream must not emit response.completed:\n%s", out)
	}
}
