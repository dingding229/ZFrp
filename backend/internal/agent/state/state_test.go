package state

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteJSON(t *testing.T) {
	d, err := Open(filepath.Join(t.TempDir(), "a", "b"))
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(string(d)); st.Mode().Perm() != 0o700 {
		t.Fatalf("目录权限 %v", st.Mode().Perm())
	}
	path := d.Path("x.json")
	var got map[string]int
	if found, err := ReadJSON(path, &got); found || err != nil {
		t.Fatalf("文件不存在时 found=%v err=%v", found, err)
	}
	for i := range 2 {
		if err := WriteJSON(path, map[string]int{"a": i}); err != nil {
			t.Fatal(err)
		}
	}
	if found, err := ReadJSON(path, &got); !found || err != nil || got["a"] != 1 {
		t.Fatalf("%v %v %v", found, err, got)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Fatalf("文件权限 %v", st.Mode().Perm())
	}
	if files, _ := os.ReadDir(string(d)); len(files) != 1 {
		t.Fatalf("残留临时文件: %v", files)
	}
	if err := os.WriteFile(path, []byte(`{"a":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadJSON(path, &got); err == nil {
		t.Fatal("损坏的文件应报错")
	}
}

// 写入失败时旧内容必须完好。
func TestWriteFailureKeepsOldContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x")
	if err := WriteFile(path, []byte("old")); err != nil {
		t.Fatal(err)
	}
	if err := WriteJSON(path, func() {}); err == nil {
		t.Fatal("无法序列化时应报错")
	}
	if b, _ := os.ReadFile(path); string(b) != "old" {
		t.Fatalf("旧内容被破坏: %q", b)
	}
}
