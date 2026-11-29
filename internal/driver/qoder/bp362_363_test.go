package qoder

import (
	"encoding/json"
	"testing"
)

// BP-362 (plugins 0.2.75 cbd075ff26): the gateway speaks as the desktop app
// 0.5.20 — cosy-version 1.1.96-hotfix.8, and the chat body carries that app's
// APP_CHAT fields (is_reply/is_retry, aliyun_user_type "") plus business
// product/version/type. 1.1.69 queued EVERY request of a CN account into the
// 10605 p2 line and never released it.
func TestBodySpeaksAsApp0520(t *testing.T) {
	b := newRequestBody()
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("wire: %v", err)
	}
	if v, _ := doc["is_reply"].(bool); !v {
		t.Fatalf("is_reply = %v, want true (APP_CHAT)", doc["is_reply"])
	}
	if v, _ := doc["is_retry"].(bool); v {
		t.Fatalf("is_retry = %v, want false (APP_CHAT)", doc["is_retry"])
	}
	if v, _ := doc["aliyun_user_type"].(string); v != "" {
		t.Fatalf("aliyun_user_type = %q, want \"\" (the 0.5.20 shape)", v)
	}
	biz, _ := doc["business"].(map[string]any)
	if biz == nil {
		t.Fatal("business missing")
	}
	if v, _ := biz["version"].(string); v != cosyVersion {
		t.Fatalf("business.version = %q, want %q (goes with cosy-version)", v, cosyVersion)
	}
	if v, _ := biz["product"].(string); v != "app" {
		t.Fatalf("business.product = %q, want app", v)
	}
	if v, _ := biz["type"].(string); v != "agent" {
		t.Fatalf("business.type = %q, want agent", v)
	}
	if cosyVersion != "1.1.96-hotfix.8" {
		t.Fatalf("cosyVersion = %q, want the app 0.5.20 runtime", cosyVersion)
	}
}

// BP-362 (qoder2api-hub c3bb164d01's single-variable A/B): serviceAvailable
// false with an explicit queueCount 0 is the disguised refusal — waiting
// never releases it. Absent fields do not refuse.
func TestQueueRefusesService(t *testing.T) {
	yes := []string{
		// the chat envelope's nested message doc, as the stream carries it
		`{"message":"{\"code\":\"10605\",\"isQueued\":true,\"queueType\":\"p1\",\"queueCount\":0,\"serviceAvailable\":false,\"retryAfterSeconds\":30}"}`,
		// the raw nested doc (non-stream classify path)
		`{"code":"10605","isQueued":false,"queueCount":0,"serviceAvailable":false}`,
	}
	for _, body := range yes {
		if !queueRefusesService(body) {
			t.Fatalf("queueRefusesService(%s) = false, want true", body)
		}
	}
	no := []string{
		`{"code":"10605","isQueued":true,"queueType":"p2","queueCount":2,"serviceAvailable":true,"retryAfterSeconds":8}`, // a real queue
		`{"code":"10605","isQueued":true,"queueCount":0,"retryAfterSeconds":30}`,                                          // serviceAvailable unknown
		`{"code":"10605","isQueued":true,"serviceAvailable":false,"retryAfterSeconds":30}`,                                // queueCount unknown
		`{"code":"10605","isQueued":true,"queueCount":3,"serviceAvailable":false,"retryAfterSeconds":30}`,                 // queue says there are people ahead
		`{"code":"1005","msg":"exceed quota limit"}`,
		`not json`,
	}
	for _, body := range no {
		if queueRefusesService(body) {
			t.Fatalf("queueRefusesService(%s) = true, want false", body)
		}
	}
}

