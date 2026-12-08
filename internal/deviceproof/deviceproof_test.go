package deviceproof

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// Pepper head pinned: WOE^VOE's first six bytes are what the reference
// implementation's own test asserts. This catches a mistyped/reordered table,
// the one kind of error no caller would ever notice.
func TestPepperHeadMatchesReference(t *testing.T) {
	want := []byte{77, 212, 194, 230, 184, 49}
	got := tcPepper(false)
	for i, b := range want {
		if got[i] != b {
			t.Fatalf("pepper byte %d = %d, want %d", i, got[i], b)
		}
	}
}

// sealTC builds an envelope the way the client does, so the whole chain
// (derive → AES-CBC → PKCS7 → SHA512 tag) can be proven without real client
// data.
func sealTC(t *testing.T, plain []byte, privateMode bool) string {
	t.Helper()
	random := make([]byte, tcRandomLen)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	key, iv := deriveKeys(random, tcPepper(privateMode))
	sum := sha512.Sum512(plain)
	buf := append(append([]byte{}, sum[:]...), plain...)
	pad := aes.BlockSize - len(buf)%aes.BlockSize
	for i := 0; i < pad; i++ {
		buf = append(buf, byte(pad))
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	ct := make([]byte, len(buf))
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(ct, buf)
	env := append(append(append([]byte{}, tcMagic[:]...), random...), ct...)
	return base64.StdEncoding.EncodeToString(env)
}

func TestTCDecryptRoundTrip(t *testing.T) {
	plain := []byte(`{"privateKeyPEM":"-----BEGIN PRIVATE KEY-----\nxx\n-----END PRIVATE KEY-----"}`)
	for _, priv := range []bool{false, true} {
		got, err := TCDecrypt(sealTC(t, plain, priv), priv)
		if err != nil {
			t.Fatalf("privateMode=%v: %v", priv, err)
		}
		if string(got) != string(plain) {
			t.Fatalf("privateMode=%v round trip mismatch", priv)
		}
	}
}

func TestTCDecryptRejectsBadMagic(t *testing.T) {
	env := base64.StdEncoding.EncodeToString(make([]byte, 64))
	if _, err := TCDecrypt(env, false); err == nil {
		t.Fatal("bad magic must be rejected")
	}
}

func TestTCDecryptDetectsTamper(t *testing.T) {
	raw, _ := base64.StdEncoding.DecodeString(sealTC(t, []byte("hello world"), false))
	raw[len(raw)-1] ^= 0xff
	if _, err := TCDecrypt(base64.StdEncoding.EncodeToString(raw), false); err == nil {
		t.Fatal("a tampered envelope must fail the SHA512 check")
	}
}

func testCred(t *testing.T) *Credential {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return &Credential{
		DeviceID:   "1501272580037859",
		PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
	}
}

func TestProofMessageShape(t *testing.T) {
	got := ProofMessage("/trae/api/v3/oauth/ExchangeToken", "cid", "rt", 1700000000, "n1")
	want := "POST\n/trae/api/v3/oauth/ExchangeToken\ncid\nrt\n1700000000\nn1"
	if got != want {
		t.Fatalf("proof message = %q, want %q", got, want)
	}
}

// P1363 is 64 bytes flat; DER's 70-72 bytes is answered 20405 live. This
// assertion is what stops someone "simplifying" this to ecdsa.SignASN1.
func TestSignProducesP1363AndVerifies(t *testing.T) {
	cred := testCred(t)
	proof, err := Sign(cred, "/p", "cid", "rt", time.Unix(1700000000, 0))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(proof.Signature)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 64 {
		t.Fatalf("signature = %d bytes, want 64 (P1363)", len(raw))
	}
	if proof.Timestamp != 1700000000 || len(proof.Nonce) != 64 {
		t.Fatalf("proof fields = %+v", proof)
	}
	if err := Verify(cred, "/p", "cid", "rt", proof); err != nil {
		t.Fatalf("self-verify: %v", err)
	}
	if err := Verify(cred, "/other", "cid", "rt", proof); err == nil {
		t.Fatal("changing the path must invalidate the signature")
	}
}

func TestSignRejectsWrongCurve(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	cred := &Credential{PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))}
	if _, err := Sign(cred, "/p", "c", "a", time.Now()); err == nil {
		t.Fatal("P-384 must be rejected (upstream only accepts P-256)")
	}
}

func TestParseSEC1PrivateKey(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Skip("SEC1 export unsupported")
	}
	pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))
	if _, err := ParsePrivateKey(pemStr); err != nil {
		t.Fatalf("SEC1 PEM: %v", err)
	}
}

// TestCredentialFromPathsSealedStorage pins the extraction path: a real
// storage.json shape, a sealed tc envelope, and the privateKeyPEM inside.
func TestCredentialFromPathsSealedStorage(t *testing.T) {
	cred := testCred(t)
	inner, _ := json.Marshal(map[string]string{"privateKeyPEM": cred.PrivateKey})
	env := sealTC(t, inner, false)
	doc, _ := json.Marshal(map[string]any{
		"telemetry.machineId":            "machine-1",
		icubeKeyPrefix + cred.DeviceID:   env,
		"iCubeAuthInfo://icube.cloudide": `{"userId":"u1"}`,
	})
	dir := t.TempDir()
	p := filepath.Join(dir, "storage.json")
	if err := os.WriteFile(p, doc, 0o600); err != nil {
		t.Fatal(err)
	}
	got := CredentialFromPaths([]string{filepath.Join(dir, "missing.json"), p}, cred.DeviceID)
	if got == nil || got.PrivateKey == "" {
		t.Fatalf("credential not extracted: %+v", got)
	}
	if got.DeviceID != cred.DeviceID {
		t.Fatalf("device id = %q", got.DeviceID)
	}
	if other := CredentialFromPaths([]string{p}, "999999999999"); other != nil {
		t.Fatal("an unrelated device id must not match")
	}
}
