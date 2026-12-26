package supervisor

import (
	"context"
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

const logSecretsFile = "log-secrets.json"

func (i *instance) readLogSecrets(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	snapshot := i.logSecrets.Load()
	if snapshot == nil {
		return nil, errors.New("历史日志凭据不可用")
	}
	return *snapshot, nil
}

// Called with the instance operation serialized, before any process can log a
// new configuration or local admin password. The file stays private and spans
// agent restarts. Values remain until the instance and its retained logs go away.
func (i *instance) rememberLogSecrets(src source, admin endpoint) error {
	snapshot := i.logSecrets.Load()
	var old []string
	if snapshot != nil {
		old = *snapshot
	} else {
		if err := readJSON(i.path(logSecretsFile), &old); err != nil && !errors.Is(err, os.ErrNotExist) {
			return errors.New("无法读取历史日志凭据")
		}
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
	if admin.Password != "" {
		add(admin.Password)
		add(base64.StdEncoding.EncodeToString([]byte(admin.User + ":" + admin.Password)))
	}
	next := make([]string, 0, len(values))
	for value := range values {
		next = append(next, value)
	}
	slices.Sort(next)
	if !slices.Equal(next, old) {
		if err := writeJSON(i.path(logSecretsFile), next); err != nil {
			return errors.New("无法保存历史日志凭据")
		}
	}
	i.logSecrets.Store(&next)
	return nil
}