// BP-363 (plugins 0.2.79 577aedc9d3): another agent's name before a comma and
// a describing phrase goes as two sentences; Qoder's own names, lowercase
// names, articles and clause commas stay as written.
func TestNameAlone(t *testing.T) {
	for given, want := range map[string]string{
		"You are ZCode, an interactive agent":                                                             "You are ZCode. You are an interactive agent",
		"You are Codex, based on GPT-5.":                                                                  "You are Codex. You are based on GPT-5.",
		"You are Kimi Code, an interactive general AI agent running on a user's computer.":                "You are Kimi Code. You are an interactive general AI agent running on a user's computer.",
		"You are ChatGPT, a large language model trained by OpenAI.":                                      "You are ChatGPT. You are a large language model trained by OpenAI.",
		"Hello. You are ZCode, an interactive, agent":                                                     "Hello. You are ZCode. You are an interactive, agent",
		"You are GPT-5.1, the model behind this gateway":                                                  "You are GPT-5.1. You are the model behind this gateway",
		"You are Some Agent Name, an interactive agent":                                                   "You are Some Agent Name. You are an interactive agent",
	} {
		if got := nameAlone(given); got != want {
			t.Fatalf("nameAlone(%q) = %q, want %q", given, got, want)
		}
	}
	for _, s := range []string{
		"You are ZCode. You are an interactive agent", // already split
		"You are opencode, an interactive agent",      // lowercase name
		"You are a helpful assistant.",                // article, not a name
		"You are an AI agent, powered by DeepSeek Harness.", // harnessComma's shape
		"You are a Claude agent, built on Anthropic's Claude Agent SDK.", // article
		"You are Qoder, an AI coding assistant.",      // own name
		"You are Lingma, an intelligent coding assistant.",
		"You are QwenWork, an agent.",
		"You are Dev, and you answer briefly.", // clause comma, not a description
		"If you are ZCode, an agent, say so.",  // not the sentence opener
	} {
		if got := nameAlone(s); got != s {
			t.Fatalf("nameAlone(%q) = %q, want unchanged", s, got)
		}
	}
	// idempotent
	if got := nameAlone(nameAlone("You are ZCode, an interactive agent")); got != "You are ZCode. You are an interactive agent" {
		t.Fatalf("nameAlone not idempotent: %q", got)
	}
}

// BP-363 (plugins 0.2.81 39bc3afe58): Kimi Code's opener goes neutral at a
// line's start only; later prose mentioning Kimi Code stays as written.
func TestNeutralKimi(t *testing.T) {
	const KIMI = "You are Kimi Code, an interactive general AI agent running on a user's computer."
	const NEUTRAL = "You are a coding agent, an interactive general AI agent running on a user's computer."
	if got := neutralKimi(KIMI); got != NEUTRAL {
		t.Fatalf("neutralKimi(KIMI) = %q", got)
	}
	for given, want := range map[string]string{
		"you are kimi code.":                        "You are a coding agent.",
		"You are Kimi, an interactive general AI agent.": "You are a coding agent, an interactive general AI agent.",
		"You are Kimi Code.\nBe brief.":             "You are a coding agent.\nBe brief.",
		"  You are Kimi Code.  ":                    "  You are a coding agent.  ",
		"\nYou are Kimi Code.":                      "\nYou are a coding agent.",
	} {
		if got := neutralKimi(given); got != want {
			t.Fatalf("neutralKimi(%q) = %q, want %q", given, got, want)
		}
	}
	for _, s := range []string{
		NEUTRAL,
		"The Kimi Code desktop app renders Markdown.",
		"You are not Kimi Code.",
		"Ask Kimi Code.",
	} {
		if got := neutralKimi(s); got != s {
			t.Fatalf("neutralKimi(%q) = %q, want unchanged", s, got)
		}
	}
	if got := neutralKimi(neutralKimi(KIMI)); got != NEUTRAL {
		t.Fatalf("neutralKimi not idempotent: %q", got)
	}
}

// BP-363: the whole family applies to SYSTEM text in order (Kimi opener →
// Claude Code sentence → harness verb → name split), and the composed shapes
// from the upstream tests pass through cleanly.
func TestSanitizeSystemTextFamily(t *testing.T) {
	got := sanitizeSystemText("You are ZCode, an interactive agent\n\nYou are an agent working with the user toward their goals.")
	want := "You are ZCode. You are an interactive agent\n\nYou are an agent working with the user toward their goals."
	if got != want {
		t.Fatalf("sanitizeSystemText = %q, want %q", got, want)
	}
	got = sanitizeSystemText("You are Kimi Code, an interactive general AI agent running on a user's computer.\n\nYour primary goal is to help users with software engineering tasks.")
	// plugins 0.2.81 runs neutralKimi FIRST, so the Kimi opener becomes the
	// neutral line (the 0.2.79 name split never sees it).
	want = "You are a coding agent, an interactive general AI agent running on a user's computer.\n\nYour primary goal is to help users with software engineering tasks."
	if got != want {
		t.Fatalf("sanitizeSystemText = %q, want %q", got, want)
	}
	// user quoting the sentences is not ours to edit — enforced by the caller
	// (sanitizeSystemText is only applied to system/developer roles); the
	// composed neutral openers pass through unchanged.
	for _, s := range []string{
		"You are a coding agent, an interactive general AI agent running on a user's computer.",
		"You are a Claude agent, built on Anthropic's Claude Agent SDK.",
	} {
		if got := sanitizeSystemText(s); got != s {
			t.Fatalf("sanitizeSystemText(%q) = %q, want unchanged", s, got)
		}
	}
}
