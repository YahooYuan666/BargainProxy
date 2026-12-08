// 2026-12-09 上游巡检（misakano 903d1090, issue #333）：pattern 引用 NUL 码位
// 时上游会把整包 tools 用 400/11133 否掉。RE2 自己编得过 `\x{0}`，所以「编译
// 通过就保留」挡不住；按「编不过」同口径丢弃。上游 35 次真号未复现，因此这是
// fail-safe：丢掉一条 pattern 只放宽一条本地入参正则。
package prompt

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestScan1209Re2PatternDropsNulReferences(t *testing.T) {
	bs := `\`
	cases := []struct {
		name string
		in   string
		want bool // true = pattern may stay
	}{
		{"re2 nul braced", `^[^` + bs + bs + `x{0000}]*$`, false},
		{"re2 nul hex", `^[^` + bs + bs + `x00]*$`, false},
		{"js nul double escaped", `^[^` + bs + bs + `u0000]*$`, false},
		{"raw nul byte", "^[^\x00]*$", false},
		{"caret notation kept", `^[^` + bs + bs + `^@]*$`, true},
		{"non-nul hex class kept", `^[^` + bs + bs + `x41]*$`, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, ok := re2Pattern(c.in)
			if ok != c.want {
				t.Fatalf("re2Pattern(%q) kept=%v, want %v", c.in, ok, c.want)
			}
		})
	}
}

// The schema walker must DELETE the offending pattern (and keep every other
// keyword) rather than passing it through.
func TestScan1209SchemaWalkerDeletesNulPattern(t *testing.T) {
	var schema map[string]any
	src := `{"type":"object","properties":{"v":{"type":"string","pattern":"^[^\\x{0000}]*$"}}}`
	if err := json.Unmarshal([]byte(src), &schema); err != nil {
		t.Fatal(err)
	}
	if !CoerceSchemaKeywordTypes(schema) {
		t.Fatal("a NUL-referencing pattern must count as a change")
	}
	props := schema["properties"].(map[string]any)
	field := props["v"].(map[string]any)
	if _, present := field["pattern"]; present {
		t.Fatalf("pattern must be dropped, got %q", field["pattern"])
	}
	if field["type"] != "string" {
		t.Fatalf("other keywords must survive, got %v", field)
	}
}

// A legal pattern is byte-identical after the walk (no accidental rewrites).
func TestScan1209LegalPatternUntouched(t *testing.T) {
	var schema map[string]any
	src := `{"type":"object","properties":{"v":{"type":"string","pattern":"^[a-z0-9_-]+$"}}}`
	if err := json.Unmarshal([]byte(src), &schema); err != nil {
		t.Fatal(err)
	}
	CoerceSchemaKeywordTypes(schema)
	got := schema["properties"].(map[string]any)["v"].(map[string]any)["pattern"]
	if got != "^[a-z0-9_-]+$" {
		t.Fatalf("pattern rewritten to %q", got)
	}
	if strings.Contains(got.(string), "\x00") {
		t.Fatal("unexpected NUL")
	}
}
