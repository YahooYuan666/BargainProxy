package deviceproof

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base64"
)

// SealTC builds a tc envelope exactly the way the Trae client does. The live
// gateway only ever DECRYPTS; this constructor exists for fixture authoring
// (tests, and tooling that needs to materialise a storage.json-shaped
// credential), which keeps every caller from re-implementing the codec and
// its pepper tables.
func SealTC(plain []byte, privateMode bool) (string, error) {
	random := make([]byte, tcRandomLen)
	if _, err := rand.Read(random); err != nil {
		return "", err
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
		return "", err
	}
	ct := make([]byte, len(buf))
	cipher.NewCBCEncrypter(blk, iv).CryptBlocks(ct, buf)
	env := append(append(append([]byte{}, tcMagic[:]...), random...), ct...)
	return base64.StdEncoding.EncodeToString(env), nil
}
