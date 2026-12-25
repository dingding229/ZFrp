package protocol

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
)

const secretBytes = 32

// Strict 拒绝末尾多余比特，使同一密钥只有一种写法。
var secretEncoding = base64.RawURLEncoding.Strict()

// NewSecret 生成一个节点密钥，返回无填充 base64url。
func NewSecret() string {
	b := make([]byte, secretBytes)
	rand.Read(b) // crypto/rand.Read 不会返回错误
	return secretEncoding.EncodeToString(b)
}

// HashSecret 返回密钥原始字节的 SHA-256。面板只保存这个值。
func HashSecret(secret string) ([]byte, error) {
	b, err := secretEncoding.DecodeString(secret)
	if err != nil || len(b) != secretBytes || strings.ContainsAny(secret, "\r\n") {
		return nil, errors.New("节点密钥格式无效")
	}
	sum := sha256.Sum256(b)
	return sum[:], nil
}

// ParseCredential 拆分 "<node_id>.<secret>"，返回节点 ID 与密钥哈希。
func ParseCredential(s string) (nodeID string, hash []byte, err error) {
	nodeID, secret, ok := strings.Cut(s, ".")
	if !ok || nodeID == "" {
		return "", nil, errors.New("节点凭证格式无效")
	}
	hash, err = HashSecret(secret)
	return nodeID, hash, err
}
