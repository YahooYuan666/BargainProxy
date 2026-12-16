// 2026-12-16 上游巡检 P2-7（magpie 5cae96fa #7446）：上游以 content_filter /
// 零文本 length 结束时不是「空答复」，不能换号/级联（只是白烧配额，最后 502）。
package gateway

import (
	"testing"

	"bargainproxy/internal/ir"
)

func TestScan1216EmptyReplyRespectsStopReason(t *testing.T) {
	req := emptyReq(100)
	ledger := &streamLedger{}
	for _, stop := range []ir.StopReason{ir.StopContentFilter, ir.StopLength, ir.StopToolUse} {
		if emptyReplyOf(req, ledger, &ir.ChatResponse{StopReason: stop}) {
			t.Fatalf("stop=%s with no text must not be graded an empty reply", stop)
		}
	}
	if !emptyReplyOf(req, ledger, &ir.ChatResponse{StopReason: ir.StopEnd}) {
		t.Fatal("stop=end with no output at all is still an empty reply (must stay rotatable)")
	}
	if !emptyReplyOf(req, ledger, nil) {
		t.Fatal("nil response keeps the old empty-reply verdict")
	}
}
