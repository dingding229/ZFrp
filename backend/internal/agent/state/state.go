// Package state 负责 agent 本地文件的原子读写。目录布局见 docs/agent-protocol.md。
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
)

// Dir 是 agent 的状态目录。
type Dir string

// Open 创建状态目录（0700）。目录中含节点密钥与 frp token，其他用户不得读取。
func Open(path string) (Dir, error) {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return "", fmt.Errorf("创建状态目录: %w", err)
	}
	if err := os.Chmod(path, 0o700); err != nil {
		return "", fmt.Errorf("设置状态目录权限: %w", err)
	}
	return Dir(path), nil
}

func (d Dir) Path(elem ...string) string {
	return filepath.Join(append([]string{string(d)}, elem...)...)
}

// WriteFile 以“临时文件 + fsync + 改名”写入，权限 0600。中途断电时保留旧内容或新内容，不会只写一半。
//
// 返回错误不代表没有写入：改名成功而同步目录失败时，新内容已经可见，只是断电后可能退回旧内容。
// 调用方应当用同样的内容重试，而不是假定磁盘上仍是旧内容。
func WriteFile(path string, data []byte) (err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*") // CreateTemp 权限为 0600
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			os.Remove(tmp.Name())
		}
	}()
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return SyncDir(dir)
}

// SyncDir 让目录项的改动（改名、删除）落盘。
func SyncDir(dir string) error {
	if runtime.GOOS == "windows" { // 不支持对目录 fsync
		return nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func WriteJSON(path string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFile(path, raw)
}

// ErrCorrupt 表示文件可以读取，但内容不是预期的 JSON。
var ErrCorrupt = errors.New("内容损坏")

// ReadJSON 读取文件；不存在时返回 false 而不是错误。
func ReadJSON(path string, v any) (bool, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return false, fmt.Errorf("%s %w: %w", path, ErrCorrupt, err)
	}
	return true, nil
}
