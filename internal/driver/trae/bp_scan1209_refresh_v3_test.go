// 2026-12-09 上游巡检（misakano7545/traework2api-panel 9424822f/9f58994e/
// 0cbc1b62）：Trae 新版换票端点要 DeviceProof，旧端点仍在灰度期共存。
// 这组用例钉死「有设备私钥先走 v3、失败回退旧端点、两条都失败时报 v3 的
// 真因」以及 4011 的限流语义。
package trae

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"bargainproxy/internal/config"
	"bargainproxy/internal/deviceproof"
	"bargainproxy/internal/model"
	"bargainproxy/internal/uperr"
)

// writeStorageWithCredential writes one storage.json whose dc envelope holds
// the credential's PEM, using the codec's own sealing constructor.
func writeStorageWithCredential(t *testing.T, deviceID, pemStr string) string {
	t.Helper()
	inner, _ := json.Marshal(map[string]string{"privateKeyPEM": pemStr})
	env, err := deviceproof.SealTC(inner, false)
	if err != nil {
		t.Fatal(err)
	}
	doc, _ := json.Marshal(map[string]any{
		"iCubeAuthInfo://icube-dc:" + deviceID: env,
	})
	p := filepath.Join(t.TempDir(), "storage.json")
	if err := os.WriteFile(p, doc, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func genP256PEM(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// TestScan1209RefreshPrefersV3WhenDeviceKeyPresent: with a device credential
// for this account, the first exchange must be the v3 endpoint, must carry
// DeviceID/PlatformCode/DeviceProof, and must set x-cloudide-token (empty).
func TestScan1209RefreshPrefersV3WhenDeviceKeyPresent(t *testing.T) {
	keyPEM := genP256PEM(t)
	storage := writeStorageWithCredential(t, "1501272580037859", keyPEM)
	oldPaths := clientStoragePathsFn
	clientStoragePathsFn = func() []string { return []string{storage} }
	t.Cleanup(func() { clientStoragePathsFn = oldPaths })

	var sawV3, sawLegacy bool
	var v3Body map[string]any
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case traeEpExchangeV3:
			sawV3 = true
			if _, ok := r.Header["X-Cloudide-Token"]; !ok {
				t.Error("x-cloudide-token header must be present (even empty)")
			}
			_ = json.NewDecoder(r.Body).Decode(&v3Body)
			expMs := time.Now().Add(48 * time.Hour).UnixMilli()
			fmt.Fprintf(w, `{"Result":{"Token":"jwt-v3","TokenExpireAt":%d,"RefreshToken":"rt-v3"}}`, expMs)
		case traeEpExchange:
			sawLegacy = true
			fmt.Fprint(w, `{"Result":{"Token":"jwt-legacy"}}`)
		}
	}))
	defer up.Close()
	oldHost := traeOAuthHost
	traeOAuthHost = up.URL
	t.Cleanup(func() { traeOAuthHost = oldHost })

	d := New(config.TraeSettings{Enabled: true}, nil)
	creds, _ := json.Marshal(map[string]any{
		"access_token": "old", "refresh_token": "rt-old", "uid": "u1",
		"device_id":  "1501272580037859",
		"expires_at": time.Now().Add(-time.Hour).Unix(),
	})
	acc := &model.Account{ID: "trae:1", Channel: model.ChannelTrae, CredsJSON: creds}
	if err := d.Refresh(context.Background(), acc); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if !sawV3 || sawLegacy {
		t.Fatalf("must go v3 only: v3=%v legacy=%v", sawV3, sawLegacy)
	}
	if v3Body["DeviceID"] != "1501272580037859" || v3Body["PlatformCode"] != traePlatformCode {
		t.Fatalf("v3 body = %v", v3Body)
	}
	rawProof, _ := json.Marshal(v3Body["DeviceProof"])
	var p deviceproof.Proof
	if err := json.Unmarshal(rawProof, &p); err != nil {
		t.Fatalf("DeviceProof shape: %v", err)
	}
	cred := &deviceproof.Credential{DeviceID: "1501272580037859", PrivateKey: keyPEM}
	if err := deviceproof.Verify(cred, traeEpExchangeV3, traeOAuthClient, "rt-old", &p); err != nil {
		t.Fatalf("proof must verify with the refresh token as segment 4: %v", err)
	}
	var got map[string]any
	_ = json.Unmarshal(acc.CredsJSON, &got)
	if got["access_token"] != "jwt-v3" || got["refresh_token"] != "rt-v3" {
		t.Fatalf("creds = %v", got)
	}
}

// TestScan1209RefreshFallsBackToLegacyWithoutKey: no local device credential
// (derived device id) keeps the legacy endpoint.
func TestScan1209RefreshFallsBackToLegacyWithoutKey(t *testing.T) {
	oldPaths := clientStoragePathsFn
	clientStoragePathsFn = func() []string { return nil }
	t.Cleanup(func() { clientStoragePathsFn = oldPaths })

	var sawV3, sawLegacy bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == traeEpExchangeV3 {
			sawV3 = true
		}
		if r.URL.Path == traeEpExchange {
			sawLegacy = true
		}
		fmt.Fprint(w, `{"Result":{"Token":"jwt-legacy"}}`)
	}))
	defer up.Close()
	oldHost := traeOAuthHost
	traeOAuthHost = up.URL
	t.Cleanup(func() { traeOAuthHost = oldHost })

	d := New(config.TraeSettings{Enabled: true}, nil)
	creds, _ := json.Marshal(map[string]any{
		"access_token": "old", "refresh_token": "rt", "uid": "u1",
		"device_id": "12345678", "expires_at": time.Now().Add(-time.Hour).Unix(),
	})
	acc := &model.Account{ID: "trae:1", Channel: model.ChannelTrae, CredsJSON: creds}
	if err := d.Refresh(context.Background(), acc); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if sawV3 || !sawLegacy {
		t.Fatalf("without a key only legacy may run: v3=%v legacy=%v", sawV3, sawLegacy)
	}
}

