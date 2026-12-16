// 2026-12-16 上游巡检 P2-4（plugins ff2bff3a #2513）：Trae 边缘 502/503/504、
// 首事件前传输失败/静默超时 → 同号同 body（同 session_id）有界重试 ≤2 次
// （400ms/1200ms + 抖动）；已写出首事件绝不重试。另有 P2-11 的异常 finish。
package trae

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
	"bargainproxy/internal/model"
	"bargainproxy/internal/uperr"
)

func fastTraeAsks(t *testing.T) {
	t.Helper()
	old := traeAskWaits
	traeAskWaits = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { traeAskWaits = old })
}

func traeAskAccount() (*model.Account, *ir.ChatRequest) {
	creds, _ := json.Marshal(map[string]any{"access_token": "jwt", "uid": "u1",
		"device_id": "1234567890123456", "machine_id": strings.Repeat("a", 64)})
	return &model.Account{ID: "trae:u1", CredsJSON: creds}, &ir.ChatRequest{
		Model: "glm-5.3", SessionKey: "conv-1",
		Messages: []ir.Message{{Role: ir.RoleUser, Content: []ir.ContentPart{{Kind: "text", Text: "hi"}}}},
	}
}

func TestScan1216TraeRetry502SameBodySameSession(t *testing.T) {
	fastTraeAsks(t)
	var calls int32
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&calls, 1)
		buf := make([]byte, 8192)
		read, _ := r.Body.Read(buf)
		bodies = append(bodies, string(buf[:read]))
		if n <= 2 {
			w.WriteHeader(502)
			fmt.Fprint(w, "bad gateway")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event:output\ndata: {\"response\":\"ok\"}\n\n")
		fmt.Fprint(w, "event:done\ndata: {\"finish_reason\":\"stop\"}\n\n")
	}))
	defer srv.Close()

	d := testDriver(srv.URL, srv.URL)
	acc, req := traeAskAccount()
	resp, err := d.Stream(context.Background(), driver.ChatCall{Account: acc, UpstreamModel: "glm-5.3", Request: req}, func(ir.StreamEvent) error { return nil })
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("calls = %d, want 3 (1 + 2 retries)", got)
	}
	if len(bodies) == 3 && bodies[0] != bodies[2] {
		t.Fatalf("retry body changed:\n0=%s\n2=%s", bodies[0], bodies[2])
	}
	if resp == nil || ir.TextOf(resp.Message.Content) != "ok" {
		t.Fatalf("resp = %+v", resp)
	}
}

func TestScan1216TraeRetryExhaustedKeeps502(t *testing.T) {
	fastTraeAsks(t)
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(503)
		fmt.Fprint(w, "unavailable")
	}))
	defer srv.Close()

	d := testDriver(srv.URL, srv.URL)
	acc, req := traeAskAccount()
	_, err := d.Stream(context.Background(), driver.ChatCall{Account: acc, UpstreamModel: "glm-5.3", Request: req}, func(ir.StreamEvent) error { return nil })
	if err == nil {
		t.Fatal("persistent 503 must fail")
	}
	if got := atomic.LoadInt32(&calls); got != 3 {
		t.Fatalf("calls = %d, want 3 (bounded)", got)
	}
}

// A stream that already emitted its first event is NEVER asked again: the
// partial answer already reached the client.
func TestScan1216TraeNoRetryAfterFirstEvent(t *testing.T) {
	fastTraeAsks(t)
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event:output\ndata: {\"response\":\"hi\"}\n\n")
		// connection ends without a done event (truncated stream)
	}))
	defer srv.Close()

	d := testDriver(srv.URL, srv.URL)
	acc, req := traeAskAccount()
	_, err := d.Stream(context.Background(), driver.ChatCall{Account: acc, UpstreamModel: "glm-5.3", Request: req}, func(ir.StreamEvent) error { return nil })
	if err == nil {
		t.Fatal("truncated stream must fail")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("calls = %d, want 1 (no retry after the first event)", got)
	}
}

// 4xx business refusals are answers, never retried.
func TestScan1216TraeNoRetryOnBusinessRefusal(t *testing.T) {
	fastTraeAsks(t)
	var calls int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		w.WriteHeader(403)
		fmt.Fprint(w, "risk control")
	}))
	defer srv.Close()

	d := testDriver(srv.URL, srv.URL)
	acc, req := traeAskAccount()
	if _, err := d.Stream(context.Background(), driver.ChatCall{Account: acc, UpstreamModel: "glm-5.3", Request: req}, func(ir.StreamEvent) error { return nil }); err == nil {
		t.Fatal("403 must fail")
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("calls = %d, want 1 (403 is not retried)", got)
	}
}

func TestScan1216TraeAbnormalFinishIsFailedTurn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event:output\ndata: {\"response\":\"half\"}\n\n")
		fmt.Fprint(w, "event:done\ndata: {\"finish_reason\":\"network_error\"}\n\n")
		fmt.Fprint(w, "event:token_usage\ndata: {\"completion_tokens\":3,\"prompt_tokens\":2}\n\n")
	}))
	defer srv.Close()

	d := testDriver(srv.URL, srv.URL)
	acc, req := traeAskAccount()
	_, err := d.Stream(context.Background(), driver.ChatCall{Account: acc, UpstreamModel: "glm-5.3", Request: req}, func(ir.StreamEvent) error { return nil })
	ue, ok := uperr.As(err)
	if err == nil || !ok || ue.Class != uperr.ClassTransport {
		t.Fatalf("network_error finish must fail the leg, got %v", err)
	}
	if !strings.Contains(ue.Message, "finish_reason") {
		t.Fatalf("message = %q", ue.Message)
	}
}
