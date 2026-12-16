package qoder

import (
	"testing"
)

// Qoder-9 red-first tests (BP-98): a requested effort the model does not
// name must snap to the nearest supported level (magpie-community/plugins
// packages/qoder 0.2.30 fitEffort + EFFORT_RANK) instead of passing through
// and being ignored or refused upstream. Rank order:
// none < minimal < low < medium < high < xhigh < max < ultra.

func TestFitEffortExact(t *testing.T) {
	levels := []string{"low", "high", "max"}
	if got := fitEffort("high", levels, ""); got != "high" {
		t.Fatalf("exact level must pass through, got %q", got)
	}
}

func TestFitEffortNearest(t *testing.T) {
	levels := []string{"low", "high"}
	if got := fitEffort("medium", levels, ""); got != "high" {
		t.Fatalf("medium over [low,high] must snap to high (tie goes up), got %q", got)
	}
	if got := fitEffort("minimal", levels, ""); got != "low" {
		t.Fatalf("minimal must snap to low, got %q", got)
	}
	if got := fitEffort("ultra", []string{"low", "high", "xhigh"}, ""); got != "xhigh" {
		t.Fatalf("ultra must snap to xhigh, got %q", got)
	}
}

func TestFitEffortUltraAliasesMax(t *testing.T) {
	if got := fitEffort("ultra", []string{"low", "max"}, ""); got != "max" {
		t.Fatalf("ultra with max available must pick max, got %q", got)
	}
}

func TestFitEffortEmptyLevelsPassThrough(t *testing.T) {
	if got := fitEffort("medium", nil, ""); got != "medium" {
		t.Fatalf("no levels: pass through, got %q", got)
	}
}

// 2026-12-16 scan (qoder2api-hub a80873ae #182): a tie prefers the catalog's
// default gear, not blindly the higher level — Qwen3.8 `high` must become
// `medium` (default), DeepSeek-Flash `xhigh` must stay on its default `high`.
func TestFitEffortTiePrefersDefault(t *testing.T) {
	qwen := []string{"low", "medium", "xhigh"}
	if got := fitEffort("high", qwen, "medium"); got != "medium" {
		t.Fatalf("high over Qwen3.8 levels (default medium) = %q, want medium", got)
	}
	if got := fitEffort("high", qwen, ""); got != "xhigh" {
		t.Fatalf("without a default the old tie rule (higher) applies, got %q", got)
	}
	ds := []string{"low", "high", "max"}
	if got := fitEffort("xhigh", ds, "high"); got != "high" {
		t.Fatalf("xhigh over DeepSeek-Flash levels (default high) = %q, want high", got)
	}
	if got := fitEffort("medium", ds, "high"); got != "high" {
		t.Fatalf("medium over DeepSeek-Flash levels = %q, want high", got)
	}
	if got := fitEffort("max", qwen, "medium"); got != "xhigh" {
		t.Fatalf("max over Qwen3.8 levels = %q, want xhigh", got)
	}
}

func TestFitEffortAliasesAndUnknown(t *testing.T) {
	for _, off := range []string{"off", "disabled", "OFF", "False", "0"} {
		if got := fitEffort(off, []string{"low", "high"}, "high"); got != "none" {
			t.Errorf("fitEffort(%q) = %q, want none", off, got)
		}
	}
	if got := fitEffort("none", []string{"low", "high"}, "high"); got != "none" {
		t.Fatalf("none must stay none, got %q", got)
	}
	if got := fitEffort("bogus", []string{"low", "high", "max"}, "high"); got != "high" {
		t.Fatalf("unknown level must go to the default gear, got %q", got)
	}
}

// is_reasoning at the top level is authoritative over thinking_config: the CN
// DeepSeek-Flash entry says is_reasoning=false while still carrying an effort
// table, and the old order read it as a reasoning model.
func TestCatalogIsReasoningPrefersTopLevel(t *testing.T) {
	raw := map[string]interface{}{
		"chat": []interface{}{
			map[string]interface{}{
				"key": "dfmodel", "display_name": "DeepSeek-Flash", "enable": true,
				"is_reasoning": false,
				"thinking_config": map[string]interface{}{
					"disabled": map[string]interface{}{},
					"enabled": map[string]interface{}{"efforts": map[string]interface{}{
						"low":  map[string]interface{}{},
						"high": map[string]interface{}{"is_default": true},
						"max":  map[string]interface{}{},
					}},
				},
			},
		},
	}
	cat := extractCatalog(raw)
	caps := cat.Caps["dfmodel"]
	if caps == nil {
		t.Fatal("no caps")
	}
	if caps.IsReasoning {
		t.Fatal("is_reasoning=false must win over thinking_config")
	}
	if len(caps.Efforts) != 3 || caps.DefaultEffort != "high" {
		t.Fatalf("efforts/default must still be parsed: %v / %q", caps.Efforts, caps.DefaultEffort)
	}
	raw["chat"].([]interface{})[0].(map[string]interface{})["is_reasoning"] = true
	if !extractCatalog(raw).Caps["dfmodel"].IsReasoning {
		t.Fatal("is_reasoning=true must read as a reasoning model")
	}
}

func TestCatalogParsesEfforts(t *testing.T) {
	raw := map[string]interface{}{
		"chat": []interface{}{
			map[string]interface{}{
				"key": "qmodel_38max", "display_name": "Qwen3.8-Max", "enable": true,
				"price_factor": 0.5,
				"thinking_config": map[string]interface{}{
					"enabled": map[string]interface{}{
						"efforts": map[string]interface{}{
							"low":    map[string]interface{}{"is_default": false},
							"medium": map[string]interface{}{"is_default": true},
							"xhigh":  map[string]interface{}{"is_default": false},
						},
					},
				},
			},
		},
	}
	cat := extractCatalog(raw)
	caps := cat.Caps["qmodel_38max"]
	if caps == nil {
		t.Fatal("no caps")
	}
	if len(caps.Efforts) != 3 {
		t.Fatalf("efforts = %v, want 3 parsed levels", caps.Efforts)
	}
	if caps.DefaultEffort != "medium" {
		t.Fatalf("defaultEffort = %q, want medium", caps.DefaultEffort)
	}
}
