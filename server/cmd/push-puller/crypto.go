package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
)

// DefaultSecretKey 默认静态加密密钥（可通过 config.yml 的 secret_key 覆盖）。
// 用于避免 password / token / secret / api_key 在配置文件、密钥文件与本地 SQLite 中明文落盘。
const DefaultSecretKey = "PushPush@2026"

const encPrefix = "enc:v1:"

func deriveAESKey(secretKey string) []byte {
	sum := sha256.Sum256([]byte("push-puller-aes-256-gcm\x00" + secretKey))
	return sum[:]
}

// encryptSecret 使用 AES-256-GCM 加密为 enc:v1:<base64(nonce|ciphertext)>。
func encryptSecret(plaintext, secretKey string) (string, error) {
	block, err := aes.NewCipher(deriveAESKey(secretKey))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return encPrefix + base64.StdEncoding.EncodeToString(out), nil
}

// decryptSecretIfNeeded 仅对带 enc:v1: 前缀的值解密；未加密的原值原样返回（便于平滑迁移）。
func decryptSecretIfNeeded(s, secretKey string) (string, error) {
	if !strings.HasPrefix(s, encPrefix) {
		return s, nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(s, encPrefix))
	if err != nil {
		return "", errors.New("密文 Base64 格式错误")
	}
	block, err := aes.NewCipher(deriveAESKey(secretKey))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(raw) < gcm.NonceSize()+gcm.Overhead() {
		return "", errors.New("密文长度异常")
	}
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], nil)
	if err != nil {
		return "", errors.New("密文校验失败（密钥不匹配或数据被篡改）")
	}
	return string(plain), nil
}

func encryptStoredToken(plaintext, secretKey string) (string, error) {
	if plaintext == "" {
		return "", nil
	}
	return encryptSecret(plaintext, secretKey)
}

func tokenDecoderFor(secretKey string) func(string) (string, error) {
	return func(s string) (string, error) {
		return decryptSecretIfNeeded(s, secretKey)
	}
}
