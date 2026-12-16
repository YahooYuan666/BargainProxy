// 2026-12-16 上游巡检 P1-2：Trae CN chat 端点自 2026-12-10 起把 X-Device-Id
// 当十进制数值校验，> 2^52-2 或非十进制（32hex/UUID）一律 4011；machineId
// 要 64 位 hex。旧的面板登录生成 32hex、deriveNumber16 约 55% 越界、发送前
// 也不归一 —— 这组用例钉死合法域与发送前归一。
package trae

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"bargainproxy/internal/model"
)

func TestScan1216LegalTraeDeviceID(t *testing.T) {
	cases := map[string]bool{
		"1096699235599451":       true,
		"1501272580037859":       true,
		"3854981915651417":       true,
		"4503599627370494":       true, // 2^52-2 boundary
		"4503599627370495":       false,
		"0000437316014925":       true, // leading zeros: numeric value
		"123456789012":           true, // length is not a criterion
		"e8b8ef2b4be7666119":     false,
		"9723388509655933":       false,
		"":                       false,
		"12345678901234567":      false,
		"1234567890123456a":      false,
		"１２３４５６７８９０":             false, // full-width digits are not ASCII
		"٤٥٠٣٥٩٩٦٢٧٣٧٠٤٩٤":       false, // Arabic-Indic digits
		strings.Repeat("9", 500): false,
	}
	for in, want := range cases {
		if got := isLegalTraeDeviceID(in); got != want {
			t.Errorf("isLegalTraeDeviceID(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestScan1216DerivedIDsAreAlwaysLegal(t *testing.T) {
	if !isLegalTraeDeviceID(deriveNumber16("uid-1")) {
		t.Fatalf("derived device not legal: %q", deriveNumber16("uid-1"))
	}
	for _, seed := range []string{"uid-1", "uid-2", "1501272580037859", "x"} {
		if got := normalizeTraeDeviceID("", seed); !isLegalTraeDeviceID(got) {
			t.Fatalf("normalize empty device for %q = %q, illegal", seed, got)
		}
		if got := normalizeTraeMachineID("", seed); !isLegalTraeMachineID(got) {
			t.Fatalf("normalize empty machine for %q = %q, not 64 hex", seed, got)
		}
	}
	if a, b := normalizeTraeDeviceID("e8b8ef2b4be76661197e125507038f09", "u1"), normalizeTraeDeviceID("e8b8ef2b4be76661197e125507038f09", "u1"); a != b {
		t.Fatal("normalization must be stable for one account")
	}
	if normalizeTraeDeviceID("4503599627370495", "u1") == "4503599627370495" {
		t.Fatal("out-of-range id must be replaced, not passed through")
	}
	if normalizeTraeDeviceID("", "") != "" || normalizeTraeMachineID("", "") != "" {
		t.Fatal("no raw and no seed must stay empty (never a shared made-up id)")
	}
}

func TestScan1216NewIDsLegal(t *testing.T) {
	for i := 0; i < 500; i++ {
		if d := NewLegalDeviceID(); !isLegalTraeDeviceID(d) {
			t.Fatalf("NewLegalDeviceID = %q, illegal", d)
		}
		if m := NewMachineID(); !isLegalTraeMachineID(m) {
			t.Fatalf("NewMachineID = %q, illegal", m)
		}
	}
}

// The chat headers must never carry an out-of-range device or a non-hex
// machine: old rows in the DB are normalized at the send boundary.
func TestScan1216ChatHeadersNormalized(t *testing.T) {
	c := &Creds{AccessToken: "jwt", UID: "u1",
		DeviceID:  "e8b8ef2b4be76661197e125507038f09", // 32-hex from the old panel login
		MachineID: "mid"}
	req, _ := http.NewRequest("POST", "https://agent.trae.cn/solo", nil)
	soloHeaders(req, c, true)
	gotDev := req.Header.Get("X-Device-Id")
	if !isLegalTraeDeviceID(gotDev) {
		t.Fatalf("X-Device-Id = %q, want a legal decimal <= 2^52-2", gotDev)
	}
	if gotMach := req.Header.Get("X-Machine-Id"); !isLegalTraeMachineID(gotMach) {
		t.Fatalf("X-Machine-Id = %q, want 64 hex", gotMach)
	}
	// A legal stored pair is sent untouched.
	legal := &Creds{AccessToken: "jwt", UID: "u1", DeviceID: "1234567890123456",
		MachineID: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}
	req2, _ := http.NewRequest("POST", "https://agent.trae.cn/solo", nil)
	soloHeaders(req2, legal, true)
	if req2.Header.Get("X-Device-Id") != "1234567890123456" {
		t.Fatalf("legal device rewritten to %q", req2.Header.Get("X-Device-Id"))
	}
}

// TestScan1216BackfillNormalizesOldRow: an account imported under the old
// rules (32-hex device, numeric machine) is rewritten to the legal shape once,
// and a legal pair survives a client-less scan.
func TestScan1216BackfillNormalizesOldRow(t *testing.T) {
	oldPaths := clientStoragePathsFn
	clientStoragePathsFn = func() []string { return nil }
	t.Cleanup(func() { clientStoragePathsFn = oldPaths })

	raw, _ := json.Marshal(map[string]any{
		"access_token": "jwt", "uid": "u-old",
		"device_id":  "e8b8ef2b4be76661197e125507038f09",
		"machine_id": "12345678901234567890",
	})
	acc := &model.Account{ID: "trae:u-old", Channel: model.ChannelTrae, CredsJSON: raw}
	if err := backfillTraeDevice(acc); err != nil {
		t.Fatal(err)
	}
	creds, _ := ParseCreds(acc.Credentials())
	if !isLegalTraeDeviceID(creds.DeviceID) || !isLegalTraeMachineID(creds.MachineID) {
		t.Fatalf("after backfill device=%q machine=%q, want legal shapes", creds.DeviceID, creds.MachineID)
	}
	if !acc.CredsDirty {
		t.Fatal("normalized creds must be marked dirty so the refresh task persists them")
	}
	// Second pass is a no-op.
	acc.CredsDirty = false
	if err := backfillTraeDevice(acc); err != nil {
		t.Fatal(err)
	}
	if acc.CredsDirty {
		t.Fatal("a legal identity must not be rewritten again")
	}
}
