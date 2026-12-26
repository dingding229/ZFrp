package settings

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // 容器无系统 tzdata 时也能加载 IANA 时区。

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

const prefix = "general."

func defaults() Settings {
	return Settings{Timezone: "UTC", EventRetentionDays: 30, AuditRetentionDays: 90, HourlyStatsDays: 30, DailyStatsDays: 365}
}

var settingNames = []string{"public_url", "timezone", "frp_download_mirror", "event_retention_days", "audit_retention_days", "hourly_stats_days", "daily_stats_days"}

func (s *Settings) ptr(field string) any {
	switch field {
	case "public_url":
		return &s.PublicURL
	case "timezone":
		return &s.Timezone
	case "frp_download_mirror":
		return &s.FRPDownloadMirror
	case "event_retention_days":
		return &s.EventRetentionDays
	case "audit_retention_days":
		return &s.AuditRetentionDays
	case "hourly_stats_days":
		return &s.HourlyStatsDays
	case "daily_stats_days":
		return &s.DailyStatsDays
	default:
		return nil
	}
}

func (m *Module) load(ctx context.Context, q store.Querier) (Settings, error) {
	s := defaults()
	rows, err := q.QueryContext(ctx, `SELECT key, value FROM settings WHERE key >= 'general.' AND key < 'general/'`)
	if err != nil {
		return Settings{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return Settings{}, err
		}
		field := strings.TrimPrefix(key, prefix)
		candidate := s
		if dest := candidate.ptr(field); dest != nil {
			if err := decodeField(field, []byte(value), dest); err != nil {
				if m.Log != nil {
					m.Log.WarnContext(ctx, "忽略无效的存量设置并使用默认值", "field", field)
				}
				continue
			}
			s = candidate
		}
	}
	return s, rows.Err()
}

// Get 返回生效设置；仅供服务调用的安装地址会回退到启动配置。
func (m *Module) Get(ctx context.Context) (Settings, error) {
	return m.GetFrom(ctx, m.DB)
}

// GetFrom 读取同一连接或事务中的生效设置，不另取数据库连接。
func (m *Module) GetFrom(ctx context.Context, q store.Querier) (Settings, error) {
	s, err := m.load(ctx, q)
	if err == nil && s.PublicURL == "" && m.PublicURL != nil {
		s.PublicURL = m.PublicURL.String()
	}
	return s, err
}

// Location 返回用于日报、按天总览和定时任务的面板时区；缺省 UTC。
func (m *Module) Location(ctx context.Context) (*time.Location, error) {
	s, err := m.Get(ctx)
	if err != nil {
		return nil, err
	}
	return time.LoadLocation(s.Timezone)
}

func (m *Module) get(w http.ResponseWriter, r *http.Request) error {
	// 管理界面读取存储值，空字符串表示使用启动配置。
	s, err := m.load(r.Context(), m.DB)
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, s)
}

func validation(field, msg string) error {
	return apierr.Validation(apierr.FieldError{Field: field, Code: "invalid", Message: msg})
}

func decodeField(field string, raw []byte, dest any) error {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, dest) != nil {
		return validation(field, "字段类型无效")
	}
	switch value := dest.(type) {
	case *string:
		switch field {
		case "timezone":
			if *value != "" && *value != "Local" && len(*value) <= 128 {
				if _, err := time.LoadLocation(*value); err == nil {
					return nil
				}
			}
			return validation(field, "请输入有效的 IANA 时区")
		case "public_url", "frp_download_mirror":
			if !validURL(*value) {
				return validation(field, "地址须为不含凭证、查询或片段的 HTTP(S) 绝对 URL，或留空")
			}
		}
	case *int:
		max := 3650
		if field == "hourly_stats_days" {
			max = 365
		}
		if *value < 1 || *value > max {
			return validation(field, "保留天数超出允许范围")
		}
	}
	return nil
}

func validURL(raw string) bool {
	if raw == "" {
		return true
	}
	if len(raw) > 2048 || strings.ContainsAny(raw, "\r\n\t \\#") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Opaque != "" || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.HasSuffix(u.Host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		return err == nil && n >= 1 && n <= 65535
	}
	return true
}

func (m *Module) patch(w http.ResponseWriter, r *http.Request) error {
	var patch map[string]json.RawMessage
	if err := httpapi.ReadJSON(r, &patch); err != nil {
		return err
	}
	if len(patch) == 0 {
		return apierr.BadRequest("至少提供一个设置字段")
	}
	for field := range patch {
		if !slices.Contains(settingNames, field) {
			return apierr.BadRequest("请求包含未知设置字段")
		}
	}
	ctx := r.Context()
	var s Settings
	err := m.DB.Tx(ctx, func(tx *sql.Tx) error {
		var err error
		s, err = m.load(ctx, tx)
		if err != nil {
			return err
		}
		fields := make([]string, 0, len(patch))
		now := store.Millis(time.Now())
		for _, field := range settingNames {
			raw, ok := patch[field]
			if !ok {
				continue
			}
			dest := s.ptr(field)
			if err := decodeField(field, raw, dest); err != nil {
				return err
			}
			value, err := json.Marshal(dest)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO settings (key, value, updated_at) VALUES (?, ?, ?)
				ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, prefix+field, string(value), now); err != nil {
				return err
			}
			fields = append(fields, field)
		}
		return m.Audit.Record(ctx, tx, auth.AuditEntry{Actor: "admin", Action: "settings.update", TargetType: "settings", Detail: map[string]any{"fields": fields}})
	})
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, http.StatusOK, s)
}
