// Package logging 提供统一的结构化日志，并按字段名脱敏。
package logging

import (
	"fmt"
	"io"
	"log/slog"
	"strings"
)

const Redacted = "[已脱敏]"

var sensitive = []string{"token", "secret", "password", "passphrase", "authorization", "cookie", "credential", "enroll_code", "totp"}

// New 创建 JSON 日志。敏感信息仍不应写入 message；按字段名脱敏只是最后一道保险。
func New(w io.Writer, level string) (*slog.Logger, error) {
	var l slog.Level
	if err := l.UnmarshalText([]byte(level)); err != nil {
		return nil, fmt.Errorf("日志级别无效 %q: %w", level, err)
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: l, ReplaceAttr: redact})), nil
}

func redact(_ []string, a slog.Attr) slog.Attr {
	if IsSensitive(a.Key) {
		return slog.String(a.Key, Redacted)
	}
	return a
}

// IsSensitive 判断字段名是否应脱敏，审计日志与接口输出可复用。
func IsSensitive(key string) bool {
	key = strings.ToLower(key)
	for _, s := range sensitive {
		if strings.Contains(key, s) {
			return true
		}
	}
	return false
}
