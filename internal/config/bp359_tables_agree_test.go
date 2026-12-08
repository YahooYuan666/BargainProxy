package config

import (
	"fmt"
	"sort"
	"strings"
	"testing"
)

// BP-359: the three capability tables in this package answer the same question
// for the same model id, and until now nothing compared them.
//
//	contextLengths  -> ContextLength()  -> "how much input fits"
//	outputLimits    -> OutputLimit()    -> "how much output may I ask for" (also
//	                                       what ClampOutput enforces on the wire)
//	modelSpecs      -> ModelSpecFor()   -> what /v1/models DECLARES to clients
//
// The failure this file exists to prevent is silent by construction. A model
// routed without a modelSpecs row still works — it just gets published with no
// capability keys at all (models_shape.go's "never invent" rule omits every
// field), so every client falls back to its own defaults and the model looks
// text-only with no reasoning gears. Nothing errors, nothing logs, and the
// gateway answers 200. That is how gemini-4-hydrogen, both Hy4 rows, the Claude
// rows under antigravity and the Qwen4 preview all shipped with no
// declaration while their drivers were passing thinking levels upstream.
//
// Three assertions, one per way the tables drifted apart:

//  1. Wherever two tables name the same model, they must agree on the number.
//     (kimi-k2.6/k2.7 said 262144 in one table and 256000 in the other;
//     minimax-m3 said 1048576 vs 512000. Both were published values, so a
//     client saw one figure and the clamp enforced another.)
func TestBP359TablesAgreeOnSharedModels(t *testing.T) {
	var problems []string

	for id, spec := range modelSpecs {
		if ctx, ok := contextLengths[id]; ok && spec.ContextLen > 0 && ctx != spec.ContextLen {
			problems = append(problems, fmt.Sprintf(
				"context desync %q: contextLengths=%d modelSpecs.ContextLen=%d", id, ctx, spec.ContextLen))
		}
		if out, ok := outputLimits[id]; ok && spec.MaxOutput > 0 && out != spec.MaxOutput {
			problems = append(problems, fmt.Sprintf(
				"output desync %q: outputLimits=%d modelSpecs.MaxOutput=%d", id, out, spec.MaxOutput))
		}
	}

	if len(problems) > 0 {
		sort.Strings(problems)
		t.Fatalf("capability tables disagree:\n  %s", strings.Join(problems, "\n  "))
	}
}

//  2. A model that has a number in an older table must also be DECLARABLE, i.e.
//     have a modelSpecs row. Otherwise the value exists internally (the clamp
//     uses it, the panel may show it) while /v1/models tells clients nothing.
//
//     This is the assertion that would have caught the original bug: hy4std /
//     hy4flash / hy4flash-free carried 300000 in contextLengths, and hy4 /
//     hy4-flash were routed and published, but modelSpecs had no row for any of
//     them — so the answer to "what can hy4 do" was an empty object.
//
//     Rows carrying only an OUTPUT ceiling (the Claude / Qwen-plus families) are
//     exempt from the context half and vice versa; the check is per-quantity.
func TestBP359EveryKnownModelIsDeclared(t *testing.T) {
	var problems []string

	// A native binding name is legitimately declared through its canonical row
	// (hy4std -> hy4); only a name that resolves to NO row is a real gap.
	for id := range contextLengths {
		if _, ok := canonicalOf(id); !ok {
			problems = append(problems, fmt.Sprintf(
				"contextLengths has %q (%d) but no modelSpecs row and no alias — /v1/models will publish it with no capability keys",
				id, contextLengths[id]))
		}
	}
	for id := range outputLimits {
		if _, ok := canonicalOf(id); !ok {
			problems = append(problems, fmt.Sprintf(
				"outputLimits has %q (%d) but no modelSpecs row and no alias — the clamp enforces a ceiling the client is never told about",
				id, outputLimits[id]))
		}
	}

	if len(problems) > 0 {
		sort.Strings(problems)
		t.Fatalf("undeclared capability data:\n  %s", strings.Join(problems, "\n  "))
	}
}

//  3. The reverse direction: a spec row that claims a context or output figure
//     must be backed by the older table too, so the two paths that enforce those
//     numbers (context sizing, ClampOutput) can actually find them.
//
//     Without this, modelspec can declare 1000000 while the clamp has no entry
//     and silently lets an oversized max_tokens through to the upstream.
func TestBP359EveryDeclaredFigureIsEnforceable(t *testing.T) {
	var problems []string

	for id, spec := range modelSpecs {
		if spec.ContextLen > 0 {
			if _, ok := contextLengths[id]; !ok {
				problems = append(problems, fmt.Sprintf(
					"modelSpecs declares context %d for %q but contextLengths has no entry", spec.ContextLen, id))
			}
		}
		if spec.MaxOutput > 0 {
			if _, ok := outputLimits[id]; !ok {
				problems = append(problems, fmt.Sprintf(
					"modelSpecs declares output %d for %q but outputLimits has no entry — ClampOutput cannot enforce it", spec.MaxOutput, id))
			}
		}
	}

	if len(problems) > 0 {
		sort.Strings(problems)
		t.Fatalf("declared figures the gateway cannot enforce:\n  %s", strings.Join(problems, "\n  "))
	}
}

// A guard on the tables themselves: an all-zero spec row declares a model as
// having nothing at all, which is almost always a copy-paste mistake rather than
// a deliberate statement. The image model is the only legitimate case and it
// still names its input modalities.
func TestBP359NoEmptySpecRows(t *testing.T) {
	for id, spec := range modelSpecs {
		if spec.ContextLen == 0 && spec.MaxOutput == 0 && len(spec.InputModes) == 0 &&
			len(spec.Reasoning) == 0 && !spec.ToolCall && !spec.Structured && !spec.ThinkingOff {
			t.Errorf("modelSpecs[%q] declares nothing at all — remove the row or fill it in", id)
		}
	}
}
