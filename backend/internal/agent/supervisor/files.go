package supervisor

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

// source 是一次下发的原始内容，config.json 与 token 都由它生成。
type source struct {
	Kind      protocol.Kind `json:"kind"`
	Revision  int64         `json:"revision"`
	Digest    string        `json:"digest"`
	Version   string        `json:"version"`
	Asset     string        `json:"asset"` // 安装包的 SHA256，与版本一起确定程序所在目录
	Config    string        `json:"config"`
	AuthToken string        `json:"auth_token"`
}

// state 是 state.json 的内容。
type state struct {
	Kind            protocol.Kind         `json:"kind"`
	DesiredState    protocol.DesiredState `json:"desired_state"`
	Revision        int64                 `json:"revision"` // 当前生效的修订，0 表示没有
	Digest          string                `json:"digest"`
	Version         string                `json:"version"`
	HighestRevision int64                 `json:"highest_revision"`
	HighestSeq      int64                 `json:"highest_seq"`
	CommandID       string                `json:"command_id"` // HighestSeq 对应的命令；重发同一命令时据此继续
	Switching       *switching            `json:"switching,omitempty"`
	Last            *lastResult           `json:"last,omitempty"`
}

// switching 存在即表示目录与进程正在切换，启动时需要恢复。
type switching struct {
	CommandID   string `json:"command_id"`
	Revision    int64  `json:"revision"`
	HadPrevious bool   `json:"had_previous"`
	Upgrade     bool   `json:"upgrade,omitempty"`
	Login       bool   `json:"login,omitempty"`
}

// lastResult 保存最近一次下发的结果，命令重复到达时直接返回。
type lastResult struct {
	CommandID string          `json:"command_id"`
	Method    string          `json:"method"`
	Error     *protocol.Error `json:"error,omitempty"`
}

type removalStage string

const (
	stageRemoving removalStage = "removing" // 目录可能还在，须删除完才能执行后续命令
	stageDone     removalStage = "done"
)

// tombstone 记录正在移除或已移除的实例，使迟到的旧命令不会让它复活。不自动清理。
type tombstone struct {
	Stage           removalStage  `json:"stage"`
	Kind            protocol.Kind `json:"kind,omitempty"` // 本机从未有过该实例时为空
	Seq             int64         `json:"seq"`
	Revision        int64         `json:"revision"`
	CommandID       string        `json:"command_id"`
	CleanQuarantine bool          `json:"clean_quarantine,omitempty"` // 仅清理本次移除授权的隔离目录
}

func (t tombstone) report(id string) protocol.InstanceReport {
	return protocol.InstanceReport{InstanceID: id, Kind: t.Kind, State: protocol.StateStopped, DesiredState: protocol.DesiredStopped,
		HighestRevision: t.Revision, HighestSeq: t.Seq}
}

func readJSON(p string, v any) error {
	raw, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

func writeJSON(p string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeFile(p, raw)
}

// writeFile 以“临时文件 + fsync + 改名”写入，权限 0600。
func writeFile(p string, data []byte) error {
	dir := filepath.Dir(p)
	f, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), p); err != nil {
		return err
	}
	return syncDir(dir)
}

func syncDir(p string) error {
	d, err := os.Open(p)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

func exists(p string) (bool, error) {
	_, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}
