package workbuddy

import "testing"

// BP-375: the global /v1/models figure is the max across channels; the
// WorkBuddy edge stops earlier. A request at the global max must be held at
// this channel's real ceiling, or the short answer reads as the model's own.
func TestBP375WorkBuddyOutputCap(t *testing.T) {
	cases := []struct {
		model string
		want  int
	}{
		{"hy4flash-free", 64000},
		{"hy4std", 64000},
		{"glm-5.4", 32768},
		{"kimi-k3.1-pro", 32000},
		{"glm-5.3-flash", 131072},
		{"deepseek-v4.1-flash", 393216},
		{"deepseek-v4.1-flash-sg", 128000},
	}
	for _, tc := range cases {
		body := chatLaneBody(t, tc.model, "", 500000, nil)
		got, _ := body["max_tokens"].(float64)
		if int(got) != tc.want {
			t.Fatalf("%s max_tokens = %v, want %d (WorkBuddy ceiling)", tc.model, body["max_tokens"], tc.want)
		}
	}
	// An unlisted model keeps the caller's budget: no invented cap.
	body := chatLaneBody(t, "unknown-model", "", 500000, nil)
	if got, _ := body["max_tokens"].(float64); int(got) != 500000 {
		t.Fatalf("unlisted max_tokens = %v, want 500000", body["max_tokens"])
	}
}
