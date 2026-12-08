package deviceproof

import (
	"encoding/json"
	"os"
	"strings"
)

// icubeKeyPrefix is the storage.json key prefix; the device id is appended.
const icubeKeyPrefix = "iCubeAuthInfo://icube-dc:"

// CredentialFromPaths finds the device credential for deviceID among the
// given Trae client storage.json paths (first match wins).
//
// Best effort by design: a missing file, an envelope that will not decrypt,
// or a plaintext without a PEM all return nil — DeviceProof is an
// ENHANCEMENT, and a caller must be able to fall back to the legacy exchange
// endpoint when this machine has no client credential.
func CredentialFromPaths(paths []string, deviceID string) *Credential {
	if strings.TrimSpace(deviceID) == "" {
		return nil
	}
	for _, p := range paths {
		if c := credentialFromFile(p, deviceID); c != nil {
			return c
		}
	}
	return nil
}

// credentialFromFile reads one storage.json and returns the credential for
// deviceID, or nil.
func credentialFromFile(path, deviceID string) *Credential {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	v, ok := doc[icubeKeyPrefix+deviceID]
	if !ok {
		return nil
	}
	var b64 string
	if json.Unmarshal(v, &b64) != nil || strings.TrimSpace(b64) == "" {
		return nil
	}
	plain, err := TCDecrypt(b64, false)
	if err != nil {
		return nil
	}
	var inner struct {
		PrivateKeyPEM string `json:"privateKeyPEM"`
	}
	if json.Unmarshal(plain, &inner) != nil || !strings.Contains(inner.PrivateKeyPEM, "BEGIN") {
		return nil
	}
	if _, err := ParsePrivateKey(inner.PrivateKeyPEM); err != nil {
		return nil // stored key is unusable: an unverifiable proof is worse than none
	}
	return &Credential{
		DeviceID:   deviceID,
		PrivateKey: inner.PrivateKeyPEM,
		Source:     "trae-client",
	}
}
