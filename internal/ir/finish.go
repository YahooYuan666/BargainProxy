package ir

import "strings"

// FinishReasonFailed reports an OpenAI-chat finish_reason that says the TURN
// failed rather than finished. WorkBuddy and DeepSeek harnesses end a 200
// stream with finish_reason "error" when the model's turn dies mid-flight;
// 2026-12-16 scan (misakano workbuddy2api-panel 3cd9f52a/8bc18819, hub
// 423c771c): "abort", "aborted" and "network_error" are the same verdict —
// the upstream cut the turn without finishing it. Every other word is a real
// end. Mapping these through the usual finish table handed the client a half
// answer as a success and kept the gateway from cascading (BP-222; magpie
// 86fef947 #2471; research/2026-10-31-上游参考项目更新巡检.md §1.1).
func FinishReasonFailed(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "error", "abort", "aborted", "network_error":
		return true
	}
	return false
}
