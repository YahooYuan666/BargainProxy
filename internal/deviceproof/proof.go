package deviceproof

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"time"
)

// Proof is the DeviceProof body field. Field names MUST stay PascalCase and
// Timestamp MUST be a JSON number — the upstream's schema rejects lowercase
// names and a string timestamp (upstream team's live probe, 2026-09-16).
type Proof struct {
	Signature string `json:"Signature"`
	Timestamp int64  `json:"Timestamp"`
	Nonce     string `json:"Nonce"`
}

// Credential is one device identity: its device id plus the EC P-256 private
// key the client registered it with.
type Credential struct {
	DeviceID   string `json:"device_id"`
	PrivateKey string `json:"private_key"` // PKCS#8 PEM (SEC1 accepted too)
	Source     string `json:"source,omitempty"`
}

// ProofMessage is the signed plaintext: six segments joined by \n. The first
// segment is the literal "POST", not a method variable — the client hard-codes
// it (upstream verify_credential.js).
func ProofMessage(path, clientID, authCode string, ts int64, nonce string) string {
	return fmt.Sprintf("POST\n%s\n%s\n%s\n%d\n%s", path, clientID, authCode, ts, nonce)
}

// ParsePrivateKey accepts PKCS#8 PEM (the shape the client stores) and SEC1
// "EC PRIVATE KEY" PEM (what a hand-exported key looks like).
func ParsePrivateKey(pemStr string) (*ecdsa.PrivateKey, error) {
	blk, _ := pem.Decode([]byte(pemStr))
	if blk == nil {
		return nil, errors.New("private key PEM did not decode")
	}
	if k, err := x509.ParsePKCS8PrivateKey(blk.Bytes); err == nil {
		ek, ok := k.(*ecdsa.PrivateKey)
		if !ok {
			return nil, errors.New("private key is not ECDSA")
		}
		return ek, nil
	}
	return x509.ParseECPrivateKey(blk.Bytes)
}

// Sign builds the DeviceProof.
//
// The signature MUST be P1363 (r||s, fixed 64 bytes): the client's WebCrypto
// output, accepted by the upstream. DER (ASN.1, ~70-72 bytes) is rejected with
// 20405 in live tests. Go's ecdsa.Sign (the non-ASN1 variant) hands back r/s
// as two big.Ints, which is exactly P1363 once padded.
func Sign(cred *Credential, path, clientID, authCode string, now time.Time) (*Proof, error) {
	key, err := ParsePrivateKey(cred.PrivateKey)
	if err != nil {
		return nil, err
	}
	if key.Curve != elliptic.P256() {
		return nil, fmt.Errorf("private key curve must be P-256, got %s", key.Curve.Params().Name)
	}
	nonce, err := randomHex(32)
	if err != nil {
		return nil, fmt.Errorf("nonce: %w", err)
	}
	ts := now.Unix()
	digest := sha256.Sum256([]byte(ProofMessage(path, clientID, authCode, ts, nonce)))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return nil, err
	}
	sig := make([]byte, 64) // P1363: r 32B || s 32B, left-padded
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return &Proof{
		Signature: base64.StdEncoding.EncodeToString(sig),
		Timestamp: ts,
		Nonce:     nonce,
	}, nil
}

// Verify checks a proof against the private key's public half. Tests and
// self-check only; the live path never verifies its own signature.
func Verify(cred *Credential, path, clientID, authCode string, p *Proof) error {
	key, err := ParsePrivateKey(cred.PrivateKey)
	if err != nil {
		return err
	}
	raw, err := base64.StdEncoding.DecodeString(p.Signature)
	if err != nil {
		return err
	}
	if len(raw) != 64 {
		return fmt.Errorf("P1363 signature must be 64 bytes, got %d", len(raw))
	}
	r := new(big.Int).SetBytes(raw[:32])
	s := new(big.Int).SetBytes(raw[32:])
	digest := sha256.Sum256([]byte(ProofMessage(path, clientID, authCode, p.Timestamp, p.Nonce)))
	if !ecdsa.Verify(&key.PublicKey, digest[:], r, s) {
		return errors.New("signature does not verify")
	}
	return nil
}

// MarshalProof embeds the proof as JSON into the exchange body.
func MarshalProof(p *Proof) (json.RawMessage, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(b), nil
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	const hexdigits = "0123456789abcdef"
	out := make([]byte, n*2)
	for i, b := range buf {
		out[i*2] = hexdigits[b>>4]
		out[i*2+1] = hexdigits[b&0x0f]
	}
	return string(out), nil
}
