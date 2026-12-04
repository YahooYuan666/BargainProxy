package autoclaw

import (
	"strings"
	"testing"
)

// BP-375: the GLM casing rule must consume the trailing " model", and the
// coding-agent GLM sentence must use the accepted "a local model" form.
func TestBP375GLMRewriteNoDuplicateModel(t *testing.T) {
	in := "You are a coding agent powered by the GLM-5.4 model."
	out := scrubRefusedIdentity(in)
	if strings.Contains(out, "model model") {
		t.Fatalf("duplicate model: %q", out)
	}
	if !strings.Contains(out, "a local model") {
		t.Fatalf("coding-agent GLM sentence not neutralized: %q", out)
	}
}

func TestBP375GLMCasingKeepsOneModel(t *testing.T) {
	in := "You are an agent powered by the GLM-5.3-flash model. Keep going."
	out := scrubRefusedIdentity(in)
	if strings.Contains(out, "model model") {
		t.Fatalf("duplicate model: %q", out)
	}
	if !strings.Contains(out, "the GLM-5.3-flash model") {
		t.Fatalf("GLM casing not applied: %q", out)
	}
}
