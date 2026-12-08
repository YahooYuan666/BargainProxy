// 2026-12-09 上游巡检：WorkBuddy 11166「模型已下线」与 usage.quota 的真实
// 形态（后者来自 logs/gateway.err.log.1 的真实流量样本）。
package workbuddy

import (
	"encoding/json"
	"testing"

	"bargainproxy/internal/uperr"
)

func TestScan1209ModelOffline11166IsNotFound(t *testing.T) {
	msg := "model [gemini-4-hydrogen] is offline since 2026-12-03, please use another model"
	e := classifyBusiness(11166, msg, "gemini-4-hydrogen")
	if e.Class != uperr.ClassNotFound {
		t.Fatalf("class = %s, want not_found (no account penalty)", e.Class)
	}
	if e.Code != "11166" {
		t.Fatalf("code = %q", e.Code)
	}
	if e.Model != "gemini-4-hydrogen" {
		t.Fatalf("model = %q", e.Model)
	}
	if uperr.Rotatable(e.Class) {
		t.Fatal("a retired model must not rotate accounts: every account answers the same")
	}
}

// The frame shape is pinned by real traffic:
//
//	{"model":"hy4flash-free","percent":2,"reset_at":"1796811398","shared_models":[]}
func TestScan1209ParseQuotaFrameRealShape(t *testing.T) {
	raw := json.RawMessage(`{"model":"hy4flash-free","percent":2,"reset_at":"1796811398","shared_models":[]}`)
	q := parseQuotaFrame(raw)
	if q == nil {
		t.Fatal("frame not parsed")
	}
	if q.Model != "hy4flash-free" || q.Percent != 2 || q.ResetAt != 1796811398 {
		t.Fatalf("quota = %+v", q)
	}
}

func TestScan1209ParseQuotaFrameAcceptsNumericReset(t *testing.T) {
	q := parseQuotaFrame(json.RawMessage(`{"model":"glm-5.3","percent":7,"reset_at":1796811398}`))
	if q == nil || q.ResetAt != 1796811398 || q.Percent != 7 {
		t.Fatalf("quota = %+v", q)
	}
}

func TestScan1209ParseQuotaFrameRejectsGarbage(t *testing.T) {
	for _, raw := range []string{`null`, `{}`, `{"percent":1}`, `"str"`} {
		if q := parseQuotaFrame(json.RawMessage(raw)); q != nil {
			t.Fatalf("%s parsed as %+v, want nil", raw, q)
		}
	}
}
