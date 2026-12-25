package logging

import (
	"bytes"
	"strings"
	"testing"
)

func TestRedact(t *testing.T) {
	var buf bytes.Buffer
	log, err := New(&buf, "info")
	if err != nil {
		t.Fatal(err)
	}
	log.WithGroup("frps").Info("x", "auth_token", "hunter2", "Password", "hunter2", "name", "ok")
	if s := buf.String(); strings.Contains(s, "hunter2") || !strings.Contains(s, `"name":"ok"`) {
		t.Fatalf("脱敏结果不符: %s", s)
	}
	if _, err := New(&buf, "loud"); err == nil {
		t.Fatal("应拒绝无效级别")
	}
}
