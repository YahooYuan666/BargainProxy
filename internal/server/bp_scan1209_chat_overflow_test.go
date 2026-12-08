// 2026-12-09 上游巡检：Chat 面是唯一没有把上下文溢出翻成 compaction 词汇的
// 协议面。pi-ai / DeepSeek Harness 只认 `context_length_exceeded`，拿到内部
// class 字符串就会原样重发同一份超限报文。
package server

import (
	"testing"

	"bargainproxy/internal/uperr"
)

func TestScan1209ChatOverflowCarriesContextLengthExceeded(t *testing.T) {
	e := uperr.New(uperr.ClassBadRequest, 400, "prompt is too long: 300000 tokens > 200000 maximum")
	e.ContextOverflow = true

	body := openAIError(e)
	if body.Error.Code != "context_length_exceeded" {
		t.Fatalf("chat overflow code = %v, want context_length_exceeded", body.Error.Code)
	}
	if body.Error.Type != "invalid_request_error" {
		t.Fatalf("chat overflow type = %q", body.Error.Type)
	}
}

// A plain 400 must not borrow the overflow vocabulary: clients would compact a
// request that has nothing to do with size.
func TestScan1209ChatNonOverflowKeepsUpstreamError(t *testing.T) {
	e := uperr.New(uperr.ClassBadRequest, 400, "tool schema invalid")
	body := openAIError(e)
	if body.Error.Code == "context_length_exceeded" {
		t.Fatal("non-overflow 400 mislabeled as context overflow")
	}
	if body.Error.Type != "upstream_error" {
		t.Fatalf("type = %q, want upstream_error", body.Error.Type)
	}
}

// An upstream code that already came with the error still wins over the
// gateway's own class string (BP-375 behaviour preserved).
func TestScan1209UpstreamCodeStillWins(t *testing.T) {
	e := uperr.New(uperr.ClassBadRequest, 400, "bad")
	e.UpstreamCode = "11101"
	body := openAIError(e)
	if body.Error.Code != "11101" {
		t.Fatalf("code = %v, want 11101", body.Error.Code)
	}
}
