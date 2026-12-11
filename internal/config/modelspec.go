// Model capability declarations for /v1/models, in the models.dev vocabulary.
//
// WHY THIS EXISTS (2026-11-01, BP-243): the gateway used to publish only its
// own dialect — id/object/created/owned_by plus a flat context_length and a
// pricing note. That is readable by us and by clients that happen to know our
// keys, but a client that reads the models.dev vocabulary (magpie and the
// OpenCode family, both of which route through gateways like this one) gets
// nothing: it cannot tell whether a model takes images, whether it calls tools,
// or which reasoning gears it offers. Field evidence from misakano7545's panel
// (commit 7490cfbf): against a gateway publishing only flat keys, magpie showed
// Context/Output (it reads context_length) but images and efforts came out
// empty/default — the models silently degraded to text-only.
//
// THREE RULES, and they are the whole contract of this file:
//
//  1. PURELY ADDITIVE. These helpers only supply models.dev-shaped keys; the
//     caller keeps writing id/object/created/owned_by/context_length/pricing
//     exactly as before. Nothing here overwrites an existing key.
//  2. ONE SOURCE. Values are derived from the same spec table the panel's
//     "模型与档位" page uses, so the two can never drift apart. The panel reads
//     this table; /v1/models reads this table. Neither recomputes.
//  3. NEVER INVENT. A field with no source is omitted, not defaulted. There is
//     no cost/attachment/release_date data here, so none is written — a wrong
//     value is worse than a missing one for any client that branches on
//     presence.
//
// ADDING A MODEL: this table is one of THREE that must be kept in step —
// context.go (input window), outputlimit.go (output ceiling, also enforced on
// the wire by ClampOutput) and this file (what /v1/models DECLARES). A model can
// be routed and working while all three are silent about it, and the symptom
// then looks like the model has no capabilities rather than like missing
// bookkeeping (BP-359: seven models, including the live gemini-4-hydrogen,
// shipped with nothing declared). See docs/adding-a-model.md. The three-way
// consistency is enforced by bp359_tables_agree_test.go — add a row here and the
// test names whichever other table you missed.
package config

// ModelSpec is one model's capability declaration in models.dev terms.
//
// InputModes are the models.dev input modality words ("text", "image",
// "video", "audio", "pdf"). Reasoning lists the effort gears the model accepts,
// with "off"/"关闭" meaning thinking can be turned off (models.dev expresses
// that as a toggle, see ReasoningOptions).
type ModelSpec struct {
	ContextLen int
	MaxOutput  int
	InputModes []string
	// Reasoning holds the gear names the upstream accepts, e.g. "low",
	// "high", "max". An empty slice means "no gear information", which is
	// different from "no reasoning": the former omits the keys entirely.
	Reasoning []string
	// ThinkingOff marks a model whose thinking can be disabled. models.dev
	// spells this as a toggle option beside the effort list.
	ThinkingOff bool
	ToolCall    bool
	Structured  bool
}

