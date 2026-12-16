package zcode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"bargainproxy/internal/driver"
	"bargainproxy/internal/ir"
	"bargainproxy/internal/uperr"
)

// BP-361 (plugins/zcode 0.1.74 46ba1e4eb4): zcode.z.ai gates by app_version.
// A client version it will not serve gets HTTP 200 + {"code":0,"msg":"",
// "logid":"…"} — no error, no content, no frames. The old code filed that as a
// transport fault (three account attempts against a refusal no account can
// answer) or, pre-BP-254, as a stream that ended without a stop reason.

const emptyEnvelope = `{"code":0,"msg":"","logid":"20261127172322c360cb19f4fd74daf8fd"}`

func TestRefusedEnvelope(t *testing.T) {
	yes := []string{
		emptyEnvelope,
		`{"code":"0","msg":""}`,   // string form of zero reads as refused too
		`{"code":0}`,              // msg absent
		`  {"code":0,"msg":""}  `, // surrounding whitespace
	}
	for _, body := range yes {
		if !refusedEnvelope([]byte(body)) {
			t.Fatalf("refusedEnvelope(%s) = false, want true", body)
		}
	}
	no := []string{
		`{"code":0,"msg":"","data":{"models":[]}}`, // a reply carries something
		`{"code":0,"msg":"pending"}`,               // a non-empty msg is an answer
		`{"code":1005,"msg":"exceed quota limit"}`, // business error, not the gate
		`{"code":1,"msg":""}`,                      // non-zero code
		`{"msg":""}`,                               // code absent → "" ≠ "0"
		`not json at all`,
		``,
		`{"code":0,"msg":"","junk":"` + strings.Repeat("x", 1200) + `"}`, // >1024B: an answer, however odd
	}
	for _, body := range no {
		if refusedEnvelope([]byte(body)) {
			t.Fatalf("refusedEnvelope(%s) = true, want false", body)
		}
	}
}

func TestDefaultAppVersionRaisedForGate(t *testing.T) {
	// The gate rolled on 2026-11-29 (1.0.7→4.0.0) and rolled AGAIN on
	// 2026-12-16: zcode.z.ai now answers 4.0.0 with the empty
	// {"code":0,"msg":"","logid":...} envelope, and the upstream client pin
	// moved to 4.2.0 (plugins ad35e2b4 / zai-org/ZCode 82a618d4).
	if defaultAppVersion != "4.2.0" {
		t.Fatalf("defaultAppVersion = %q, want 4.2.0 (2026-12-16 version gate)", defaultAppVersion)
	}
}

func TestNonStreamEmptyEnvelopeIsVersionRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, emptyEnvelope)
	}))
	defer srv.Close()

	d := testDriver(srv.URL)
	call := driver.ChatCall{Account: testAccount(), UpstreamModel: "glm-5.3-flash",
		Request: probeRequest("glm-5.3-flash")}
	_, err := d.Stream(context.Background(), call, func(ir.StreamEvent) error { return nil })
	if err == nil {
		t.Fatal("an empty envelope must not be reported as success")
	}
	ue, ok := uperr.As(err)
	if !ok {
		t.Fatalf("want *uperr.Error, got %T: %v", err, err)
	}
	// Request-scoped: no account rests for a version refusal, and re-asking on
	// other accounts of the same channel is pointless but harmless.
	if ue.Class != uperr.ClassBadRequest {
		t.Fatalf("class=%v for a version refusal, want request-scoped ClassBadRequest: %s", ue.Class, ue.Message)
	}
	if !strings.Contains(ue.Message, "app_version") {
		t.Fatalf("message must name the version gate: %q", ue.Message)
	}
}

func TestStreamShapedEmptyEnvelopeIsVersionRefused(t *testing.T) {
	// The gate also answers under an event-stream content-type with the bare
	// envelope and no frames — the "stream ended without message_stop" shape.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, emptyEnvelope)
	}))
	defer srv.Close()

	d := testDriver(srv.URL)
	call := driver.ChatCall{Account: testAccount(), UpstreamModel: "glm-5.3-flash",
		Request: probeRequest("glm-5.3-flash")}
	_, err := d.Stream(context.Background(), call, func(ir.StreamEvent) error { return nil })
	if err == nil {
		t.Fatal("an envelope wearing event-stream must not be reported as success")
	}
	ue, ok := uperr.As(err)
	if !ok {
		t.Fatalf("want *uperr.Error, got %T: %v", err, err)
	}
	if ue.Class != uperr.ClassBadRequest {
		t.Fatalf("class=%v, want ClassBadRequest: %s", ue.Class, ue.Message)
	}
}

