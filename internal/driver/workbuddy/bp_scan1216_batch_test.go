// 2026-12-16 上游巡检 P2 批（WorkBuddy 侧）：
//   - P2-8  11-128「请求被拦截，请重新发送」同号同 body 有界重发（≤2 次）
//   - P2-11 abort/aborted/network_error 视为失败回合（并 drain 尾部 usage）
//   - P2-12 14401「媒体模型本域无路由」→ ClassNotFound（不罚号）
//   - P2-13 指纹/版本与 billing 头族
package workbuddy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"bargainproxy/internal/driver"
	"bargainproxy/internal/ir"
	"bargainproxy/internal/uperr"
)

const advisoryBodyJSON = `{"code":"11-128","msg":"request illegal","displayMsg":{"zh":"请求被拦截，请重新发送"}}`

func TestScan1216AdvisoryBlockResendsSameAccountSuccess(t *testing.T) {
	old := advisoryResendBase
	advisoryResendBase = time.Millisecond
	t.Cleanup(func() { advisoryResendBase = old })

	var calls int32
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		b, _ := json.Marshal(m)
		bodies = append(bodies, string(b))
		if n <= 2 {
			w.WriteHeader(400)
			fmt.Fprint(w, advisoryBodyJSON)
			return
		}
		fmt.Fprintln(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`)
		fmt.Fprintln(w, `data: [DONE]`)
	}))
	defer srv.Close()

	d := testDriver(srv.URL)
	req := &ir.ChatRequest{Model: "glm-5.3", Messages: []ir.Message{{Role: ir.RoleUser, Content: []ir.ContentPart{{Kind: "text", Text: "hi"}}}}}
	if _, err := d.Stream(context.Background(), driver.ChatCall{Account: testAccount(), UpstreamModel: "glm-5.3", Request: req}, func(ir.StreamEvent) error { return nil }); err != nil {
		t.Fatalf("stream after advisory resends: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("calls = %d, want 3 (initial + 2 same-body resends)", got)
	}
	if len(bodies) == 3 && bodies[0] != bodies[2] {
		t.Fatalf("resend must carry the SAME body\n0=%s\n2=%s", bodies[0], bodies[2])
	}
}

func TestScan1216AdvisoryBlockExhaustedIsRequestLevel(t *testing.T) {
	old := advisoryResendBase
	advisoryResendBase = time.Millisecond
	t.Cleanup(func() { advisoryResendBase = old })

	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(400)
		fmt.Fprint(w, advisoryBodyJSON)
	}))
	defer srv.Close()

	d := testDriver(srv.URL)
	req := &ir.ChatRequest{Model: "glm-5.3", Messages: []ir.Message{{Role: ir.RoleUser, Content: []ir.ContentPart{{Kind: "text", Text: "hi"}}}}}
	_, err := d.Stream(context.Background(), driver.ChatCall{Account: testAccount(), UpstreamModel: "glm-5.3", Request: req}, func(ir.StreamEvent) error { return nil })
	ue, ok := uperr.As(err)
	if err == nil || !ok {
		t.Fatalf("err = %v", err)
	}
	if ue.Class != uperr.ClassBadRequest || ue.Code != "11-128" || !strings.Contains(ue.Message, "11-128") {
		t.Fatalf("exhausted advisory must stay a request-level 11-128: %+v", ue)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("calls = %d, want 3 (1 + 2 resends)", got)
	}
}

func TestScan1216AdvisoryBlockExcludesContentAndOld11128(t *testing.T) {
	if isAdvisoryBlock(`{"code":11128,"msg":"blocked by security policy"}`) {
		t.Fatal("a content-safety refusal must never be treated as advisory")
	}
	if isAdvisoryBlock(`{"code":11128,"msg":"Illegal API invocation from an unapproved channel"}`) {
		t.Fatal("the unapproved-channel 11128 keeps its own prompt rewrite ladder")
	}
	if !isAdvisoryBlock(advisoryBodyJSON) {
		t.Fatal("11-128 request illegal must be advisory")
	}
	if !isAdvisoryBlock("Daily allowance... please send it again") {
		t.Fatal("the 'send it again' wording is advisory")
	}
}

func TestScan1216FinishAbortIsFailedTurn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	d := testDriver(srv.URL)
	sse := "data: {\"choices\":[{\"delta\":{\"content\":\"part\"},\"finish_reason\":\"abort\"}]}\n" +
		"data: {\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4}}\n" +
		"data: [DONE]\n"
	_, err := d.parseStream(context.Background(), strings.NewReader(sse), driver.ChatCall{
		Account: testAccount(), UpstreamModel: "glm-5.3",
		Request: &ir.ChatRequest{Model: "glm-5.3", Messages: []ir.Message{{Role: ir.RoleUser, Content: []ir.ContentPart{{Kind: "text", Text: "hi"}}}}},
	}, func(ir.StreamEvent) error { return nil })
	ue, ok := uperr.As(err)
	if err == nil || !ok || ue.Class != uperr.ClassTransport {
		t.Fatalf("finish_reason=abort must fail the leg, got err=%v", err)
	}
	if !strings.Contains(ue.Message, "finish_reason") {
		t.Fatalf("message should name the failed finish: %q", ue.Message)
	}
}

func TestScan1216MediaRouteMissing14401IsNotFound(t *testing.T) {
	e := classifyBusiness(14401, "Create image failed with error: Image model [hunyuan-image-alpha] route config not found", "")
	if e.Class != uperr.ClassNotFound || e.Code != "14401" {
		t.Fatalf("14401 = class %s code %q, want not_found / 14401", e.Class, e.Code)
	}
	if uperr.Rotatable(e.Class) {
		t.Fatal("14401 is identity-independent and must not rotate accounts")
	}
}

func TestScan1216DesktopFingerprintAndBillingHeaders(t *testing.T) {
	var gotHeader http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Clone()
		fmt.Fprint(w, `{"code":0}`)
	}))
	defer srv.Close()
	d := testDriver(srv.URL)

	cn := &Creds{AccessToken: "tok", UID: "u-1"}
	if _, err := d.billingCall(context.Background(), cn, "/v2/billing/meter/daily-checkin", map[string]any{}, 0); err != nil {
		t.Fatal(err)
	}
	if ua := gotHeader.Get("User-Agent"); !strings.Contains(ua, "WorkBuddy/"+clientVersionCN) || !strings.Contains(ua, "Chrome/") {
		t.Fatalf("CN checkin UA = %q, want the desktop Chromium UA", ua)
	}
	if gotHeader.Get("X-Domain") != "www.workbuddy.cn" || gotHeader.Get("X-Product") != "SaaS" ||
		gotHeader.Get("X-User-Id") != "u-1" || len(gotHeader.Get("X-Request-ID")) != 32 {
		t.Fatalf("billing headers = %v", gotHeader)
	}

	// Non-checkin billing path keeps the axios UA.
	if _, err := d.billingCall(context.Background(), cn, "/v2/billing/meter/get-user-resource", map[string]any{}, 0); err != nil {
		t.Fatal(err)
	}
	if ua := gotHeader.Get("User-Agent"); ua != "axios/1.16.1" {
		t.Fatalf("non-checkin billing UA = %q", ua)
	}

	// Global check-in wears axios and the global domain; a key account has no X-Domain.
	gl := &Creds{AccessToken: "tok", UID: "u-2", Realm: "global"}
	if _, err := d.billingCall(context.Background(), gl, "/v2/billing/meter/daily-checkin", map[string]any{}, 0); err != nil {
		t.Fatal(err)
	}
	if gotHeader.Get("X-Domain") != "www.workbuddy.ai" || !strings.HasPrefix(gotHeader.Get("User-Agent"), "axios/") {
		t.Fatalf("global billing headers: domain=%q ua=%q", gotHeader.Get("X-Domain"), gotHeader.Get("User-Agent"))
	}
	key := &Creds{AccessToken: "tok", UID: "u-3", APIKey: "ck_x"}
	if _, err := d.billingCall(context.Background(), key, "/v2/billing/meter/daily-checkin", map[string]any{}, 0); err != nil {
		t.Fatal(err)
	}
	if v := gotHeader.Get("X-Domain"); v != "" {
		t.Fatalf("API key billing call must not send X-Domain, got %q", v)
	}

	cnFP := desktopFingerprint(cn)
	if cnFP["ideVersion"] != "5.13.1" || cnFP["extVersion"] != "5.13.1" || cnFP["commit"] != desktopCommitCN || cnFP["releaseDate"] != desktopReleaseDateCN {
		t.Fatalf("CN report fingerprint = %v", cnFP)
	}
	glFP := desktopFingerprint(gl)
	if glFP["ideVersion"] != "5.12.5" || glFP["extVersion"] != "5.12.5" || glFP["commit"] != desktopCommitGlobal || glFP["releaseDate"] != desktopReleaseDateGlobal {
		t.Fatalf("global report fingerprint = %v", glFP)
	}
	if desktopUA != "WorkBuddy/5.13.1 WorkBuddy/5.13.1 CLI/2.185.0" || desktopUAGlobal != "workbuddy-ai/5.12.5 workbuddy-ai/5.12.5 CLI/2.181.0" {
		t.Fatalf("UA constants = %q / %q", desktopUA, desktopUAGlobal)
	}
}