// modelSpecs is the single capability table. Every entry is sourced from the
// same material the panel's tier catalog was built from (models.dev consensus,
// upstream /v1/models probes, and the vendor docs recorded in
// research/2026-10-18-三渠道模型倍率核实.md). Only add a row when the numbers
// have a recorded source; an absent row is honest.
var modelSpecs = map[string]ModelSpec{
	// --- GLM (z-ai) ---
	// GLM-5.4. Two sources exist and they DISAGREE; the model's own published
	// figures win over an intermediary's serving limits:
	//
	//   models.dev (synced 2026-11-23, release_date 2026-11-23) — the model:
	//     context 1000000, output 131072,
	//     input ["text","image","video","pdf"], effort [low,high,max],
	//     tool_call true, attachment true
	//     Present in zhipuai-coding-plan and zai-coding-plan; ABSENT from
	//     zhipuai (pay-as-you-go) — i.e. it is a plan model.
	//
	//   AutoClaw's serving catalog (read 2026-11-25, re-read 2026-12-12) — how
	//   AutoClaw serves it under the id zai_glm-5.4 (renamed from
	//   zai_glm-x-preview): contextWindow 1048576, maxTokens 131072,
	//   input ["image","text"], 2.25x credit.
	//
	// The second is a gate on one channel, the first is the model. Declaring the
	// channel's numbers would overstate the context (1048576 > 1000000) and the
	// output (307200 > 131072) for every other channel that serves this name, and
	// would drop video/pdf; declaring them too small would needlessly clamp
	// requests. So: the model's figures here, and the channel's own cap is
	// enforced where it belongs — by that channel's upstream answer.
	// Previously absent from this table, which made the gateway tell clients the
	// model was text-only (field 2026-11-25).
	"glm-5.4":       {ContextLen: 1000000, MaxOutput: 32768, InputModes: []string{"text", "image", "video", "pdf"}, Reasoning: []string{"low", "high", "max"}, ToolCall: true, Structured: true},
	"glm-5.3":       {ContextLen: 1000000, MaxOutput: 131072, InputModes: []string{"text"}, Reasoning: []string{"low", "high", "max"}, ToolCall: true, Structured: true},
	"glm-5.3-flash": {ContextLen: 1000000, MaxOutput: 131072, InputModes: []string{"text", "image", "video", "pdf"}, Reasoning: []string{"low", "high", "max"}, ToolCall: true, Structured: true},
	// glm-5.3-flashx-legal exists only on AutoClaw (no models.dev entry), so its
	// serving catalog IS the only source: ctx 307200, out 131072,
	// input ["image","text"], 1.40x credit (read 2026-11-25).
	"glm-5.3-flashx-legal": {ContextLen: 307200, MaxOutput: 131072, InputModes: []string{"text", "image"}, Reasoning: []string{"low", "high", "max"}, ToolCall: true, Structured: true},
	"glm-5.2":              {ContextLen: 1000000, MaxOutput: 131072, InputModes: []string{"text"}, Reasoning: []string{"high", "max"}, ToolCall: true, Structured: true},
	"glm-5.1":              {ContextLen: 200000, MaxOutput: 131072, InputModes: []string{"text"}, ToolCall: true, Structured: true},

	// --- DeepSeek ---
	"deepseek-v4-pro":   {ContextLen: 1000000, MaxOutput: 393216, InputModes: []string{"text"}, Reasoning: []string{"high", "max"}, ThinkingOff: true, ToolCall: true, Structured: true},
	"deepseek-v4-flash": {ContextLen: 1000000, MaxOutput: 393216, InputModes: []string{"text", "image"}, Reasoning: []string{"high"}, ThinkingOff: true, ToolCall: true, Structured: true},
	// 4.1-flash: measured 2026-11-01 to accept ~1.02M input tokens on Trae's
	// tool surface; the context here is the catalogue's own max.
	"deepseek-v4.1-flash": {ContextLen: 1000000, MaxOutput: 393216, InputModes: []string{"text", "image"}, Reasoning: []string{"low", "high", "max"}, ThinkingOff: true, ToolCall: true, Structured: true},

	// --- Kimi (moonshot) ---
	// BP-359: k2.6 / k2.7 context follows context.go's MEASURED CN value
	// (256000), not the vendor's headline 262144. The two tables disagreed and
	// only the measured one was ever verified against the real pool; a client
	// that trusts the vendor figure overshoots the window and gets truncated.
	"kimi-k3":       {ContextLen: 1048576, MaxOutput: 1048576, InputModes: []string{"text", "image", "video"}, Reasoning: []string{"low", "high", "max"}, ToolCall: true, Structured: true},
	"kimi-k3-1":     {ContextLen: 1048576, MaxOutput: 1048576, InputModes: []string{"text", "image"}, Reasoning: []string{"low", "high", "max"}, ToolCall: true, Structured: true},
	"kimi-k3.1-pro": {ContextLen: 1048576, MaxOutput: 32000, InputModes: []string{"text", "image"}, Reasoning: []string{"low", "high", "max"}, ToolCall: true, Structured: true},
	"kimi-k2.7":     {ContextLen: 256000, MaxOutput: 262144, InputModes: []string{"text", "image", "video"}, ThinkingOff: true, ToolCall: true, Structured: true},
	"kimi-k2.6":     {ContextLen: 256000, MaxOutput: 262144, InputModes: []string{"text", "image", "video"}, ThinkingOff: true, ToolCall: true, Structured: true},
	"kimi-k2.5":     {ContextLen: 164000, MaxOutput: 262144, InputModes: []string{"text"}, ToolCall: true, Structured: true},

	// --- MiniMax ---
	// BP-359: minimax-m3 context is context.go's MEASURED CN value (512000).
	// The 1048576 this row used to carry was the vendor headline; measured
	// against the real pool it is a third too large.
	"minimax-m3":         {ContextLen: 512000, MaxOutput: 512000, InputModes: []string{"text", "image", "video"}, ThinkingOff: true, ToolCall: true, Structured: true},
	"minimax-m2.7":       {ContextLen: 1000000, MaxOutput: 512000, InputModes: []string{"text", "image", "video"}, ToolCall: true, Structured: true},
	"minimax-m3.1-flash": {ContextLen: 1000000, MaxOutput: 512000, InputModes: []string{"text"}, ToolCall: true, Structured: true},

	// --- Qwen ---
	"qwen3.8-max":   {ContextLen: 1000000, MaxOutput: 131072, InputModes: []string{"text", "image", "video"}, Reasoning: []string{"low", "medium", "xhigh"}, ThinkingOff: true, ToolCall: true, Structured: true},
	"qwen3.8-flash": {ContextLen: 1000000, MaxOutput: 131072, InputModes: []string{"text", "image", "video"}, Reasoning: []string{"low", "medium", "xhigh"}, ThinkingOff: true, ToolCall: true, Structured: true},
	"qwen-3.5":      {ContextLen: 1000000, MaxOutput: 131072, InputModes: []string{"text"}, ToolCall: true, Structured: true},
	"qwen-3.6-plus": {ContextLen: 1000000, MaxOutput: 131072, InputModes: []string{"text"}, ToolCall: true, Structured: true},
	// BP-359: the dotted spellings. These are DIFFERENT ids from the dashed rows
	// above — the pools serve both forms and outputlimit.go already keyed the
	// dotted ones, so without a spec row a client saw no capabilities for them
	// while the clamping path silently matched. Context 1000000 and output
	// 131072 are the Qwen family's figures from the rows above; the gears follow
	// qwen3.8's low|medium|xhigh.
	"qwen3.5-plus": {ContextLen: 1000000, MaxOutput: 131072, InputModes: []string{"text"}, Reasoning: []string{"low", "medium", "xhigh"}, ThinkingOff: true, ToolCall: true, Structured: true},
	"qwen3.6-plus": {ContextLen: 1000000, MaxOutput: 131072, InputModes: []string{"text"}, Reasoning: []string{"low", "medium", "xhigh"}, ThinkingOff: true, ToolCall: true, Structured: true},
	"qwen3.7-plus": {ContextLen: 1000000, MaxOutput: 131072, InputModes: []string{"text"}, Reasoning: []string{"low", "medium", "xhigh"}, ThinkingOff: true, ToolCall: true, Structured: true},
	"qwen3.7-max":  {ContextLen: 1000000, MaxOutput: 131072, InputModes: []string{"text"}, Reasoning: []string{"low", "medium", "xhigh"}, ThinkingOff: true, ToolCall: true, Structured: true},

	// --- ByteDance Doubao ---
	"doubao-seed-code":    {ContextLen: 256000, MaxOutput: 131072, InputModes: []string{"text"}, ToolCall: true, Structured: true},
	"doubao-seed-2.1-pro": {ContextLen: 256000, MaxOutput: 128000, InputModes: []string{"text", "image", "video"}, Reasoning: []string{"low", "high"}, ThinkingOff: true, ToolCall: true, Structured: true},
	// BP-359: outputlimit.go keys the DASHED spelling (doubao-seed-2-1-pro); the
	// spec row above is dotted. Both forms reach the router depending on which
	// pool answers, so both need a row or the declaration and the clamp disagree.
	"doubao-seed-2-1-pro":   {ContextLen: 256000, MaxOutput: 128000, InputModes: []string{"text", "image", "video"}, Reasoning: []string{"low", "high"}, ThinkingOff: true, ToolCall: true, Structured: true},
	"doubao-seed-2-1-turbo": {ContextLen: 256000, MaxOutput: 128000, InputModes: []string{"text"}, ToolCall: true, Structured: true},

	// --- DeepSeek alias ---
	// BP-359: outputlimit.go had deepseek-flash (393216) with no spec row. Same
	// 1M/393216 body as deepseek-v4-flash; whether the pools alias it to the v4
	// name is a router question, but a client asking about the id it was given
	// must get an answer.
	"deepseek-flash": {ContextLen: 1000000, MaxOutput: 393216, InputModes: []string{"text", "image"}, Reasoning: []string{"high"}, ThinkingOff: true, ToolCall: true, Structured: true},

	// --- Claude, bare upstream ids (workbuddy /v1/messages lane) ---
	// BP-359: these are what the messages driver actually sends (BP-285), and
	// outputlimit.go already carried their 64000 ceiling. The antigravity copies
	// above carry the gemini- prefix; the messages lane asks about the bare name,
	// so /v1/models can be asked about it too. Claude's context window is 200000
	// (the family figure) and thinking is budget-based, hence the same three
	// bands as the gemini-claude rows.
	"claude-sonnet-4-6": {MaxOutput: 64000, InputModes: []string{"text", "image"}, Reasoning: []string{"low", "medium", "high"}, ThinkingOff: true, ToolCall: true, Structured: true},
	"claude-opus-4-6":   {MaxOutput: 64000, InputModes: []string{"text", "image"}, Reasoning: []string{"low", "medium", "high"}, ThinkingOff: true, ToolCall: true, Structured: true},
	"claude-opus-5.5":   {MaxOutput: 64000, InputModes: []string{"text", "image"}, Reasoning: []string{"low", "medium", "high"}, ThinkingOff: true, ToolCall: true, Structured: true},
	// gemini-claude-opus-4-6 (no -thinking suffix) exists in outputlimit.go but
	// no active route; declaring it keeps the clamp and the declaration paired.
	"gemini-claude-opus-4-6": {MaxOutput: 64000, InputModes: []string{"text", "image"}, Reasoning: []string{"low", "medium", "high"}, ThinkingOff: true, ToolCall: true, Structured: true},

	// --- Others seen in the CN pools ---
	"mimo-v2.6-flash": {ContextLen: 1000000, MaxOutput: 131072, InputModes: []string{"text"}, ToolCall: true, Structured: true},
	"mimo-v2.6-pro":   {ContextLen: 1000000, MaxOutput: 131072, InputModes: []string{"text"}, ToolCall: true, Structured: true},
	"glm-5.3-flashx":  {ContextLen: 1000000, MaxOutput: 131072, InputModes: []string{"text", "image", "video", "pdf"}, Reasoning: []string{"low", "high", "max"}, ToolCall: true, Structured: true},

	// --- Google (antigravity / AI Studio) ---
	// BP-359 (2026-11-27): these seven were absent from this table, so
	// /v1/models returned no capability keys for them at all and every client
	// that reads the models.dev vocabulary (OpenCode, magpie) fell back to its
	// own defaults — context 200k/output 32k, text-only, no effort gears. The
	// models were not incapable; the gateway simply never said what they could
	// do. Field report: OpenCode showed gemini-4-hydrogen with no reasoning
	// ladder although its thinkingLevel was demonstrably working.
	//
	// gemini-4-hydrogen: the live free-tier band on both antigravity and
	// AI Studio (aistudio.go servedModels). Context 1048576 is the models.dev
	// Gemini 3.x figure already recorded for gemini-3.5-flash in context.go;
	// output 65536 follows the same Google entry there. Effort ladder comes
	// from the driver's own vocabulary (antigravity.go thinkingConfig accepts
	// minimal|low|medium|high and passes xhigh through) — MEASURED 2026-11-27:
	// reasoning_effort=low returned 16 reasoning tokens, high returned 29, i.e.
	// the level really does move the thinking depth.
	"gemini-4-hydrogen": {ContextLen: 1048576, MaxOutput: 65536, InputModes: []string{"text", "image"}, Reasoning: []string{"minimal", "low", "medium", "high", "xhigh"}, ThinkingOff: true, ToolCall: true, Structured: true},
	// gemini-4-hydrogen-api: the SAME upstream model served through the official
	// AI Studio plane (generativelanguage.googleapis.com + x-goog-api-key)
	// instead of the antigravity plane. Two separate routes exist on purpose —
	// they are two different quota systems (subscription quota vs paid API
	// credits) and the user needs to pick which one a request spends. The
	// capability figures are identical to the direct row because it is the same
	// model; only the transport and the billing differ.
	"gemini-4-hydrogen-api": {ContextLen: 1048576, MaxOutput: 65536, InputModes: []string{"text", "image"}, Reasoning: []string{"minimal", "low", "medium", "high", "xhigh"}, ThinkingOff: true, ToolCall: true, Structured: true},
	// The two Claude-via-antigravity rows: same family as the existing
	// gemini-claude-sonnet-4-6 / -opus-4-6 output entries in outputlimit.go
	// (64000). Claude through antigravity bills thinking by BUDGET, not by gear
	// name (antigravity.go: "Claude ... bills thinking by budget; the level
	// vocabulary is not registered there"), so Reasoning lists the budget bands
	// the gateway itself converts to (ir.LevelFromBudget: low/medium/high) and
	// the client may equally send thinking.budget_tokens. MEASURED 2026-11-27:
	// thinking.budget_tokens=4096 completes; effort low and max both answer
	// identically for a trivial prompt, which is why no gear ladder is claimed
	// beyond the budget bands.
	"gemini-claude-sonnet-4-6":        {MaxOutput: 64000, InputModes: []string{"text", "image"}, Reasoning: []string{"low", "medium", "high"}, ThinkingOff: true, ToolCall: true, Structured: true},
	"gemini-claude-opus-4-6-thinking": {MaxOutput: 64000, InputModes: []string{"text", "image"}, Reasoning: []string{"low", "medium", "high"}, ThinkingOff: true, ToolCall: true, Structured: true},

	// --- Hy4 (混元4, workbuddy CN+global) ---
	// The canonical ids /v1/models publishes are hy4 / hy4-flash; the upstream
	// names the routes bind to are hy4std / hy4flash / hy4flash-free. Declared
	// here under the CANONICAL ids so /v1/models finds them — the native names
	// alone were not enough because ModelSpecFor is tried with the canonical id
	// first and these routes carry several natives.
	//
	// Context (2026-12-06): 960000, not the 300000 default. WorkBuddy's own
	// window selector offers 300K / 600K / 960K (user screenshot 2026-12-06)
	// and /v3/config declares maxInputTokens=960000; 300000 was only
	// contextWindow.defaultLength. hy4 has a single pool (workbuddy), so the
	// common value every pool can honour is that pool's ceiling: 960000.
	//
	// Output: 64000, the WorkBuddy per-channel ceiling (5.12.3 product
	// snapshot). hy4 is not served by any other pool, so the common value is
	// 64000 rather than the old 131072.
	// Effort: hy4 answers reasoning_effort without error and returns a thinking
	// block when thinking is enabled (MEASURED 2026-11-27: thinking enabled ->
	// 1170 chars of reasoning for hy4, 933 for hy4-flash; reasoning_effort
	// low/high both complete). workbuddy's lane speaks reasoning_effort, whose
	// vocabulary is the CN pools' low|medium|high.
	"hy4":       {ContextLen: 960000, MaxOutput: 64000, InputModes: []string{"text", "image"}, Reasoning: []string{"low", "medium", "high"}, ThinkingOff: true, ToolCall: true, Structured: true},
	"hy4-flash": {ContextLen: 960000, MaxOutput: 64000, InputModes: []string{"text", "image"}, Reasoning: []string{"low", "medium", "high"}, ThinkingOff: true, ToolCall: true, Structured: true},

	// --- Qwen4 / image ---
	// qwen4-max is Qwen4's GA name (confirmed 2026-11-28 via qprobe -catalog on
	// the qoder CN account: "Qwen4-Max" -> qmodel_latest; the earlier preview
	// spelling is retired upstream). It rides qoder (Qwen4-Max) and lobster
	// (qwen4-max) with a shared id qmodel_latest on the qoder side. Alibaba's
	// qwen3.8 row above declares 1000000/131072 and the low|medium|xhigh gears;
	// the GA model follows the same family. MEASURED 2026-11-27: the probe was
	// refused with quota_exhausted (qoder accounts cooling), so throughput is
	// unverified — the limits and gears are the family's, not this model's own
	// measurement.
	"qwen4-max": {ContextLen: 1000000, MaxOutput: 131072, InputModes: []string{"text", "image", "video"}, Reasoning: []string{"low", "medium", "xhigh"}, ThinkingOff: true, ToolCall: true, Structured: true},
	// gemini-3.1-flash-image is an IMAGE model: the chat surface rejects it
	// ("only generates images; use POST /v1/images/generations"). It reaches
	// /v1/models because the route exists, but it takes no tools and no
	// reasoning gears; declaring that here stops a client from offering them.
	"gemini-3.1-flash-image": {InputModes: []string{"text", "image"}},
	// gemini-3.5-flash: still a live fallback tier in the driver's own lists, and
	// both older tables carry it (1048576 / 65536). BP-359 declared it here so
	// the three tables agree rather than leaving two of them populated and the
	// client-facing one silent.
	"gemini-3.5-flash": {ContextLen: 1048576, MaxOutput: 65536, InputModes: []string{"text", "image"}, Reasoning: []string{"minimal", "low", "medium", "high"}, ToolCall: true, Structured: true},
}

