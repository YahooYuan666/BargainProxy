// Static context-window table for /v1/models metadata.
//
// Ported from the MIT-licensed workbuddy2api-panel context catalog
// (internal/upstream/context_catalog.go; see NOTICE). Values are upstream
// maxInputTokens measurements recorded there (CN side) plus models.dev
// consensus entries; each family keeps the reference's source annotation.
//
// Unknown models are omitted entirely — unlike the reference, this gateway
// does not advertise a padded 1M default (ticket 13C: 不拉满伪装).
package config

import "strings"

var contextLengths = map[string]int{
	// GLM (z-ai): 实测 CN maxInputTokens + models.dev 共识.
	"glm-5.4":              1000000, // models.dev 2026-11-23 (the model); AutoClaw serves 1048576 on its own channel only
	"glm-5.3-flashx-legal": 307200,  // same catalog read
	"glm-5.3":              1000000,
	"glm-5.3-flash":        1000000,
	"glm-5.2":              1000000,
	"glm-5.1":              200000,

	// Kimi (moonshot).
	"kimi-k3":   1048576, // models.dev 官方
	"kimi-k2.7": 256000,  // 实测 CN
	"kimi-k2.6": 256000,  // 实测 CN
	"kimi-k2.5": 164000,  // 实测（global 侧同 id 外推）

	// MiniMax (tencent).
	"minimax-m3": 512000, // 实测 CN

	// DeepSeek.
	"deepseek-v4-pro":     1000000, // 实测 CN
	"deepseek-v4-flash":   1000000, // 实测 CN
	"deepseek-v4.1-flash": 1000000, // 实测外推 + models.dev 共识

	// Google.
	"gemini-3.5-flash": 1048576, // models.dev 共识

	// Hy4（混元4，workbuddy CN+global 2026-11-23 /v3/config）:
	// contextWindow.defaultLength=300000，supportedLengths 300k/600k/960k，
	// maxInputTokens=960000。网关不协商扩展长度，只发布客户端展示的 300K。
	// BP-359: the canonical ids /v1/models publishes are hy4 / hy4-flash; the
	// native bindings (hy4std / hy4flash / hy4flash-free) are listed too because
	// the router asks with both and the clamping path only saw the native form.
	"hy4std":        300000,
	"hy4flash":      300000,
	"hy4flash-free": 300000,
	"hy4":           300000,
	"hy4-flash":     300000,

	// BP-359: the rows below were declared in modelspec.go (and therefore
	// published by /v1/models) but never recorded here, so the context-sizing
	// path could not find them. Every value is the one modelspec.go already
	// carried for that id — this closes the gap without inventing a new figure.
	"glm-5.3-flashx":        1000000,
	"qwen3.8-max":           1000000,
	"qwen3.8-flash":         1000000,
	"qwen3.5-plus":          1000000,
	"qwen3.6-plus":          1000000,
	"qwen3.7-plus":          1000000,
	"qwen3.7-max":           1000000,
	"qwen-3.5":              1000000,
	"qwen-3.6-plus":         1000000,
	"mimo-v2.6-flash":       1000000,
	"mimo-v2.6-pro":         1000000,
	"minimax-m2.7":          1000000,
	"minimax-m3.1-flash":    1000000,
	"deepseek-flash":        1000000,
	"doubao-seed-2.1-pro":   256000,
	"doubao-seed-code":      256000,
	"doubao-seed-2-1-pro":   256000,
	"doubao-seed-2-1-turbo": 256000,
	"kimi-k3-1":             1048576,
	"kimi-k3.1-pro":         1048576,

	"qwen4-max":             1000000,
	"qwen4-max-preview":     1000000, // retired preview spelling; kept as alias
	"gemini-4-hydrogen":     1048576,
	"gemini-4-hydrogen-api": 1048576,
}

// ContextLength returns the advertised context window (in tokens) for a model
// id. ok=false for models absent from the table (callers omit the field).
func ContextLength(model string) (int, bool) {
	n, ok := contextLengths[strings.ToLower(strings.TrimSpace(model))]
	return n, ok
}
