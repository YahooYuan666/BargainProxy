package server

import (
	"time"

	"bargainproxy/internal/gateway"
	"bargainproxy/internal/protocol/openai"
	"bargainproxy/internal/uperr"
)

// farResetThreshold is the line between "rate limited, wait a bit" and
// "quota wall, do not sleep on Retry-After". Codex-class clients sleep the
// whole Retry-After they are handed, so a multi-hour reset must be answered
// as a quota wall, not as a short rate limit (BP-375).
const farResetThreshold = 5 * time.Minute

func farReset(err error) (time.Time, bool) {
	ue, ok := uperr.As(err)
	if !ok || ue.ResetAt.IsZero() {
		return time.Time{}, false
	}
	if time.Until(ue.ResetAt) <= farResetThreshold {
		return time.Time{}, false
	}
	return ue.ResetAt, true
}

func openAIError(err error) *openai.ErrorBody {
	status, class, msg := gateway.DescribeError(err)
	body := openai.RenderError(msg, "upstream_error", class)
	// A context overflow is the one error the client must be able to branch
	// on: pi-ai / DeepSeek Harness (the openai-chat face) compact only on
	// `context_length_exceeded`. The Anthropic and Responses ingresses already
	// say it; Chat used to hand back the internal class string, so the client
	// resent the identical oversized body forever (2026-12-09 scan).
	if ue, ok := uperr.As(err); ok && ue.ContextOverflow {
		body.Error.Type = "invalid_request_error"
		body.Error.Code = "context_length_exceeded"
		body.Error.Param = ""
		return body
	}
	hasUpstreamCode := false
	if ue, ok := uperr.As(err); ok {
		if ue.UpstreamType != "" {
			body.Error.Type = ue.UpstreamType
		}
		if ue.UpstreamCode != nil {
			body.Error.Code = ue.UpstreamCode
			hasUpstreamCode = true
		}
		body.Error.Param = ue.UpstreamParam
	}
	if status == 429 || status == 503 {
		if _, far := farReset(err); far && !hasUpstreamCode {
			// The class string is not an OpenAI code; a far wall is the one
			// the client should branch on.
			body.Error.Code = "insufficient_quota"
		}
	}
	return body
}
