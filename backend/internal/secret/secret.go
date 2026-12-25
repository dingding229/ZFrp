// Package secret 负责敏感字段的加密存储。
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	keySize   = 32
	formatV1  = 1
	headerLen = 1
)

// ErrKeyMissing 表示已有数据库但找不到主密钥。此时绝不能生成新密钥，否则旧密文永久无法解密。
var ErrKeyMissing = errors.New("主密钥文件缺失，而数据库已存在；请恢复原密钥文件")

// Box 用 AES-256-GCM 加解密。
type Box struct{ aead cipher.AEAD }

func NewBox(key []byte) (*Box, error) {
	if len(key) != keySize {
		return nil, fmt.Errorf("主密钥长度必须为 %d 字节", keySize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

// Seal 加密。context 绑定密文的用途，形如 "frps_servers.auth_token:<id>"，防止密文被挪用到别处。
func (b *Box) Seal(context string, plain []byte) []byte {
	out := make([]byte, headerLen+b.aead.NonceSize(), headerLen+b.aead.NonceSize()+len(plain)+b.aead.Overhead())
	out[0] = formatV1
	nonce := out[headerLen:]
	rand.Read(nonce)
	return b.aead.Seal(out, nonce, plain, []byte(context))
}

// Open 解密，context 必须与加密时一致。
func (b *Box) Open(context string, sealed []byte) ([]byte, error) {
	n := headerLen + b.aead.NonceSize()
	if len(sealed) < n || sealed[0] != formatV1 {
		return nil, errors.New("密文格式无效")
	}
	plain, err := b.aead.Open(nil, sealed[headerLen:n], sealed[n:], []byte(context))
	if err != nil {
		return nil, errors.New("解密失败：密钥或用途不匹配")
	}
	return plain, nil
}

// LoadOrCreateKey 读取主密钥；仅当 allowCreate 为真（全新安装）时才生成。
//
// 已存在的密钥绝不会被覆盖：即使多个进程同时首次启动，也只有一个能发布，其余读取它的结果。
func LoadOrCreateKey(path string, allowCreate bool) ([]byte, error) {
	key, err := readKey(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return key, err
	}
	if !allowCreate {
		return nil, ErrKeyMissing
	}
	if err := publishKey(path); err != nil && !errors.Is(err, fs.ErrExist) {
		return nil, fmt.Errorf("创建主密钥: %w", err)
	}
	return readKey(path) // 始终以落盘的内容为准
}

func readKey(path string) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("主密钥 %s 不是普通文件", path)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("主密钥 %s 的权限为 %04o，其他用户可访问；请改为 0600", path, st.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(key) != keySize {
		return nil, fmt.Errorf("主密钥文件 %s 内容无效", path)
	}
	return key, nil
}

// publishKey 生成密钥并原子地放到 path；path 已存在时返回 fs.ErrExist。
func publishKey(path string) error {
	key := make([]byte, keySize)
	rand.Read(key)
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".secret-*") // 权限为 0600
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(base64.StdEncoding.EncodeToString(key) + "\n")
	if err := errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	// Link 在目标存在时失败，而 Rename 会覆盖它。
	if err := os.Link(tmp.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