// BP-367 (magpie 91dfeb071f): system messages after the opening run must NOT
// be folded into the system prompt — that rewrites the prompt-cache prefix on
// every turn. They travel as user turns, verbatim.
func TestLateSystemStaysOutOfSystemPrompt(t *testing.T) {
	d := testDriver("")
	acc := testAccount()
	creds, err := ParseCreds(acc.CredsJSON)
	if err != nil {
		t.Fatalf("creds: %v", err)
	}
	call := driver.ChatCall{Account: acc, UpstreamModel: "glm-5.3-flash",
		Request: &ir.ChatRequest{
			Model:  "glm-5.3-flash",
			Stream: true,
			Messages: []ir.Message{
				{Role: ir.RoleSystem, Content: []ir.ContentPart{{Kind: "text", Text: "opening system"}}},
				{Role: ir.RoleUser, Content: []ir.ContentPart{{Kind: "text", Text: "hi"}}},
				{Role: ir.RoleSystem, Content: []ir.ContentPart{{Kind: "text", Text: "<system-reminder>turn 2 state</system-reminder>"}}},
				{Role: ir.RoleAssistant, Content: []ir.ContentPart{{Kind: "text", Text: "hello"}}},
				{Role: ir.RoleSystem, Content: []ir.ContentPart{{Kind: "text", Text: "<system-reminder>turn 3 state</system-reminder>"}}},
				{Role: ir.RoleUser, Content: []ir.ContentPart{{Kind: "text", Text: "go on"}}},
			},
		}}
	wire, _, _, err := d.normalizeBody(call, creds, false)
	if err != nil {
		t.Fatalf("normalizeBody: %v", err)
	}
	var doc struct {
		System   []map[string]any `json:"system"`
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(wire, &doc); err != nil {
		t.Fatalf("wire body: %v", err)
	}
	joined := ""
	for _, b := range doc.System {
		if s, _ := b["text"].(string); s != "" {
			joined += s + "\n"
		}
	}
	if strings.Contains(joined, "system-reminder") {
		t.Fatalf("late system leaked into the system prompt (cache prefix rewritten every turn): %q", joined)
	}
	if !strings.Contains(joined, "opening system") {
		t.Fatalf("opening system missing from the system prompt: %q", joined)
	}
	found := 0
	for _, m := range doc.Messages {
		if m.Role == "user" && strings.Contains(string(m.Content), "system-reminder") {
			found++
		}
	}
	if found != 2 {
		t.Fatalf("late system reminders as user turns = %d, want 2 (verbatim, in order)", found)
	}
}

// BP-373 (sub2api 5b2498bac9): an output count carried by message_start must
// reach the response even when message_delta never arrives (stream ends after
// message_stop with no final usage frame) — the observed count is not dropped.
func TestMessageStartOutputTokensSurviveMissingDelta(t *testing.T) {
	body := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":7}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	d := testDriver("")
	call := driver.ChatCall{Account: testAccount(), UpstreamModel: "glm-5.3-flash",
		Request: probeRequest("glm-5.3-flash")}
	resp, err := d.parseAnthropicSSE(context.Background(), strings.NewReader(body), call, func(ir.StreamEvent) error { return nil })
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if resp.Usage.OutputTokens != 7 {
		t.Fatalf("output_tokens = %d, want 7 (message_start's observed count is not dropped)", resp.Usage.OutputTokens)
	}
}

func TestMessageStartOutputTokensWithDeltaOverwrite(t *testing.T) {
	body := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"usage":{"input_tokens":10,"output_tokens":7}}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"hi"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","usage":{"output_tokens":42}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	d := testDriver("")
	call := driver.ChatCall{Account: testAccount(), UpstreamModel: "glm-5.3-flash",
		Request: probeRequest("glm-5.3-flash")}
	resp, err := d.parseAnthropicSSE(context.Background(), strings.NewReader(body), call, func(ir.StreamEvent) error { return nil })
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if resp.Usage.OutputTokens != 42 {
		t.Fatalf("output_tokens = %d, want 42 (message_delta is cumulative and overwrites)", resp.Usage.OutputTokens)
	}
}
