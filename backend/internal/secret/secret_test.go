package secret

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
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

// 同时首次启动时，所有进程必须得到同一个、且与磁盘一致的密钥。
func TestLoadOrCreateKeyConcurrent(t *testing.T) {
	for range 20 {
		path := filepath.Join(t.TempDir(), "secret.key")
		keys := make([][]byte, 16)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range keys {
			wg.Go(func() {
				<-start
				k, err := LoadOrCreateKey(path, true)
				if err != nil {
					t.Error(err)
				}
				keys[i] = k
			})
		}
		close(start)
		wg.Wait()
		disk, err := LoadOrCreateKey(path, false)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range keys {
			if !bytes.Equal(k, disk) {
				t.Fatal("得到的密钥与磁盘不一致")
			}
		}
		if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".secret-*")); len(left) > 0 {
			t.Fatalf("残留临时文件 %v", left)
		}
	}
}

func TestReadKeyRejectsUnsafeFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret.key")
	if _, err := LoadOrCreateKey(path, true); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.key")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateKey(link, true); err == nil {
		t.Error("应拒绝符号链接")
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateKey(path, true); err == nil {
		t.Error("应拒绝其他用户可读的密钥")
	}
}
