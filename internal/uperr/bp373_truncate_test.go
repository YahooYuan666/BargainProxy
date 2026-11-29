package uperr

import (
	"encoding/json"
	"testing"
	"unicode/utf8"
)

// BP-373 (misakano fba9e147e6): a byte cut in the middle of a multi-byte
// character turns the tail into U+FFFD once the text is serialized. The
// assertion is "the cut text is valid UTF-8", not a character count.
func TestTruncateKeepsValidUTF8(t *testing.T) {
	const body = "积分不足，请充值后继续使用 — 中文错误正文会被字节截断"
	for n := 1; n <= len(body); n++ {
		got := Truncate(body, n)
		if !utf8.ValidString(got) {
			t.Fatalf("Truncate(body, %d) produced invalid UTF-8: %q", n, got)
		}
		if b, _ := json.Marshal(got); !json.Valid(b) {
			t.Fatalf("Truncate(body, %d) does not survive a JSON marshal: %q", n, got)
		}
	}
	if got := Truncate("short", 100); got != "short" {
		t.Fatalf("Truncate(short,100) = %q", got)
	}
	if got := Truncate("积分不足", 3); got != "积…" {
		t.Fatalf("Truncate(积分不足,3) = %q, want 积… (one full rune + ellipsis)", got)
	}
	if got := Truncate("积分不足", 100); got != "积分不足" {
		t.Fatalf("Truncate within budget changed the text: %q", got)
	}
}
