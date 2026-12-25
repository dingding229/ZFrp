package secret

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestSealOpen(t *testing.T) {
	box, err := NewBox(bytes.Repeat([]byte{7}, keySize))
	if err != nil {
		t.Fatal(err)
	}
	sealed := box.Seal("a:1", []byte("token"))
	if bytes.Contains(sealed, []byte("token")) {
		t.Fatal("密文包含明文")
	}
	if got, err := box.Open("a:1", sealed); err != nil || string(got) != "token" {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := box.Open("a:2", sealed); err == nil {
		t.Fatal("用途不同时应解密失败")
	}
	if _, err := box.Open("a:1", nil); err == nil {
		t.Fatal("空密文应报错")
	}
}

func TestLoadOrCreateKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret.key")
	if _, err := LoadOrCreateKey(path, false); !errors.Is(err, ErrKeyMissing) {
		t.Fatalf("应拒绝生成密钥，得到 %v", err)
	}
	first, err := LoadOrCreateKey(path, true)
	if err != nil {
		t.Fatal(err)
	}
	second, err := LoadOrCreateKey(path, false)
	if err != nil || !bytes.Equal(first, second) {
		t.Fatalf("重复读取不一致: %v", err)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatalf("权限为 %v", st.Mode().Perm())
	}
}
