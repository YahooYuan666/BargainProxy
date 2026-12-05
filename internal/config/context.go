// Context-window table for /v1/models metadata.
//
// SINGLE SOURCE (2026-12-06 consolidation): the numbers live in modelSpecs
// (modelspec.go). This file derives the lookup map from that table plus the
// native-name aliases, so a value can never be edited in two places and drift.
// A native binding name that is not a canonical id resolves through
// modelAliases (hy4std -> hy4, qwen4-max-preview -> qwen4-max).
//
// Unknown models are omitted entirely — unlike the reference, this gateway
// does not advertise a padded 1M default (ticket 13C: 不拉满伪装).
package config

import "strings"

// contextLengths is DERIVED from modelSpecs at init. Do not hand-edit values
// here: add a row to modelSpecs (and an alias if the native name differs).
//
// hy4 / hy4-flash = 960000: the WorkBuddy window selector offers
// 300K/600K/960K and /v3/config declares maxInputTokens=960000; 300000 was
// only contextWindow.defaultLength. hy4 has a single pool, so 960000 is the
// common value. See modelspec.go for the full note.
var contextLengths = map[string]int{}

func init() {
	for id, spec := range modelSpecs {
		if spec.ContextLen > 0 {
			contextLengths[id] = spec.ContextLen
		}
	}
	for native, canonical := range modelAliases {
		if spec, ok := modelSpecs[canonical]; ok && spec.ContextLen > 0 {
			contextLengths[native] = spec.ContextLen
		}
	}
}

// ContextLength returns the advertised context window (in tokens) for a model
// id. ok=false for models absent from the table (callers omit the field).
func ContextLength(model string) (int, bool) {
	n, ok := contextLengths[strings.ToLower(strings.TrimSpace(model))]
	return n, ok
}
