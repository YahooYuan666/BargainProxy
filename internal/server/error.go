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
