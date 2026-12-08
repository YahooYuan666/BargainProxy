package config

import "testing"

// BP-359: seven models that /v1/models had been publishing with no capability
// keys at all (antigravity's Gemini/Claude rows, both Hy4 rows, the Qwen4
// preview, and the image model). Clients that read the models.dev vocabulary
// therefore saw them as text-only with no effort gears — not because the models
// were incapable, but because the gateway never said what they could do.
//
// The failure mode this guards against is silent: an absent spec row emits no
// keys and every assertion in a client-facing test still passes, so the only
// way to catch it is to assert the row exists.
func TestBP359SevenModelsDeclared(t *testing.T) {
	cases := []struct {
		name      string
		canonical string
		natives   []string
		wantCtx   int
		wantOut   int
		wantGears []string
		wantTools bool
	}{
		{
			name:      "gemini-4-hydrogen (live free band, level-based)",
			canonical: "gemini-4-hydrogen",
			wantCtx:   1048576,
			wantOut:   65536,
			wantGears: []string{"minimal", "low", "medium", "high", "xhigh"},
			wantTools: true,
		},
		{
			name:      "gemini-claude-sonnet-4-6 (bare native name too)",
			canonical: "gemini-claude-sonnet-4-6",
			natives:   []string{"claude-sonnet-4-6"},
			wantCtx:   0, // no recorded Claude context figure: the row must NOT invent one
			wantOut:   64000,
			wantGears: []string{"low", "medium", "high"},
			wantTools: true,
		},
		{
			name:      "gemini-claude-opus-4-6-thinking (bare native name too)",
			canonical: "gemini-claude-opus-4-6-thinking",
			natives:   []string{"claude-opus-4-6-thinking"},
			wantCtx:   0, // no recorded Claude context figure: the row must NOT invent one
			wantOut:   64000,
			wantGears: []string{"low", "medium", "high"},
			wantTools: true,
		},
		{
			// The canonical id is what /v1/models publishes; the routes bind to
			// hy4std / hy4flash / hy4flash-free. The row must be reachable under
			// BOTH, because ModelSpecFor is asked with the canonical id first.
			// 2026-12-06: 960K is WorkBuddy's real maxInputTokens (the 300K was
			// only the default display length); 64000 is its output ceiling.
			name:      "hy4 (canonical)",
			canonical: "hy4",
			natives:   []string{"hy4std", "hy4flash-free"},
			wantCtx:   960000,
			wantOut:   64000,
			wantGears: []string{"low", "medium", "high"},
			wantTools: true,
		},
		{
			name:      "hy4-flash (canonical)",
			canonical: "hy4-flash",
			natives:   []string{"hy4flash-free", "hy4flash"},
			wantCtx:   960000,
			wantOut:   64000,
			wantGears: []string{"low", "medium", "high"},
			wantTools: true,
		},
		{
			name:      "qwen4-max (qoder GA Qwen4-Max / lobster qwen4-max)",
			canonical: "qwen4-max",
			natives:   []string{"Qwen4-Max", "qwen4-max", "Qwen4-Max-Preview", "qwen4-max-preview"},
			wantCtx:   1000000,
			wantOut:   131072,
			wantGears: []string{"low", "medium", "xhigh"},
			wantTools: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			spec, ok := ModelSpecFor(c.canonical, c.natives)
			if !ok {
				t.Fatalf("%q has no spec row — /v1/models will emit no capability keys for it", c.canonical)
			}
			if spec.ContextLen != c.wantCtx {
				t.Errorf("ContextLen = %d, want %d", spec.ContextLen, c.wantCtx)
			}
			if spec.MaxOutput != c.wantOut {
				t.Errorf("MaxOutput = %d, want %d", spec.MaxOutput, c.wantOut)
			}
			if !spec.ToolCall {
				t.Error("ToolCall = false, want true")
			}
			if len(spec.Reasoning) != len(c.wantGears) {
				t.Fatalf("Reasoning = %v, want %v", spec.Reasoning, c.wantGears)
			}
			for i, g := range c.wantGears {
				if spec.Reasoning[i] != g {
					t.Errorf("Reasoning[%d] = %q, want %q", i, spec.Reasoning[i], g)
				}
			}
		})
	}
}

// The image model is the one row that must stay bare: the chat surface rejects
// it outright, so claiming tools or effort gears would offer a client choices
// that cannot work.
func TestBP359ImageModelDeclaresNoChatCapabilities(t *testing.T) {
	spec, ok := ModelSpecFor("gemini-3.1-flash-image", nil)
	if !ok {
		t.Fatal("gemini-3.1-flash-image has no spec row")
	}
	if len(spec.Reasoning) != 0 {
		t.Errorf("Reasoning = %v, want none (chat surface rejects this model)", spec.Reasoning)
	}
	if spec.ToolCall {
		t.Error("ToolCall = true, want false (chat surface rejects this model)")
	}
	if len(spec.InputModes) == 0 {
		t.Error("InputModes empty, want the image model's modalities declared")
	}
}