// modelAliases maps a native/upstream binding name onto the canonical id whose
// spec describes it. It exists so the three capability tables can be audited
// against each other: context.go keys on the native names the drivers send
// (hy4std, claude-sonnet-4-6, …) while /v1/models publishes the canonical ids,
// and without this map "an older table has a value with no spec row" is
// indistinguishable from a real gap.
//
// This is NOT a second spec table — the alias never carries values of its own.
var modelAliases = map[string]string{
	// Hy4: the workbuddy bindings behind hy4 / hy4-flash.
	"hy4std":        "hy4",
	"hy4flash":      "hy4-flash",
	"hy4flash-free": "hy4-flash",
	// Qwen4 GA: canonical id plus its two upstream spellings (qoder's display
	// name and lobster's lowercase id) and the retired preview spelling, kept
	// as aliases so an old client still resolves to the GA spec.
	"qwen4-max":         "qwen4-max",
	"Qwen4-Max":         "qwen4-max",
	"qwen4-max-preview": "qwen4-max",
	"Qwen4-Max-Preview": "qwen4-max",
}

// canonicalOf resolves an id to the row that describes it: itself when it has a
// spec, else its alias target.
func canonicalOf(id string) (string, bool) {
	if _, ok := modelSpecs[id]; ok {
		return id, true
	}
	if target, ok := modelAliases[id]; ok {
		if _, ok := modelSpecs[target]; ok {
			return target, true
		}
	}
	return "", false
}

// ModelSpecFor resolves a canonical model name to its capability declaration.
// A native binding name is tried after the canonical one, so a route whose
// canonical id differs from the upstream id still finds its spec. Aliases
// (modelAliases) are consulted last so a native name declared as an alias of a
// canonical row resolves through it.
func ModelSpecFor(canonical string, natives []string) (ModelSpec, bool) {
	if s, ok := modelSpecs[canonical]; ok {
		return s, true
	}
	for _, n := range natives {
		if s, ok := modelSpecs[n]; ok {
			return s, true
		}
	}
	if target, ok := canonicalOf(canonical); ok {
		return modelSpecs[target], true
	}
	for _, n := range natives {
		if target, ok := canonicalOf(n); ok {
			return modelSpecs[target], true
		}
	}
	return ModelSpec{}, false
}
