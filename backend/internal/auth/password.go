package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
)

const passwordPrefix = "$argon2id$v=19$m=65536,t=3,p=1$"

var raw64 = base64.RawStdEncoding.Strict()

func validPassword(field, value string) error {
	if n := utf8.RuneCountInString(value); n < 10 || n > 128 {
		return fieldError(field, "密码长度须为 10–128 字符")
	}
	return nil
}

func fieldError(field, message string) error {
	return apierr.Validation(apierr.FieldError{Field: field, Code: "invalid", Message: message})
}

func passwordKey(password string, salt []byte) []byte {
	return argon2.IDKey([]byte(password), salt, 3, 64*1024, 1, 32)
}

func hashPassword(password string) string {
	var salt [16]byte
	rand.Read(salt[:])
	key := passwordKey(password, salt[:])
	return passwordPrefix + raw64.EncodeToString(salt[:]) + "$" + raw64.EncodeToString(key)
}

func checkPassword(hash, password string) int {
	// 缺失用户或损坏哈希也执行同等成本的 KDF，但永不匹配。
	var dummySalt [16]byte
	var dummyKey [32]byte
	salt, key, valid := dummySalt[:], dummyKey[:], 0
	if tail, ok := strings.CutPrefix(hash, passwordPrefix); ok {
		s, k, split := strings.Cut(tail, "$")
		if split && len(s) == raw64.EncodedLen(16) && len(k) == raw64.EncodedLen(32) {
			decodedSalt, serr := raw64.DecodeString(s)
			decodedKey, kerr := raw64.DecodeString(k)
			if serr == nil && kerr == nil {
				salt, key, valid = decodedSalt, decodedKey, 1
			}
		}
	}
	return valid & subtle.ConstantTimeCompare(passwordKey(password, salt), key)
}

func (m *Module) acquirePassword(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	busy := apierr.New(http.StatusServiceUnavailable, "auth_busy", "登录服务繁忙，请稍后再试")
	select {
	case m.passwordAdmission <- struct{}{}:
	default:
		return busy
	}
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case m.passwordSlots <- struct{}{}:
		if err := ctx.Err(); err != nil {
			m.releasePassword()
			return err
		}
		return nil
	case <-timer.C:
		<-m.passwordAdmission
		return busy
	case <-ctx.Done():
		<-m.passwordAdmission
		return ctx.Err()
	}
}

func (m *Module) releasePassword() {
	<-m.passwordSlots
	<-m.passwordAdmission
}

func (m *Module) acquireForRequest(w http.ResponseWriter, r *http.Request) error {
	err := m.acquirePassword(r.Context())
	if err != nil && apierr.From(err).Code == "auth_busy" {
		w.Header().Set("Retry-After", "2")
	}
	return err
}
