package uperr

import (
	"encoding/json"
	"strings"
	"unicode/utf8"
)

// WithFields keeps only machine-readable error fields, never an upstream body.
func WithFields(err *Error, body []byte) *Error {
	var doc struct {
		Error struct {
			Type  string `json:"type"`
			Code  any    `json:"code"`
			Param string `json:"param"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return err
	}
	safe := func(s string) bool {
		if s == "" || len(s) > 128 {
			return false
		}
		for _, r := range s {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_.-[]", r)) {
				return false
			}
		}
		return true
	}
	if safe(doc.Error.Type) {
		err.UpstreamType = doc.Error.Type
	}
	switch v := doc.Error.Code.(type) {
	case string:
		if safe(v) {
			err.UpstreamCode = v
		}
	case float64:
		err.UpstreamCode = v
	}
	if safe(doc.Error.Param) {
		err.UpstreamParam = doc.Error.Param
	}
	return err
}

// Truncate cuts s to at most n BYTES without splitting a rune (BP-373,
// misakano fba9e147e6): upstream bodies are often Chinese, and a byte cut in
// the middle of a multi-byte character turns the tail into U+FFFD once the
// text reaches a JSON serializer. The result is always valid UTF-8, never
// longer than n bytes plus the ellipsis. Test discipline from the same
// upstream: assert "the cut text is valid UTF-8", not a character count.
func Truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	end := n
	for end > 0 && !utf8.ValidString(s[:end]) {
		end--
	}
	return s[:end] + "…"
}
