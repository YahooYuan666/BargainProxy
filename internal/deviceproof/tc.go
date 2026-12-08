// Package deviceproof 实现 Trae 客户端的 icube 设备凭证与 DeviceProof 签名。
//
// 为什么要它（2026-12-09 上游巡检，misakano7545/traework2api-panel
// 9424822f/9f58994e/0cbc1b62，2026-12-07 真机实测）：Trae 新版换票
// （POST /trae/api/v3/oauth/ExchangeToken）要求设备证明（业务码 20405），
// 缺签名时换任何票都救不回来 —— refreshToken 本身没坏，但「重新登录」也
// 不会让它通过，面板上只剩一句无法处理的错误。
//
// 两个来源都在客户端本机（只读用户自己机器上的凭据，零外传）：
//   - 私钥：User/globalStorage/storage.json 的 `iCubeAuthInfo://icube-dc:<deviceId>`
//   - 格式：自研「tc」信封（magic "tc" 05 10 00 00），pepper 是随安装包
//     分发的公开常量表 —— 属混淆不是加密，读本机自有凭证。
//
// 协议：
//   - 密钥派生：SHA512(random) || pepper → SHA512 → 前 32B 切 aesKey[0:16] / iv[16:32]
//   - 信封结构：magic(6) + random(32) + AES-128-CBC(PKCS7) 密文
//   - 明文结构：sha512(body)(64) || body(UTF-8 JSON)
package deviceproof

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

const (
	tcHeaderLen = 6
	tcRandomLen = 32
	tcDigestLen = 64
)

// tcMagic 是客户端的信封头："tc" 0x05 0x10 0x00 0x00。
var tcMagic = [6]byte{116, 99, 5, 16, 0, 0}

// WOE/VOE 与 JOE/HOE 是客户端 byteCrypto.js 里的两张混淆表；pepper 取异或。
// 表的抄写正确性由 TestPepperHeadMatchesReference 钉死（前六字节 XOR 为
// 77,212,194,230,184,49）。
var (
	woeT = [64]byte{
		82, 9, 106, 213, 48, 54, 165, 56, 191, 64, 163, 158, 129, 243, 215, 251,
		124, 227, 57, 130, 155, 47, 255, 135, 52, 142, 67, 68, 196, 222, 233, 203,
		84, 123, 148, 50, 166, 194, 35, 61, 238, 76, 149, 11, 66, 250, 195, 78,
		8, 46, 161, 102, 40, 217, 36, 178, 118, 91, 162, 73, 109, 139, 209, 37,
	}
	voeT = [64]byte{
		31, 221, 168, 51, 136, 7, 199, 49, 177, 18, 16, 89, 39, 128, 236, 95,
		96, 81, 127, 169, 25, 181, 74, 13, 45, 229, 122, 159, 147, 201, 156, 239,
		160, 224, 59, 77, 174, 42, 245, 176, 200, 235, 187, 60, 131, 83, 153, 97,
		23, 43, 4, 126, 186, 119, 214, 38, 225, 105, 20, 99, 85, 33, 12, 125,
	}
	joeT = [64]byte{
		191, 192, 216, 250, 122, 246, 220, 97, 31, 254, 98, 27, 8, 72, 71, 176,
		135, 99, 96, 18, 127, 101, 203, 104, 211, 102, 191, 125, 37, 72, 150, 156,
		51, 229, 121, 35, 17, 153, 141, 177, 110, 131, 150, 128, 172, 255, 254, 6,
		18, 140, 55, 62, 236, 249, 135, 64, 135, 12, 117, 4, 89, 149, 168, 209,
	}
	hoeT = [64]byte{
		246, 204, 26, 232, 232, 70, 129, 109, 223, 146, 169, 242, 23, 241, 105, 145,
		50, 196, 165, 42, 254, 120, 3, 54, 244, 207, 209, 85, 53, 6, 138, 106,
		175, 148, 31, 204, 186, 186, 165, 182, 87, 142, 49, 10, 39, 110, 26, 154,
		86, 56, 173, 125, 18, 64, 198, 225, 99, 99, 83, 82, 191, 134, 76, 170,
	}
)

// tcPepper 返回 AES 模式（普通凭证）的 pepper；privateMode 用 JOE/HOE。
func tcPepper(privateMode bool) [64]byte {
	var p [64]byte
	a, b := woeT, voeT
	if privateMode {
		a, b = joeT, hoeT
	}
	for i := 0; i < 64; i++ {
		p[i] = a[i] ^ b[i]
	}
	return p
}

// deriveKeys: SHA512(random) || pepper → SHA512 → 前 32 字节切 key/iv。
func deriveKeys(random []byte, pepper [64]byte) (key, iv []byte) {
	h := sha512.New()
	h.Write(random)
	seed := h.Sum(nil)
	buf := make([]byte, 0, tcDigestLen+64)
	buf = append(buf, seed...)
	buf = append(buf, pepper[:]...)
	out := sha512.Sum512(buf)
	return out[:16], out[16:32]
}

// TCDecrypt 解开一个 tc 信封，返回其中的明文（UTF-8 JSON）。
// 任何一步不合法都返回错误：坏数据绝不能当成功解出私钥。
func TCDecrypt(b64 string, privateMode bool) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(b64))
	if err != nil {
		return nil, fmt.Errorf("tc envelope base64: %w", err)
	}
	if len(raw) < tcHeaderLen+tcRandomLen+aes.BlockSize {
		return nil, fmt.Errorf("tc envelope too short: %d", len(raw))
	}
	if !bytes.Equal(raw[:tcHeaderLen], tcMagic[:]) {
		return nil, fmt.Errorf("tc envelope magic mismatch: %x", raw[:tcHeaderLen])
	}
	random := raw[tcHeaderLen : tcHeaderLen+tcRandomLen]
	ct := raw[tcHeaderLen+tcRandomLen:]
	key, iv := deriveKeys(random, tcPepper(privateMode))
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(ct)%aes.BlockSize != 0 {
		return nil, errors.New("tc ciphertext is not block-aligned")
	}
	pt := make([]byte, len(ct))
	cipher.NewCBCDecrypter(blk, iv).CryptBlocks(pt, ct)
	// PKCS7 去填充：严格校验。
	n := int(pt[len(pt)-1])
	if n == 0 || n > aes.BlockSize || n > len(pt) {
		return nil, errors.New("tc envelope PKCS7 padding invalid")
	}
	for _, b := range pt[len(pt)-n:] {
		if int(b) != n {
			return nil, errors.New("tc envelope PKCS7 padding invalid")
		}
	}
	pt = pt[:len(pt)-n]
	if len(pt) <= tcDigestLen {
		return nil, errors.New("tc plaintext too short")
	}
	tag, body := pt[:tcDigestLen], pt[tcDigestLen:]
	sum := sha512.Sum512(body)
	if !bytes.Equal(sum[:], tag) {
		return nil, errors.New("tc envelope SHA512 check failed")
	}
	return body, nil
}
