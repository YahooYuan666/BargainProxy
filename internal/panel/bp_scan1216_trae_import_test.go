// 2026-12-16 上游巡检 P1-2：面板导入 Trae 凭证时保留合法设备对，非法/缺失
// 的换成合法新值（device 十进制 <= 2^52-2，machine 64 hex）。
package panel

import (
	"encoding/json"
	"testing"

	"bargainproxy/internal/driver/trae"
)

func TestScan1216TraeImportNormalizesDevicePair(t *testing.T) {
	legalMachine := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	// Legal pair is preserved verbatim.
	acc, err := normalizeImport("trae", json.RawMessage(`{"access_token":"jwt","uid":"u1","device_id":"1234567890123456","machine_id":"`+legalMachine+`"}`), "")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	_ = json.Unmarshal(acc.CredsJSON, &got)
	if got["device_id"] != "1234567890123456" || got["machine_id"] != legalMachine {
		t.Fatalf("legal pair must survive import: %v %v", got["device_id"], got["machine_id"])
	}

	// Old 32-hex device + numeric machine are replaced by legal values.
	acc2, err := normalizeImport("trae", json.RawMessage(`{"access_token":"jwt","uid":"u2","device_id":"e8b8ef2b4be76661197e125507038f09","machine_id":"1234567890"}`), "")
	if err != nil {
		t.Fatal(err)
	}
	var got2 map[string]any
	_ = json.Unmarshal(acc2.CredsJSON, &got2)
	dev, _ := got2["device_id"].(string)
	mach, _ := got2["machine_id"].(string)
	if !trae.LegalDeviceID(dev) {
		t.Fatalf("imported device_id = %q, want decimal <= 2^52-2", dev)
	}
	if !trae.LegalMachineID(mach) {
		t.Fatalf("imported machine_id = %q, want 64 hex", mach)
	}

	// Missing pair is generated too (never left empty).
	acc3, err := normalizeImport("trae", json.RawMessage(`{"access_token":"jwt","uid":"u3"}`), "")
	if err != nil {
		t.Fatal(err)
	}
	var got3 map[string]any
	_ = json.Unmarshal(acc3.CredsJSON, &got3)
	if d, _ := got3["device_id"].(string); !trae.LegalDeviceID(d) {
		t.Fatalf("generated device_id = %q", d)
	}
	if m, _ := got3["machine_id"].(string); !trae.LegalMachineID(m) {
		t.Fatalf("generated machine_id = %q", m)
	}
}
