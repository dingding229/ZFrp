package supervisor

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io"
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
	logDisabledFile   = "log-secrets.disabled"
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
	if _, err := os.Lstat(i.path(logDisabledFile)); errors.Is(err, os.ErrNotExist) && snapshot != nil && !snapshot.disabled {
		if file, err := os.Lstat(i.path(logSecretsFile)); err == nil && snapshot.matches(file) {
			return snapshot.values, nil
		}
	}
	return nil, &protocol.Error{Code: protocol.ErrLogSecretsUnavailable, Message: "历史日志凭据损坏或不可用，已停用该实例的日志读取"}
}

// Keep healthy credentials stable. Register the old value and its Basic
// encoding before atomically replacing invalid or mispermissioned files.
func (i *instance) loadAdminPassword() (string, error) {
	path := i.path(adminPasswordFile)
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil || !info.Mode().IsRegular():
		if err := i.disableLogSecrets(errors.New("无法核对旧管理口令")); err != nil {
			return "", err
		}
	default:
		raw, err := readAdminPassword(path)
		if err == nil && info.Mode().Perm() == 0o600 && validAdminPassword(raw) {
			return string(raw), nil
		}
		if err != nil {
			if err := i.disableLogSecrets(errors.New("无法读取旧管理口令")); err != nil {
				return "", err
			}
		} else if len(raw) > 0 {
			if err := i.recordLogSecrets(source{}, endpoint{User: localAdminUser, Password: string(raw)}); err != nil {
				return "", err
			}
		}
	}
	password := rand.Text()
	if err := writeFile(path, []byte(password)); err != nil {
		return "", errors.New("无法保存 frp 本地管理口令")
	}
	return password, nil
}

func readAdminPassword(path string) ([]byte, error) {
	const max = 4096
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, max+1))
	if len(raw) > max {
		return nil, errors.New("管理口令文件过大")
	}
	return raw, err
}

func validAdminPassword(raw []byte) bool {
	if len(raw) < 26 || len(raw) > 128 {
		return false
	}
	for _, r := range raw {
		if !(r >= 'A' && r <= 'Z' || r >= '2' && r <= '7') {
			return false
		}
	}
	return true
}

func (e endpoint) secrets() []string {
	if e.Password == "" {
		return nil
	}
	return []string{e.Password, base64.StdEncoding.EncodeToString([]byte(e.User + ":" + e.Password))}
}

// Called under the operation lock. Once history cannot be proven complete,
// no credentials may be used without a durable offline marker. The operator
// must discard all old logs before clearing it; newer credentials can outlive
// the current/previous directories while log reads are disabled.
func (i *instance) recordLogSecrets(src source, admin endpoint) error {
	if _, err := os.Lstat(i.path(logDisabledFile)); err == nil {
		return i.disableLogSecrets(nil)
	} else if !errors.Is(err, os.ErrNotExist) {
		return i.disableLogSecrets(err)
	}
	if snapshot := i.logSecrets.Load(); snapshot != nil && snapshot.disabled {
		return i.disableLogSecrets(errors.New("日志停用标记不可用"))
	}
	if err := i.rememberLogSecrets(src, admin); err != nil {
		return i.disableLogSecrets(err)
	}
	return nil
}

func (i *instance) disableLogSecrets(cause error) error {
	snapshot := i.logSecrets.Load()
	i.logSecrets.Store(&logSecretsState{disabled: true})
	if _, err := os.Lstat(i.path(logDisabledFile)); err == nil {
		// A previous atomic rename may have succeeded before directory sync failed.
		if err := syncDir(i.dir); err != nil {
			return errors.New("无法确认日志停用标记已持久保存，未使用新凭据")
		}
		return nil
	}
	if err := writeFile(i.path(logDisabledFile), []byte("discard all historical logs before clearing\n")); err != nil {
		return errors.New("无法持久保存日志停用标记，未使用新凭据")
	}
	if snapshot == nil || !snapshot.disabled {
		i.s.Log.Warn("已停用该实例的日志读取，frp 继续运行", "instance", i.id, "error", cause)
	}
	return nil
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
