// Output-token limits and request-side clamping.
//
// Two separate problems live here, both about max_tokens:
//
//  1. TOO SMALL. Some upstreams reject a tiny max_tokens with a 400 whose
//     wording carries the minimum ("max_tokens: 1 is less than the minimum of
//     16"). A client that sends max_tokens=1 as a liveness probe therefore
//     looks like a broken gateway. floorFromMessage recovers that number so the
//     call can be retried once with a legal value.
//
//  2. TOO LARGE. Every model has its own output ceiling. Sending
//     max_tokens=100000 to a model that stops at 32000 gets either a 400 or a
//     silent truncation, and a silent truncation is worse: the client sees a
//     short answer and has no idea it was our doing. clampOutput caps the
//     request at the model's real ceiling before it leaves the gateway.
//
// The table is deliberately conservative: a value is listed only when the
// model's published ceiling is known. An unlisted model is left untouched
// rather than given an invented limit (the same discipline as context.go:
// 不拉满伪装).

package config

import (
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// outputLimits maps a canonical or upstream model id to its maximum output
// tokens.
//
// SOURCE OF TRUTH: the vendor's published ceiling as registered on models.dev,
// taken from the official provider entry (zai/zhipuai for GLM, deepseek for
// DeepSeek, moonshotai for Kimi, alibaba for Qwen). Verified 2026-10-23 against
// models.dev api.json (5.87 MB) AND against the upstream itself, because a
// catalogue number and the wall the upstream enforces are two different facts:
//
//   - Parameter acceptance (scripts/wbprobe, direct to workbuddy):
//     glm-5.3 accepted max_tokens=131072 / 200000 / 500000, all 200;
//     deepseek-v4.1-flash accepted 393216 / 50000 / 32000, all 200.
//   - Real long generation (scripts/wbprobe -timeout, so the probe's own 90s
//     deadline does not cut it): glm-5.3 produced 18743 output tokens under
//     max_tokens=60000 and ended stop=stop; the request log holds a
//     39050-token deepseek-v4.1-flash answer from 2026-10-16.
//
// The previous table said 32000 for nearly everything. That number was not the
// upstream's wall — it was silently cutting legal output budgets (review
// finding P3, 2026-10-23: the live log was rewriting 131072 -> 32000 on
// requests the model could serve).
//
// Discipline unchanged: a value is listed only when the ceiling is known. An
// unlisted model is left untouched rather than given an invented limit
// (不拉满伪装).
// outputLimitOverrides is the FALLBACK list for names that do not resolve
// through modelSpecs + modelAliases. Since the 2026-12-06 consolidation the
// canonical numbers live in modelSpecs; this table is only consulted when a
// key is absent there. Do not add a canonical model here — add a spec row.
var outputLimitOverrides = map[string]int{
	// DeepSeek V4 family. models.dev official `deepseek` entries give 393216
	// for v4-pro and v4-flash; v4.1-flash has no `deepseek` entry but the
	// high-fidelity resellers (cortecs/requesty/neuralwatt) all register
	// 393216 too, so the family shares one ceiling.
	"deepseek-v4-pro":     393216,
	"deepseek-v4-flash":   393216,
	"deepseek-v4.1-flash": 393216,
	"deepseek-flash":      393216,

	// GLM-5.3 family: 131072 across every official entry (zai, zhipuai,
	// zai-coding-plan, zhipuai-coding-plan, alibaba-cn, ...).
	"glm-5.4":              32768,  // min across pools: WorkBuddy's ceiling; AutoClaw serves 131072/307200 on its own channel only
	"glm-5.3-flashx-legal": 131072, // same catalog read
	"glm-5.3":              131072,
	"glm-5.3-flash":        131072,
	"glm-5.3-flashx":       131072,
	"glm-5.2":              131072,
	"glm-5.1":              131072,

	// Kimi K3: moonshotai / moonshotai-cn register 1048576; the many resellers
	// cap at 131072. Use the vendor's own figure.
	"kimi-k3": 1048576,
	// BP-359: the two other K3 spellings the router serves. Same vendor figure.
	"kimi-k3-1":     1048576,
	"kimi-k3.1-pro": 32000,
	"kimi-k2.7":     262144,
	"kimi-k2.6":     262144,
	"kimi-k2.5":     262144,

	// Qwen 3.8: 131072 on alibaba / alibaba-cn (the vendor entries).
	"qwen3.8-max":   131072,
	"qwen3.8-flash": 131072,
	"qwen3.5-plus":  131072,
	"qwen3.6-plus":  131072,
	"qwen3.7-max":   131072,
	"qwen3.7-plus":  131072,
	// BP-359: the dashed spellings modelspec declares (qwen-3.5 / -3.6-plus).
	// Different ids from the dotted rows above, same family ceiling.
	"qwen-3.5":      131072,
	"qwen-3.6-plus": 131072,

	// Doubao: the tier page records 128000 for the turbo entry.
	"doubao-seed-2-1-pro":   128000,
	"doubao-seed-2-1-turbo": 128000,
	// BP-359: the dotted spelling and the code entry modelspec declares.
	"doubao-seed-2.1-pro": 128000,
	"doubao-seed-code":    131072,

	// MiniMax M3: 512000 on the vendor-aligned entries (aihubmix, boundless,
	// kenari, llmgateway, volcengine-coding-plan).
	"minimax-m3":   512000,
	"minimax-m2.7": 512000,
	// BP-359: declared in modelspec as 512000 (same family), recorded here so
	// ClampOutput can enforce it.
	"minimax-m3.1-flash": 512000,

	// BP-359: mimo rows declared in modelspec but never clamped.
	"mimo-v2.6-flash": 131072,
	"mimo-v2.6-pro":   131072,

	// Google: Gemini's output ceiling is much higher than the CN models.
	// The retired 3.8 band was removed together with its route (antigravity's
	// live band is gemini-4-hydrogen now): an entry here claims a ceiling for a
	// model, and when no route can reach that model the entry is just dead
	// weight. gemini-3.5-flash stays — it is still a live fallback tier in the
	// driver's own lists.
	"gemini-3.5-flash":         65536,
	"gemini-claude-sonnet-4-6": 64000,
	"gemini-claude-opus-4-6":   64000,
	// BP-359: the models that were routed but had no ceiling here, so a client
	// asking for more than the model can emit was sent upstream unclamped. The
	// -thinking variant is the same Claude family as the row above; the
	// hydrogen figure is modelspec.go's own (it mirrors the Gemini 3.x Google
	// entry); hy4 follows the CN pools' 131072.
	"gemini-4-hydrogen":               65536,
	"gemini-4-hydrogen-api":           65536,
	"gemini-claude-opus-4-6-thinking": 64000,
	"hy4":                             131072,
	"hy4-flash":                       131072,
	"qwen4-max":                       131072,
	"qwen4-max-preview":               131072, // retired preview spelling; kept as alias

	// Anthropic models served through the workbuddy /v1/messages lane, keyed by
	// the bare upstream id the driver sends there (BP-285). Same family as the
	// gemini- prefixed entries above — the antigravity copies carry the vendor
	// prefix, these do not, and the messages lane asks about the bare name.
	"claude-sonnet-4-6": 64000,
	"claude-opus-4-6":   64000,
	"claude-opus-5.5":   64000,
}

// outputLimits is DERIVED from modelSpecs at init, with outputLimitOverrides
// filling any name that does not resolve to a spec row. This is the lookup the
// clamp actually uses; the numbers are edited in modelspec.go only.
var outputLimits = map[string]int{}

func init() {
	for id, spec := range modelSpecs {
		if spec.MaxOutput > 0 {
			outputLimits[id] = spec.MaxOutput
		}
	}
	for native, canonical := range modelAliases {
		if spec, ok := modelSpecs[canonical]; ok && spec.MaxOutput > 0 {
			outputLimits[native] = spec.MaxOutput
		}
	}
	for id, limit := range outputLimitOverrides {
		if _, ok := outputLimits[id]; !ok {
			outputLimits[id] = limit
		}
	}
}

// OutputLimit returns the model's maximum output tokens. ok=false when the
// ceiling is unknown — callers must then leave the request alone.
func OutputLimit(model string) (int, bool) {
	n, ok := outputLimits[strings.ToLower(strings.TrimSpace(model))]
	return n, ok
}

// ClampOutput caps maxTokens at the model's ceiling. It returns the value to
// send and whether it changed. model is tried first; canonical is the fallback
// (the router knows both names, the driver only one).
func ClampOutput(maxTokens int, model, canonical string) (int, bool) {
	if maxTokens <= 0 {
		return maxTokens, false // unset / unlimited: nothing to clamp
	}
	limit, ok := OutputLimit(model)
	if !ok {
		limit, ok = OutputLimit(canonical)
	}
	if !ok || maxTokens <= limit {
		return maxTokens, false
	}
	return limit, true
}

// minTokenFloor matches the wording several upstreams use when max_tokens is
// below their minimum. The number is captured so the request can be repaired
// instead of failing the turn.
//
//	"max_tokens: 1 is less than the minimum of 16"
//	"max_tokens must be greater than or equal to 16"
//	"max_tokens 参数必须大于等于 16"
//
// Escaped JSON (">" as "\u003e") is normalised before matching.
var minTokenFloor = regexp.MustCompile(
	`(?i)max[_ ]?(?:output[_ ]?|completion[_ ]?)?tokens?[^0-9]{0,40}?(?:at least|minimum of|greater than or equal to|must be >|>=|大于等于|至少)\s*[:：]?\s*(\d{1,6})`,
)

// alsoFloor catches the "is less than the minimum of N" ordering, where the
// number trails the phrase rather than following it.
var alsoFloor = regexp.MustCompile(
	`(?i)less than the minimum of\s*(\d{1,6})|小于最小值\s*[:：]?\s*(\d{1,6})|minimum is\s*(\d{1,6})`,
)

// FloorFromMessage extracts the minimum output-token count an upstream demands,
// from a 400 body. Returns 0 when the text carries no such number.
//
// A value above 4096 is rejected: real minimums are small (1/16/32), and a
// large number in an unrelated 400 message would otherwise cause a request to
// be silently inflated.
func FloorFromMessage(body string) int {
	if body == "" {
		return 0
	}
	text := strings.ReplaceAll(body, `\u003e`, ">")
	text = strings.ReplaceAll(text, `\u003c`, "<")
	for _, re := range []*regexp.Regexp{minTokenFloor, alsoFloor} {
		m := re.FindStringSubmatch(text)
		if m == nil {
			continue
		}
		for _, g := range m[1:] {
			if g == "" {
				continue
			}
			n, err := strconv.Atoi(g)
			if err != nil || n <= 0 || n > 4096 {
				continue
			}
			return n
		}
	}
	return 0
}

// --- learned output ceilings (BP-129) ----------------------------------------

// maxTokensCeilingRe matches the wording upstreams use when max_tokens exceeds
// their per-model maximum — the mirror image of the floor wording above.
// Evidence: Qoder answers 400 "Range of max_tokens should be [1, N]" with no
// catalog field disclosing N (qoderhub #100/#101, learned-and-clamped there
// since 2026-10-25).
var maxTokensCeilingRe = regexp.MustCompile(
	`(?i)range of max[_ ]?(?:output[_ ]?|completion[_ ]?)?tokens?\s*(?:should be|is|must be)?[^\[]{0,20}\[\s*1\s*,\s*(\d{1,9})\s*\]`,
)

// CeilingFromMessage extracts the per-model maximum output-token count a 400
// body states, or 0 when none. Sanity band: real ceilings are ≥ 1024 (a
// smaller number would be a floor wearing a ceiling's clothes) and ≤ 10M.
func CeilingFromMessage(body string) int {
	if body == "" {
		return 0
	}
	m := maxTokensCeilingRe.FindStringSubmatch(body)
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 1024 || n > 10_000_000 {
		return 0
	}
	return n
}

// learnedCeilings remembers (channel, model) → max an upstream stated in a
// 400, so later requests clamp upfront instead of failing once per turn.
// In-process only: after a restart the first over-limit request re-learns
// with one repaired retry, which is cheap. An entry expires after 7 days —
// upstreams do raise limits.
var learnedCeilings sync.Map // key string → learnedCeiling

type learnedCeiling struct {
	cap   int
	until time.Time
}

const learnedCeilingTTL = 7 * 24 * time.Hour

func ceilingKey(channel, model string) string {
	return channel + "" + strings.ToLower(strings.TrimSpace(model))
}

// LearnOutputCeiling records an upstream-stated ceiling.
func LearnOutputCeiling(channel, model string, cap int) {
	if cap <= 0 || model == "" {
		return
	}
	learnedCeilings.Store(ceilingKey(channel, model), learnedCeiling{cap: cap, until: time.Now().Add(learnedCeilingTTL)})
}

// --- BP-295: effort-aware output floor ----------------------------------------
//
// WorkBuddy settles thinking and answer tokens against the SAME max_tokens
// (misakano 2b9b773, production-measured 2026-11-08 on cn:deepseek-v4.1-flash:
// effort=high + max_tokens=2048 → total=4096, thinking eats 2048, the answer
// dies mid-sentence at finish=length; effort=max thinking swings 7612~37110 on
// the same prompt). A client that names a thinking gear but a smaller budget
// gets its answer stolen by thinking — a combination error only the gateway
// can fix. Raising the budget to the tier floor fixes the shape: the floor is
// a CAP, not a target — the model still stops when the answer is done, so the
// raise neither lengthens the answer nor bills more by itself.

var minBudgetByEffort = map[string]int{
	"minimal": 4096,
	"low":     4096,
	"medium":  6144,
	"high":    8192,
	"xhigh":   12288,
	"max":     16384,
}

// minBudgetProbe: at or below this the budget is a liveness probe
// (max_tokens=1 "Reply with OK.") — raising it would slow probes for no
// answer-quality gain. Mirrors minStarvedBudget in the gateway.
const minBudgetProbe = 16

// MinOutputBudget returns the effort tier's floor, capped by the catalog
// ceiling for the model. ok=false when the gear is unknown — callers must not
// guess a floor for a gear the upstream never confirmed.
func MinOutputBudget(effort, model, canonical string) (int, bool) {
	base, ok := minBudgetByEffort[strings.ToLower(strings.TrimSpace(effort))]
	if !ok {
		return 0, false
	}
	if limit, known := OutputLimit(model); known && limit > 0 && base > limit {
		base = limit
	} else if limit, known := OutputLimit(canonical); known && limit > 0 && base > limit {
		base = limit
	}
	return base, true
}

// RaiseMinOutputBudget lifts an explicit client budget to the effort floor.
// changed=true carries the raised value the caller must send instead.
// Budgets below minBudgetProbe are probes and stay untouched; an unknown gear
// never raises.
func RaiseMinOutputBudget(maxTokens int, effort, model, canonical string) (int, bool) {
	if maxTokens < minBudgetProbe {
		return maxTokens, false
	}
	floor, ok := MinOutputBudget(effort, model, canonical)
	if !ok || maxTokens >= floor {
		return maxTokens, false
	}
	return floor, true
}

// LearnedOutputCeiling returns a still-fresh learned ceiling, or 0.
func LearnedOutputCeiling(channel, model string) int {
	v, ok := learnedCeilings.Load(ceilingKey(channel, model))
	if !ok {
		return 0
	}
	lc := v.(learnedCeiling)
	if time.Now().After(lc.until) {
		learnedCeilings.Delete(ceilingKey(channel, model))
		return 0
	}
	return lc.cap
}
