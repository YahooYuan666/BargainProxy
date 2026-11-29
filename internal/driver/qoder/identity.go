// BP-354 (magpie-community/plugins de308730 + 1e4844b3): two identity lines in
// a SYSTEM prompt make Qoder refuse the request — neither is about the model,
// the payload size or the tools, so nothing else in the request can fix it.
//
// # 1. Claude Code's identity line → 400 "Cannot find model"
//
// Qoder answers a system prompt holding Claude Code's first line,
// "You are Claude Code, Anthropic's official CLI for Claude.", with 400
// "Cannot find model" — on ANY model (ByFanX on X, tweet 2125095548424511906;
// plugins 0.2.72). The same request with only that line swapped for the Claude
// Agent SDK's form ("You are a Claude agent, built on Anthropic's Claude Agent
// SDK.") goes through. Claude Code's other variant — the same sentence with
// ", running within the Claude Agent SDK." — is swapped the same way.
//
// # 2. DeepSeek Harness's opener → a queue that never moves
//
// A system prompt holding "You are an AI agent powered by DeepSeek Harness."
// puts the request in Qoder CN's 10605 queue with nothing ahead of it and
// keepalives until the agent gives up (plugins#1517, #1220). lirenQa1 bisected
// it on a captured body replayed three times per variant: the flip sits on
// exactly those 48 characters — one character shorter, a neutral line or no
// line at all is answered at once, while tools, size (9K to 2.7MB),
// max_completion_tokens, message count and the session header changed nothing.
// A comma before "powered by" says the same thing and passes.
//
// # 3. Another agent's name before a comma → the same never-moving queue
//
// BP-363 (plugins 0.2.79 577aedc9d3 / 0.2.81 39bc3afe58 + qoder2api-hub
// c3bb164d01's single-variable A/B): "You are ZCode, an interactive agent"
// (every ZCode request) and "You are Codex, based on GPT-5." wait in the same
// 10605/p2 queue at every resend, while the same words as two sentences are
// answered at once. The detector is a literal, case-sensitive brand check —
// `You are <Brand>,` with the comma tight and `powered by <Brand>.` with the
// period tight; a space before the punctuation, lowercase, and user messages
// all pass. Kimi Code Desktop's opener ("You are Kimi Code, an interactive
// general AI agent running on a user's computer.") queues its Kimi K3.1 Pro
// calls the same way. Qoder's own names (Qoder/Lingma/QwenWork) are exempt.
//
// # Scope
//
// Only the SYSTEM text Qoder is sent is rewritten. The user's own messages,
// tool results and everything else go as written — a client's own words are
// not ours to edit, and a user quoting either sentence must reach the model
// verbatim.
package qoder

import (
	"regexp"
	"strings"
)

// claudeCodeLine matches Claude Code's identity sentence whatever its white
// space, plus the SDK variant that appends ", running within the Claude Agent
// SDK." (plugins de308730's CLAUDE_CODE_LINE).
var claudeCodeLine = regexp.MustCompile(`You\s+are\s+Claude\s+Code,\s+Anthropic's\s+official\s+CLI\s+for\s+Claude(?:,\s+running\s+within\s+the\s+Claude\s+Agent\s+SDK)?\.`)

// agentSDKLine is the sentence that passes Qoder.
const agentSDKLine = "You are a Claude agent, built on Anthropic's Claude Agent SDK."

// harnessOpener matches the "You are … agent/assistant <verb> by/on/in …"
// opener family. The match must be the line WHOLE, as WorkBuddy's own OPENERS
// is, so a comma before the verb is all that separates a queued request from
// an answered one (plugins 1e4844b3's HARNESS_OPENER).
var harnessOpener = regexp.MustCompile(`(?i)(\bYou are (?:an?|the)\s[^\n.,]{0,60}?\b(?:agent|assistant))\s+(powered by|running on|running in|built on|based on)\b`)

