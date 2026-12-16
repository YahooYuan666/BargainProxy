// 2026-12-16 上游巡检 P2-6（magpie a9c6dd77 #9460）：Google AI Studio 对
// {"type":["string","null"]} 回 400 "Proto field is not repeating, cannot start
// list"，整包 tools 一起失效。这里按 antigravity 的口径折叠：首类型为准，
// null 变成 nullable:true。
package aistudio

import (
	"testing"
)

func schemaOf(t *testing.T, in map[string]any) map[string]any {
	t.Helper()
	return sanitizeSchema(in)
}

func TestScan1216FoldUnionTypeArray(t *testing.T) {
	out := schemaOf(t, map[string]any{"type": []any{"string", "null"}})
	if out == nil || out["type"] != "string" || out["nullable"] != true {
		t.Fatalf("folded = %v, want type=string nullable=true", out)
	}

	out = schemaOf(t, map[string]any{
		"type": []any{"object", "null"},
		"properties": map[string]any{
			"name": map[string]any{"type": []any{"string", "null"}},
		},
	})
	if out == nil || out["type"] != "object" || out["nullable"] != true {
		t.Fatalf("object fold = %v", out)
	}
	props := out["properties"].(map[string]any)
	name := props["name"].(map[string]any)
	if name["type"] != "string" || name["nullable"] != true {
		t.Fatalf("nested fold = %v", name)
	}

	// Union of two real types keeps the first — the API subset has no union.
	out = schemaOf(t, map[string]any{"type": []any{"integer", "string"}})
	if out == nil || out["type"] != "integer" {
		t.Fatalf("two-real-type union = %v", out)
	}

	// items array is folded too.
	out = schemaOf(t, map[string]any{
		"type":  "array",
		"items": map[string]any{"type": []any{"number", "null"}},
	})
	items := out["items"].(map[string]any)
	if items["type"] != "number" || items["nullable"] != true {
		t.Fatalf("items fold = %v", items)
	}
}

func TestScan1216UnionTypeOnlyNullDropsNode(t *testing.T) {
	if out := schemaOf(t, map[string]any{"type": []any{"null"}}); out != nil {
		t.Fatalf("null-only type must leave no expressible node, got %v", out)
	}
	// A plain string type is untouched.
	if out := schemaOf(t, map[string]any{"type": "string"}); out == nil || out["type"] != "string" || out["nullable"] != nil {
		t.Fatalf("plain string changed: %v", out)
	}
}
