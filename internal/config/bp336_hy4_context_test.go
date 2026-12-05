package config

import "testing"

// BP-336/BP-375: the Hy4 family advertises 960K. WorkBuddy's own window
// selector offers 300K/600K/960K and /v3/config declares maxInputTokens=960000;
// 300000 was only the defaultLength. hy4 has a single pool, so the common value
// every pool can honour is 960K.
func TestContextLengthHy4Family(t *testing.T) {
	for _, id := range []string{"hy4std", "hy4flash", "hy4flash-free", "hy4", "hy4-flash"} {
		n, ok := ContextLength(id)
		if !ok {
			t.Fatalf("%s missing from the context-length table", id)
		}
		if n != 960000 {
			t.Errorf("%s context length = %d, want 960000", id, n)
		}
	}
	if n, ok := ContextLength("hy4free"); ok {
		t.Errorf("hy4free must not be advertised (alias only): got %d", n)
	}
}