// agentNamedRe matches another agent's name before a comma and a describing
// phrase — "You are ZCode, an interactive agent", "You are Codex, based on
// GPT-5." (BP-363, plugins 0.2.79 577aedc9d3): Qoder CN parks that shape in
// the same never-moving 10605 queue, while the same words as two sentences
// are answered at once. The name is one to three capitalized words; the
// phrase must open with a describing word (upstream's lookahead list). RE2
// has no negative lookahead, so upstream's own-name exemption (Qoder,
// Lingma, QwenWork) is a set checked per match in nameAlone, and the
// describing word is consumed and re-emitted.
var agentNamedRe = regexp.MustCompile(`\bYou are ([A-Z][\w.+-]*(?:[ \t][A-Z][\w.+-]*){0,2}),[ \t]*((?:an?|the|based|built|powered|running|made|created|developed|trained)\b)`)

// ownAgentNames are Qoder's own product names — the detector's operator
// spares them, and a rewrite that mangled the official clients' names would
// break the very shape the gateway must not touch.
var ownAgentNames = map[string]bool{"Qoder": true, "Lingma": true, "QwenWork": true}

// kimiCodeOpener matches Kimi Code's identity line ONLY at a line's start
// (BP-363, plugins 0.2.81 39bc3afe58): Kimi Code Desktop's opener queues the
// same request family. "The Kimi Code desktop app …" is later prose, not the
// identity; "You are not Kimi Code." does not open with Kimi.
var kimiCodeOpener = regexp.MustCompile(`(?i)(^|\n)([ \t]*)You\s+are\s+Kimi(?:\s+Code)?\b`)

// asAgentSDK swaps Claude Code's identity sentence for the Agent SDK's.
// Idempotent: the replacement text does not match the pattern again.
func asAgentSDK(text string) string {
	return claudeCodeLine.ReplaceAllString(text, agentSDKLine)
}

// harnessComma puts a comma before the harness verb, keeping the name and the
// meaning. Idempotent: once the comma is there the pattern no longer matches.
func harnessComma(text string) string {
	return harnessOpener.ReplaceAllString(text, "$1, $2")
}

// nameAlone splits "You are <Name>, <phrase>" into two sentences — the shape
// Qoder answers. Once split there is no name-before-comma left, so the
// rewrite is idempotent; a describing word after the comma is consumed and
// re-emitted by the replacement ("You are $1. You are $2").
func nameAlone(text string) string {
	return agentNamedRe.ReplaceAllStringFunc(text, func(m string) string {
		sub := agentNamedRe.FindStringSubmatch(m)
		if sub == nil {
			return m
		}
		first := sub[1]
		if i := strings.IndexAny(first, " \t"); i >= 0 {
			first = first[:i]
		}
		if ownAgentNames[first] {
			return m
		}
		return "You are " + sub[1] + ". You are " + sub[2]
	})
}

// neutralKimi swaps Kimi Code's opener for a neutral one, keeping the rest of
// the line. Idempotent: the replacement no longer opens with Kimi.
func neutralKimi(text string) string {
	// ${1}${2}: Go's expansion reads "$2You" as the (invalid) group name
	// "2You" and expands it to nothing — brace the number.
	return kimiCodeOpener.ReplaceAllString(text, "${1}${2}You are a coding agent")
}

// sanitizeSystemText applies the rewrite family to one system/developer
// message, innermost first (plugins 0.2.81's order): the Kimi opener, Claude
// Code's sentence, the harness verb, and finally the generic name split.
func sanitizeSystemText(text string) string {
	if text == "" {
		return text
	}
	return nameAlone(harnessComma(asAgentSDK(neutralKimi(text))))
}

// isSystemRole reports whether a converted message is one Qoder treats as the
// system prompt. `developer` arrives here already folded to `system`
// (convertIncomingMessage), but both are accepted so a future path cannot
// silently skip the rewrite.
func isSystemRole(role string) bool {
	return strings.EqualFold(role, "system") || strings.EqualFold(role, "developer")
}
