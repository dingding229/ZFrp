package supervisor

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"slices"

	"github.com/dingding229/ZFrp/backend/internal/agent/frplog"
	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

// LogSource only resolves an instance currently managed by this supervisor.
func (s *Supervisor) LogSource(ctx context.Context, id string) (frplog.Source, error) {
	select {
	case <-ctx.Done():
		return frplog.Source{}, ctx.Err()
	case <-s.Started():
	}
	s.mu.Lock()
	i := s.instances[id]
	s.mu.Unlock()
	if i == nil {
		return frplog.Source{}, &protocol.Error{Code: protocol.ErrInstanceNotFound, Message: "实例不存在"}
	}
	if _, err := i.readLogSecrets(ctx); err != nil {
		return frplog.Source{}, err
	}
	return frplog.Source{Path: i.logPath(), ReadSecrets: func(ctx context.Context) ([]string, error) {
		s.mu.Lock()
		current := s.instances[id]
		s.mu.Unlock()
		if current != i {
			return nil, &protocol.Error{Code: protocol.ErrInstanceNotFound, Message: "实例已移除"}
		}
		return i.readLogSecrets(ctx)
	}}, nil
}

const (
	logSecretsFile    = "log-secrets.json"
	adminPasswordFile = "admin-password"
	localAdminUser    = "zfrp"
)

type logSecretsState struct {
	values   []string
	file     os.FileInfo
	disabled bool
}

func (s *logSecretsState) matches(file os.FileInfo) bool {
	return s.file != nil && os.SameFile(s.file, file) && s.file.Size() == file.Size() && s.file.ModTime() == file.ModTime() && file.Mode().Perm() == 0o600
}

func (i *instance) readLogSecrets(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	snapshot := i.logSecrets.Load()
	if snapshot != nil && !snapshot.disabled {
		if file, err := os.Lstat(i.path(logSecretsFile)); err == nil && snapshot.matches(file) {
			return snapshot.values, nil
		}
	}
	return nil, &protocol.Error{Code: protocol.ErrLogSecretsUnavailable, Message: "历史日志凭据损坏或不可用，已停用该实例的日志读取"}
}

// A missing password means this is the first launch with a persistent local
// credential. Only generate it after the redaction registry has been initialized
// or disabled. Never rotate a valid existing value on ordinary frp restarts.
func (i *instance) loadAdminPassword() (string, error) {
	path := i.path(adminPasswordFile)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		password := rand.Text()
		if err := writeFile(path, []byte(password)); err != nil {
			return "", errors.New("无法保存 frp 本地管理口令")
		}
		return password, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return "", errors.New("frp 本地管理口令文件不可用或权限不是 0600")
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) < 26 || len(raw) > 128 {
		return "", errors.New("无法读取 frp 本地管理口令")
	}
	for _, r := range raw {
		if !(r >= 'A' && r <= 'Z' || r >= '2' && r <= '7') {
			return "", errors.New("frp 本地管理口令格式无效")
		}
	}
	return string(raw), nil
}

func (e endpoint) secrets() []string {
	if e.Password == "" {
		return nil
	}
	return []string{e.Password, base64.StdEncoding.EncodeToString([]byte(e.User + ":" + e.Password))}
}

// Called under the instance operation lock. Lost history disables the log
// data plane, not the frp data plane; leave the file alone for recovery. Never
// rebuild a damaged registry from only the credentials we can still see.
func (i *instance) recordLogSecrets(src source, admin endpoint) {
	if snapshot := i.logSecrets.Load(); snapshot != nil && snapshot.disabled {
		return
	}
	if err := i.rememberLogSecrets(src, admin); err != nil {
		i.logSecrets.Store(&logSecretsState{disabled: true})
		i.s.Log.Warn("已停用该实例的日志读取，frp 继续运行", "instance", i.id, "error", err)
	}
}

func (i *instance) rememberLogSecrets(src source, admin endpoint) error {
	snapshot := i.logSecrets.Load()
	var old []string
	file, err := os.Lstat(i.path(logSecretsFile))
	if snapshot != nil {
		if err != nil || !snapshot.matches(file) {
			return errors.New("历史日志凭据文件已丢失或被修改")
		}
		old = snapshot.values
	} else if errors.Is(err, os.ErrNotExist) {
		if _, err := os.Lstat(i.path(adminPasswordFile)); !errors.Is(err, os.ErrNotExist) {
			return errors.New("历史日志凭据文件已丢失，不从当前配置重建")
		}
		file = nil // legacy instance or brand new instance
	} else if err != nil || !file.Mode().IsRegular() || file.Mode().Perm() != 0o600 {
		return errors.New("历史日志凭据文件不可用或权限不是 0600")
	} else if err := readJSON(i.path(logSecretsFile), &old); err != nil || old == nil {
		return errors.New("log-secrets.json 损坏，不从当前配置重建")
	}
	values := make(map[string]struct{}, len(old))
	add := func(value string) {
		if value != "" {
			values[value] = struct{}{}
		}
	}
	addConfig := func(raw string) error {
		cfg, err := parseConfig(raw)
		if err != nil {
			return errors.New("无法识别日志配置中的凭据")
		}
		walkSecrets(cfg, false, add)
		if web, ok := cfg["webServer"].(map[string]any); ok {
			user, _ := web["user"].(string)
			pass, _ := web["password"].(string)
			if pass != "" {
				add(base64.StdEncoding.EncodeToString([]byte(user + ":" + pass)))
			}
		}
		return nil
	}
	for _, value := range old {
		add(value)
	}
	if snapshot == nil {
		for _, dir := range []string{"current", "previous", "candidate", trashPrefix + "current", trashPrefix + "previous"} {
			var previous source
			if err := readJSON(i.path(dir, "source.json"), &previous); err == nil {
				add(previous.AuthToken)
				if err := addConfig(previous.Config); err != nil {
					return err
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return errors.New("无法读取已有日志配置中的凭据")
			}
			raw, err := os.ReadFile(i.path(dir, "config.json"))
			if err == nil {
				if err := addConfig(string(raw)); err != nil {
					return err
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return errors.New("无法读取已有日志配置中的凭据")
			}
		}
	}
	add(src.AuthToken)
	if src.Config != "" {
		if err := addConfig(src.Config); err != nil {
			return err
		}
	}
	for _, value := range admin.secrets() {
		add(value)
	}
	next := make([]string, 0, len(values))
	for value := range values {
		next = append(next, value)
	}
	slices.Sort(next)
	if file == nil || !slices.Equal(next, old) {
		if err := writeJSON(i.path(logSecretsFile), next); err != nil {
			return errors.New("无法保存历史日志凭据")
		}
		var err error
		file, err = os.Lstat(i.path(logSecretsFile))
		if err != nil {
			return errors.New("无法确认历史日志凭据已保存")
		}
	}
	i.logSecrets.Store(&logSecretsState{values: next, file: file})
	return nil
}
