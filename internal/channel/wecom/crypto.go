package wecom

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

const pkcs7BlockSize = 32

var errInvalidMediaPadding = errors.New("wecom invalid media padding")

// DecryptMedia decrypts an encrypted image/file downloaded from a WeCom AI Bot
// media URL using the per-item AES-256-CBC aeskey (IV = key[:16], PKCS#7 padding).
func DecryptMedia(aesKeyBase64 string, ciphertext []byte) ([]byte, error) {
	key, err := decodeMediaAESKey(aesKeyBase64)
	if err != nil {
		return nil, err
	}
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("wecom media ciphertext length %d is not a multiple of %d", len(ciphertext), aes.BlockSize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, key[:aes.BlockSize]).CryptBlocks(plain, ciphertext)
	return pkcs7Unpad(plain)
}

// EncryptMedia encrypts raw file bytes using WeCom AI Bot's AES-256-CBC + PKCS#7 scheme (primarily for tests).
func EncryptMedia(aesKeyBase64 string, plain []byte) ([]byte, error) {
	key, err := decodeMediaAESKey(aesKeyBase64)
	if err != nil {
		return nil, err
	}
	padded := pkcs7Pad(plain, pkcs7BlockSize)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, key[:aes.BlockSize]).CryptBlocks(out, padded)
	return out, nil
}

func decodeMediaAESKey(raw string) ([]byte, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("wecom media aeskey is empty")
	}
	// Accept both 43-char unpadded Base64 and standard padded Base64.
	if rem := len(s) % 4; rem != 0 {
		s += strings.Repeat("=", 4-rem)
	}
	key, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("decode wecom aeskey: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("decoded wecom aeskey must be 32 bytes (got %d)", len(key))
	}
	return key, nil
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	if blockSize <= 0 {
		blockSize = pkcs7BlockSize
	}
	pad := blockSize - (len(data) % blockSize)
	out := make([]byte, len(data)+pad)
	copy(out, data)
	for i := len(data); i < len(out); i++ {
		out[i] = byte(pad)
	}
	return out
}

// pkcs7Unpad validates and strips PKCS#7 padding (1..32 bytes) in constant time
// without leaking pad byte values in error messages.
func pkcs7Unpad(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errInvalidMediaPadding
	}
	pad := int(data[len(data)-1])
	maxPad := min(pkcs7BlockSize, len(data))

	valid := subtle.ConstantTimeLessOrEq(1, pad) & subtle.ConstantTimeLessOrEq(pad, maxPad)
	for i := 0; i < maxPad; i++ {
		inPad := subtle.ConstantTimeLessOrEq(i+1, pad)
		eq := subtle.ConstantTimeByteEq(data[len(data)-1-i], byte(pad))
		valid &= (1 ^ inPad) | eq
	}
	if valid != 1 {
		return nil, errInvalidMediaPadding
	}
	return data[:len(data)-pad], nil
}