// TestScan1209RefreshFallsBackWhenV3Rejected: a 20405 on v3 must still try the
// legacy endpoint (the rollout is per account), and the legacy token wins.
func TestScan1209RefreshFallsBackWhenV3Rejected(t *testing.T) {
	keyPEM := genP256PEM(t)
	storage := writeStorageWithCredential(t, "1501272580037859", keyPEM)
	oldPaths := clientStoragePathsFn
	clientStoragePathsFn = func() []string { return []string{storage} }
	t.Cleanup(func() { clientStoragePathsFn = oldPaths })

	var sawLegacy bool
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == traeEpExchangeV3 {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"code":20405,"msg":"device proof invalid"}`)
			return
		}
		sawLegacy = true
		fmt.Fprint(w, `{"Result":{"Token":"jwt-legacy"}}`)
	}))
	defer up.Close()
	oldHost := traeOAuthHost
	traeOAuthHost = up.URL
	t.Cleanup(func() { traeOAuthHost = oldHost })

	d := New(config.TraeSettings{Enabled: true}, nil)
	creds, _ := json.Marshal(map[string]any{
		"access_token": "old", "refresh_token": "rt", "uid": "u1",
		"device_id": "1501272580037859", "expires_at": time.Now().Add(-time.Hour).Unix(),
	})
	acc := &model.Account{ID: "trae:1", Channel: model.ChannelTrae, CredsJSON: creds}
	if err := d.Refresh(context.Background(), acc); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if !sawLegacy {
		t.Fatal("a rejected v3 must fall back to the legacy endpoint")
	}
}

// TestScan1209BothExchangeFailuresReportV3Cause: when v3 and legacy both fail,
// the operator must see the device-proof cause rather than the generic legacy
// 400 (20405 used to be misreported as "re-login required").
func TestScan1209BothExchangeFailuresReportV3Cause(t *testing.T) {
	keyPEM := genP256PEM(t)
	storage := writeStorageWithCredential(t, "1501272580037859", keyPEM)
	oldPaths := clientStoragePathsFn
	clientStoragePathsFn = func() []string { return []string{storage} }
	t.Cleanup(func() { clientStoragePathsFn = oldPaths })

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		if r.URL.Path == traeEpExchangeV3 {
			fmt.Fprint(w, `{"code":20405,"msg":"device proof invalid"}`)
			return
		}
		fmt.Fprint(w, `{"code":400,"msg":"bad request"}`)
	}))
	defer up.Close()
	oldHost := traeOAuthHost
	traeOAuthHost = up.URL
	t.Cleanup(func() { traeOAuthHost = oldHost })

	d := New(config.TraeSettings{Enabled: true}, nil)
	creds, _ := json.Marshal(map[string]any{
		"access_token": "old", "refresh_token": "rt", "uid": "u1",
		"device_id": "1501272580037859", "expires_at": time.Now().Add(-time.Hour).Unix(),
		"machine_id": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	})
	acc := &model.Account{ID: "trae:1", Channel: model.ChannelTrae, CredsJSON: creds}
	err := d.Refresh(context.Background(), acc)
	ue, ok := uperr.As(err)
	if err == nil || !ok {
		t.Fatalf("err = %v", err)
	}
	if ue.Code != "20405" || !strings.Contains(ue.Message, "device proof") {
		t.Fatalf("error must name the device proof, got code=%q msg=%q", ue.Code, ue.Message)
	}
	if string(acc.CredsJSON) != string(creds) {
		t.Fatal("failed refresh must not rewrite creds")
	}
}

// TestScan1209Trae4011IsRateLimited: 4011 is worded as a rate limit upstream
// (CLIProxyAPI ca8c41bd); it must be a short soft-rate hold, not the 1h
// plan-entitlement model hold it shared with 1005/4008.
func TestScan1209Trae4011IsRateLimited(t *testing.T) {
	e := classifyBusiness(4011, "your requests have exceeded the rate limit. Please wait and try again later.")
	if e.Class != uperr.ClassSoftRate {
		t.Fatalf("class = %s, want soft_rate", e.Class)
	}
	if e.Code != "4011" {
		t.Fatalf("code = %q", e.Code)
	}
	if e.Model != "" {
		t.Fatalf("a rate limit must not pin a model, got %q", e.Model)
	}
	if got := time.Until(e.ResetAt); got > 2*time.Minute {
		t.Fatalf("hold = %s, want a short pause", got)
	}
	// 1005/4008 keep their plan-entitlement semantics (1h, model-scoped).
	for _, code := range []int{1005, 4008} {
		pe := classifyBusiness(code, "plan exhausted")
		if pe.Class != uperr.ClassModelRate || time.Until(pe.ResetAt) < 50*time.Minute {
			t.Fatalf("%d must stay a 1h model hold, got class=%s hold=%s", code, pe.Class, time.Until(pe.ResetAt))
		}
	}
}
