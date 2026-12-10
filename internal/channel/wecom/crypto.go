package wecom

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const pkcs7BlockSize = 32

// ComputeSignature calculates WeCom's SHA-1 callback signature over sorted inputs.
func ComputeSignature(token, timestamp, nonce, msgEncrypt string) string {
	parts := []string{token, timestamp, nonce, msgEncrypt}
	slices.Sort(parts)
	sum := sha1.Sum([]byte(strings.Join(parts, "")))
	return hex.EncodeToString(sum[:])
}

// VerifySignature verifies msg_signature using constant-time comparison.
func VerifySignature(token, timestamp, nonce, msgEncrypt, expectedSig string) bool {
	if expectedSig == "" {
		return false
	}
	got := ComputeSignature(token, timestamp, nonce, msgEncrypt)
	return subtle.ConstantTimeCompare([]byte(got), []byte(strings.ToLower(strings.TrimSpace(expectedSig)))) == 1
}

// Decrypt decrypts a WeCom AES-256-CBC encrypted payload and verifies ReceiveId == expectedCorpID.
func Decrypt(encodingAESKey, expectedCorpID, cipherBase64 string) ([]byte, error) {
	aesKey, err := decodeAESKey(encodingAESKey)
	if err != nil {
		return nil, err
	}
	ciphertext, err := base64.StdEncoding.DecodeString(strings.TrimSpace(cipherBase64))
	if err != nil {
		return nil, fmt.Errorf("wecom base64 decode: %w", err)
	}
	if len(ciphertext) == 0 || len(ciphertext)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("wecom ciphertext length %d is not a multiple of %d", len(ciphertext), aes.BlockSize)
	}

	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, aesKey[:aes.BlockSize]).CryptBlocks(plain, ciphertext)

	unpadded, err := pkcs7Unpad(plain)
	if err != nil {
		return nil, err
	}
	// Structure: rand(16) + net_len(4) + msg(len) + receive_id
	if len(unpadded) < 20 {
		return nil, errors.New("wecom plaintext too short")
	}
	msgLen := binary.BigEndian.Uint32(unpadded[16:20])
	if uint64(20)+uint64(msgLen) > uint64(len(unpadded)) {
		return nil, fmt.Errorf("wecom invalid msg_len %d (plaintext %d bytes)", msgLen, len(unpadded))
	}
	msg := append([]byte(nil), unpadded[20:20+msgLen]...)
	receiveID := string(unpadded[20+msgLen:])
	if expectedCorpID != "" && subtle.ConstantTimeCompare([]byte(receiveID), []byte(expectedCorpID)) != 1 {
		return nil, fmt.Errorf("wecom receive_id mismatch: got %q, want %q", receiveID, expectedCorpID)
	}
	return msg, nil
}

// Encrypt encrypts plain using WeCom's AES-256-CBC + 32-byte PKCS#7 framing.
func Encrypt(encodingAESKey, corpID string, plain []byte) (string, error) {
	aesKey, err := decodeAESKey(encodingAESKey)
	if err != nil {
		return "", err
	}
	var randomPrefix [16]byte
	if _, err := rand.Read(randomPrefix[:]); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	buf.Write(randomPrefix[:])
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(plain)))
	buf.Write(lenBuf[:])
	buf.Write(plain)
	buf.WriteString(corpID)

	padded := pkcs7Pad(buf.Bytes(), pkcs7BlockSize)
	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return "", err
	}
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, aesKey[:aes.BlockSize]).CryptBlocks(ciphertext, padded)
	return base64.StdEncoding.EncodeToString(ciphertext), nil
}

func decodeAESKey(encodingAESKey string) ([]byte, error) {
	s := strings.TrimSpace(encodingAESKey)
	if len(s) != 43 {
		return nil, fmt.Errorf("wecom encoding_aes_key must be 43 chars (got %d)", len(s))
	}
	key, err := base64.StdEncoding.DecodeString(s + "=")
	if err != nil {
		return nil, fmt.Errorf("decode encoding_aes_key: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("decoded AES key must be 32 bytes (got %d)", len(key))
	}
	return key, nil
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	pad := blockSize - (len(data) % blockSize)
	if pad == 0 {
		pad = blockSize
	}
	out := make([]byte, len(data)+pad)
	copy(out, data)
	for i := len(data); i < len(out); i++ {
		out[i] = byte(pad)
	}
	return out
}

func pkcs7Unpad(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return nil, errors.New("wecom empty decrypted payload")
	}
	pad := int(data[len(data)-1])
	if pad < 1 || pad > pkcs7BlockSize || pad > len(data) {
		return nil, fmt.Errorf("wecom invalid PKCS#7 padding %d", pad)
	}
	for i := len(data) - pad; i < len(data); i++ {
		if int(data[i]) != pad {
			return nil, errors.New("wecom corrupted PKCS#7 padding")
		}
	}
	return data[:len(data)-pad], nil
}
