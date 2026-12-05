package panel

import (
	"testing"

	"bargainproxy/internal/config"
)

// The panel's static catalog used to carry its own ContextLen / MaxOutput
// literals, and they drifted from the gateway's real figures (kimi-k2.7 said
// 262144 while the clamp/context table said 256000; minimax-m3 said 1048576
// while the real window was 512000). reconcileTierSpecs makes modelspec the
// single source: a model id maps to many pools, and the number shown must be
// the common value every pool can honour.
func TestReconcileTierSpecsUsesModelspec(t *testing.T) {
	rows := []tierRow{
		{ID: "kimi-k2.7", ContextLen: 262144, MaxOutput: 262144},
		{ID: "minimax-m3", ContextLen: 1048576, MaxOutput: 88888},
		{ID: "hy4", ContextLen: 300000, MaxOutput: 131072},
		{ID: "no-such-model-xyz", ContextLen: 1234, MaxOutput: 5678},
	}
	reconcileTierSpecs(rows)

	for _, row := range rows[:3] {
		spec, ok := config.ModelSpecFor(row.ID, nil)
		if !ok {
			t.Fatalf("%s must have a modelspec row", row.ID)
		}
		if spec.ContextLen > 0 && row.ContextLen != spec.ContextLen {
			t.Errorf("%s context = %d, want modelspec %d", row.ID, row.ContextLen, spec.ContextLen)
		}
		if spec.MaxOutput > 0 && row.MaxOutput != spec.MaxOutput {
			t.Errorf("%s output = %d, want modelspec %d", row.ID, row.MaxOutput, spec.MaxOutput)
		}
	}
	// An unknown id must be left exactly as declared: never invent.
	if rows[3].ContextLen != 1234 || rows[3].MaxOutput != 5678 {
		t.Errorf("unknown id was rewritten: %+v", rows[3])
	}
}
