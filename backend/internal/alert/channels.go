package alert

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/mail"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dingding229/ZFrp/backend/internal/apierr"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/id"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

type telegramConfig struct {
	ChatID   string `json:"chat_id"`
	BotToken string `json:"bot_token"`
}
type emailConfig struct {
	Host     string   `json:"host"`
	Port     int      `json:"port"`
	Security string   `json:"security"`
	Username string   `json:"username"`
	Password string   `json:"password"`
	From     string   `json:"from"`
	To       []string `json:"to"`
}
type webhookConfig struct {
	URL           string `json:"url"`
	SigningSecret string `json:"signing_secret"`
}
type channelConfig struct {
	Telegram *telegramConfig `json:"telegram,omitempty"`
	Email    *emailConfig    `json:"email,omitempty"`
	Webhook  *webhookConfig  `json:"webhook,omitempty"`
}
type channel struct {
	ID, Name, Type                       string
	Enabled                              bool
	LastError                            string
	LastErrorAt                          sql.NullInt64
	Blocked                              bool
	PauseUntil, PauseStarted             sql.NullInt64
	CreatedAt, UpdatedAt, ConfigRevision int64
	config                               channelConfig
}
type channelMetadata struct {
	Name     *string         `json:"name"`
	Enabled  *bool           `json:"enabled"`
	Telegram json.RawMessage `json:"telegram"`
	Email    json.RawMessage `json:"email"`
	Webhook  json.RawMessage `json:"webhook"`
}
type channelCreate struct {
	channelMetadata
	Type string `json:"type"`
}

func invalid(field, message string) error {
	return apierr.Validation(apierr.FieldError{Field: field, Code: "invalid", Message: message})
}
func readBody(r *http.Request, dst any) error {
	if err := httpapi.ReadJSON(r, dst); err != nil {
		// Unknown field names and decoder errors can contain credentials.
		if apierr.From(err).Status == http.StatusRequestEntityTooLarge {
			return err
		}
		return apierr.BadRequest("请求体不是有效的 JSON 或包含不支持的字段")
	}
	return nil
}
func validName(name string) bool {
	return strings.TrimSpace(name) != "" && utf8.RuneCountInString(name) <= 64 && !strings.ContainsAny(name, "\r\n\x00")
}
func validAddress(raw string) bool {
	a, err := mail.ParseAddress(raw)
	return err == nil && len(raw) <= 254 && a.Name == "" && a.Address == raw && !strings.ContainsAny(raw, "\r\n\x00")
}

func (c *channel) apply(p channelMetadata, create bool) error {
	if p.Name != nil {
		c.Name = *p.Name
	}
	if !validName(c.Name) {
		return invalid("name", "名称应为 1 至 64 个字符")
	}
	if p.Enabled != nil {
		c.Enabled = *p.Enabled
	}
	var oldEmail emailConfig
	if c.config.Email != nil {
		oldEmail = *c.config.Email
	}
	var oldURL string
	if c.config.Webhook != nil {
		oldURL = c.config.Webhook.URL
	}
	var raw json.RawMessage
	var dst any
	switch c.Type {
	case "telegram":
		if p.Email != nil || p.Webhook != nil {
			return invalid("telegram", "只能填写与渠道类型匹配的配置")
		}
		if c.config.Telegram == nil {
			c.config.Telegram = &telegramConfig{}
		}
		raw = p.Telegram
		dst = c.config.Telegram
	case "email":
		if p.Telegram != nil || p.Webhook != nil {
			return invalid("email", "只能填写与渠道类型匹配的配置")
		}
		if c.config.Email == nil {
			c.config.Email = &emailConfig{}
		}
		raw = p.Email
		dst = c.config.Email
	case "webhook":
		if p.Telegram != nil || p.Email != nil {
			return invalid("webhook", "只能填写与渠道类型匹配的配置")
		}
		if c.config.Webhook == nil {
			c.config.Webhook = &webhookConfig{}
		}
		raw = p.Webhook
		dst = c.config.Webhook
	default:
		return invalid("type", "不支持此渠道类型")
	}
	if raw != nil {
		if !strings.HasPrefix(string(raw), "{") {
			return invalid(c.Type, "配置必须是对象")
		}
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(dst); err != nil {
			return invalid(c.Type, "配置含未知字段或无效字段值")
		}
	} else if create {
		return invalid(c.Type, "缺少渠道配置")
	}
	if !create && raw != nil {
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(raw, &fields)
		// Match encoding/json's case-insensitive decoding so no spelling bypasses
		// the requirement. A null value never counts as explicitly resupplied.
		supplied := func(name string) bool {
			// Accept only a single, canonical key for a write-only credential.
			value, ok := fields[name]
			if !ok || len(value) == 0 || value[0] != '"' {
				return false
			}
			for key := range fields {
				if key != name && strings.EqualFold(key, name) {
					return false
				}
			}
			return true
		}
		if e := c.config.Email; e != nil && (e.Host != oldEmail.Host || e.Port != oldEmail.Port || e.Security != oldEmail.Security || e.Username != oldEmail.Username) && !supplied("password") {
			return invalid("email.password", "SMTP 主机、端口、安全模式或用户名变更时须重新提交密码；无认证时提交空字符串")
		}
		if h := c.config.Webhook; h != nil && h.URL != oldURL && !supplied("signing_secret") {
			return invalid("webhook.signing_secret", "Webhook 地址变更时须重新提交签名密钥；未启用签名时提交空字符串")
		}
	}
	switch c.Type {
	case "telegram":
		t := c.config.Telegram
		if strings.TrimSpace(t.ChatID) == "" {
			return invalid("telegram.chat_id", "需要 Telegram 聊天 ID")
		}
		if t.BotToken == "" || strings.ContainsAny(t.BotToken, "/\\?#% \t\r\n\x00") {
			return invalid("telegram.bot_token", "需要有效的 Telegram 机器人令牌")
		}
	case "email":
		e := c.config.Email
		if e.Host == "" || strings.ContainsAny(e.Host, "/\\@[] \t\r\n\x00") {
			return invalid("email.host", "填写 SMTP 主机名或 IP，不包含协议和端口")
		}
		if e.Port < 1 || e.Port > 65535 {
			return invalid("email.port", "端口应为 1 至 65535")
		}
		if e.Security != "tls" && e.Security != "starttls" && e.Security != "none" {
			return invalid("email.security", "选择 STARTTLS、TLS 或无加密")
		}
		if (e.Username == "") != (e.Password == "") || (e.Username != "" && (e.Security == "none" || strings.ContainsRune(e.Username, 0) || strings.ContainsRune(e.Password, 0))) {
			return invalid("email.password", "认证时需同时填写用户名、密码并启用 STARTTLS 或 TLS")
		}
		if !validAddress(e.From) {
			return invalid("email.from", "需要有效的发件地址")
		}
		if len(e.To) == 0 {
			return invalid("email.to", "至少填写一个收件地址")
		}
		for _, a := range e.To {
			if !validAddress(a) {
				return invalid("email.to", "需要有效的收件地址")
			}
		}
	case "webhook":
		if _, err := webhookURL(c.config.Webhook.URL); err != nil {
			return invalid("webhook.url", err.Error())
		}
	}
	return nil
}

func (c channel) view() map[string]any {
	v := map[string]any{"id": c.ID, "name": c.Name, "type": c.Type, "enabled": c.Enabled, "created_at": store.FromMillis(c.CreatedAt), "updated_at": store.FromMillis(c.UpdatedAt), "last_error": nil, "last_error_at": nil}
	if c.LastError != "" {
		v["last_error"] = c.LastError
		if c.LastErrorAt.Valid {
			v["last_error_at"] = store.FromMillis(c.LastErrorAt.Int64)
		}
	}
	switch c.Type {
	case "telegram":
		t := c.config.Telegram
		v[c.Type] = map[string]any{"chat_id": t.ChatID, "has_bot_token": t.BotToken != ""}
	case "email":
		e := c.config.Email
		v[c.Type] = map[string]any{"host": e.Host, "port": e.Port, "security": e.Security, "username": e.Username, "from": e.From, "to": e.To, "has_password": e.Password != ""}
	case "webhook":
		h := c.config.Webhook
		u, _ := webhookURL(h.URL)
		host := ""
		if u != nil {
			host = u.Hostname()
		}
		v[c.Type] = map[string]any{"url_host": host, "has_signing_secret": h.SigningSecret != ""}
	}
	return v
}

const channelCols = `id,name,type,enabled,created_at,updated_at,config_enc,last_error,config_blocked,pause_until,pause_started_at,config_revision,last_error_at`

func (m *Module) scanChannel(scan func(...any) error) (channel, error) {
	var c channel
	var ciphertext []byte
	if err := scan(&c.ID, &c.Name, &c.Type, &c.Enabled, &c.CreatedAt, &c.UpdatedAt, &ciphertext, &c.LastError, &c.Blocked, &c.PauseUntil, &c.PauseStarted, &c.ConfigRevision, &c.LastErrorAt); err != nil {
		return c, err
	}
	data, err := m.Secrets.Open("alert.channel:"+c.ID, ciphertext)
	if err != nil || json.Unmarshal(data, &c.config) != nil || (c.Type == "telegram" && c.config.Telegram == nil) || (c.Type == "email" && c.config.Email == nil) || (c.Type == "webhook" && c.config.Webhook == nil) {
		return c, errors.New("无法读取通知渠道配置，请检查面板主密钥或重新创建渠道")
	}
	return c, nil
}
func (m *Module) getChannel(ctx context.Context, q store.Querier, key string) (channel, error) {
	c, err := m.scanChannel(q.QueryRowContext(ctx, `SELECT `+channelCols+` FROM alert_channels WHERE id=?`, key).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		err = apierr.NotFound("通知渠道")
	}
	return c, err
}
func (m *Module) listChannels(w http.ResponseWriter, r *http.Request) error {
	rows, err := m.DB.QueryContext(r.Context(), `SELECT `+channelCols+` FROM alert_channels ORDER BY name,id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		c, err := m.scanChannel(rows.Scan)
		if err != nil {
			return err
		}
		out = append(out, c.view())
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return httpapi.WriteJSON(w, 200, map[string]any{"items": out})
}
func (m *Module) createChannel(w http.ResponseWriter, r *http.Request) error {
	var p channelCreate
	if err := readBody(r, &p); err != nil {
		return err
	}
	now := store.Millis(time.Now())
	c := channel{ID: id.New(id.Channel), Type: p.Type, Enabled: true, CreatedAt: now, UpdatedAt: now}
	if err := c.apply(p.channelMetadata, true); err != nil {
		return err
	}
	err := m.DB.Tx(r.Context(), func(tx *sql.Tx) error {
		if err := m.saveChannel(r.Context(), tx, c, true); err != nil {
			return err
		}
		return m.audit(r.Context(), tx, "create", "alert_channel", c.ID, c.Type, c.Enabled, false, nil)
	})
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, 201, c.view())
}
func (m *Module) updateChannel(w http.ResponseWriter, r *http.Request) error {
	var p channelMetadata
	if err := readBody(r, &p); err != nil {
		return err
	}
	if p.Name == nil && p.Enabled == nil && p.Telegram == nil && p.Email == nil && p.Webhook == nil {
		return apierr.BadRequest("至少提供一个修改字段")
	}
	var c channel
	err := m.DB.Tx(r.Context(), func(tx *sql.Tx) error {
		var err error
		c, err = m.getChannel(r.Context(), tx, r.PathValue("id"))
		if err != nil {
			return err
		}
		var oldRecipients []string
		if c.config.Email != nil {
			oldRecipients = slices.Clone(c.config.Email.To)
		}
		if err = c.apply(p, false); err != nil {
			return err
		}
		c.UpdatedAt = max(store.Millis(time.Now()), c.UpdatedAt+1)
		if p.Telegram != nil || p.Email != nil || p.Webhook != nil {
			c.LastError = ""
			c.LastErrorAt = sql.NullInt64{}
			c.Blocked = false
			if c.config.Email != nil {
				oldOrder, newOrder := slices.Clone(oldRecipients), slices.Clone(c.config.Email.To)
				slices.Sort(oldOrder)
				slices.Sort(newOrder)
				if slices.Equal(oldOrder, newOrder) {
					// Keep ordinal-based receipts valid on a reorder or a
					// credential/endpoint update that keeps the recipients.
					c.config.Email.To = oldRecipients
				} else {
					c.ConfigRevision++
				}
			}
			c.PauseUntil, c.PauseStarted = sql.NullInt64{}, sql.NullInt64{}
			if _, err := tx.ExecContext(r.Context(), `UPDATE alert_channels SET error_sticky=0,fresh_until=NULL WHERE id=?`, c.ID); err != nil {
				return err
			}
		}
		if err := m.saveChannel(r.Context(), tx, c, false); err != nil {
			return err
		}
		if c.Enabled && (p.Telegram != nil || p.Email != nil || p.Webhook != nil || p.Enabled != nil) {
			if err := readyPending(r.Context(), tx, c.ID, c.UpdatedAt, time.Now()); err != nil {
				return err
			}
		}
		return m.audit(r.Context(), tx, "update", "alert_channel", c.ID, c.Type, c.Enabled, false, p.fields())
	})
	if err != nil {
		return err
	}
	return httpapi.WriteJSON(w, 200, c.view())
}
func (m *Module) saveChannel(ctx context.Context, tx *sql.Tx, c channel, create bool) error {
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM alert_channels WHERE name=? AND id<>?)`, c.Name, c.ID).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return apierr.Conflict("channel_name_conflict", "通知渠道名称已存在")
	}
	raw, err := json.Marshal(c.config)
	if err != nil {
		return errors.New("无法保存通知渠道配置")
	}
	sealed := m.Secrets.Seal("alert.channel:"+c.ID, raw)
	if create {
		_, err = tx.ExecContext(ctx, `INSERT INTO alert_channels(`+channelCols+`) VALUES(?,?,?,?,?,?,?,?,?,NULL,NULL,0,NULL)`, c.ID, c.Name, c.Type, c.Enabled, c.CreatedAt, c.UpdatedAt, sealed, c.LastError, c.Blocked)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE alert_channels SET name=?,enabled=?,updated_at=?,config_enc=?,config_revision=?,last_error=?,last_error_at=?,config_blocked=?,pause_until=?,pause_started_at=?,probe_until=CASE WHEN ? THEN probe_until ELSE NULL END,probe_started_at=CASE WHEN ? THEN probe_started_at ELSE NULL END WHERE id=?`, c.Name, c.Enabled, c.UpdatedAt, sealed, c.ConfigRevision, c.LastError, c.LastErrorAt, c.Blocked, c.PauseUntil, c.PauseStarted, c.Blocked, c.Blocked, c.ID)
	}
	return err
}
func (m *Module) deleteChannel(w http.ResponseWriter, r *http.Request) error {
	if err := m.DB.Tx(r.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(r.Context(), `UPDATE alert_deliveries SET status='failed',next_attempt_at=NULL,last_error='通知渠道已删除' WHERE channel_id=? AND status='pending'`, r.PathValue("id")); err != nil {
			return err
		}
		c := channel{ID: r.PathValue("id")}
		err := tx.QueryRowContext(r.Context(), `SELECT type,enabled FROM alert_channels WHERE id=?`, c.ID).Scan(&c.Type, &c.Enabled)
		if errors.Is(err, sql.ErrNoRows) {
			return apierr.NotFound("通知渠道")
		}
		if err != nil {
			return err
		}
		if err := deleteOne(r.Context(), tx, `DELETE FROM alert_channels WHERE id=?`, c.ID, "通知渠道"); err != nil {
			return err
		}
		return m.audit(r.Context(), tx, "delete", "alert_channel", c.ID, c.Type, c.Enabled, false, nil)
	}); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}
func deleteOne(ctx context.Context, q store.Querier, stmt, key, what string) error {
	res, err := q.ExecContext(ctx, stmt, key)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return apierr.NotFound(what)
	}
	return err
}
func (m *Module) testChannel(w http.ResponseWriter, r *http.Request) error {
	c, err := m.getChannel(r.Context(), m.DB, r.PathValue("id"))
	if err != nil {
		return err
	}
	// A test is an external send too; persist the audit intent before making it.
	if err := m.audit(r.Context(), nil, "test", "alert_channel", c.ID, c.Type, c.Enabled, false, nil); err != nil {
		return err
	}
	now := time.Now()
	if c.PauseUntil.Valid && (!c.PauseStarted.Valid || c.PauseStarted.Int64 <= store.Millis(now)) && c.PauseUntil.Int64 > store.Millis(now) && c.PauseUntil.Int64 <= store.Millis(now.Add(deliveryHorizon)) {
		return apierr.New(502, "delivery_failed", "此通知渠道仍处于限流暂停期间")
	}
	result := m.sender.send(r.Context(), c, notification{ID: id.New(id.Delivery), Kind: "test", Message: "ZFrp 通知渠道测试"})
	if err := m.DB.Tx(r.Context(), func(tx *sql.Tx) error {
		now := time.Now()
		if err := m.saveChannelResult(r.Context(), tx, c.ID, c.UpdatedAt, result, now, true); err != nil {
			return err
		}
		if acceptedDelivery(result) {
			return readyPending(r.Context(), tx, c.ID, c.UpdatedAt, now)
		}
		return nil
	}); err != nil {
		return err
	}
	if result != nil && result.class != deliveryPartialRetry {
		_ = m.audit(r.Context(), nil, "test_failed", "alert_channel", c.ID, c.Type, c.Enabled, true, nil)
		return apierr.New(502, "delivery_failed", result.Error())
	}
	w.WriteHeader(204)
	return nil
}

// Releasing per-item backoff never changes the channel pause, an active
// lease, group membership or the interval between split messages.
func readyPending(ctx context.Context, q store.Querier, key string, version int64, now time.Time) error {
	_, err := q.ExecContext(ctx, `UPDATE alert_deliveries SET next_attempt_at=min(next_attempt_at,?)
 WHERE status='pending' AND channel_id=? AND EXISTS(SELECT 1 FROM alert_channels WHERE id=? AND updated_at=?)`, store.Millis(now), key, key, version)
	return err
}

func (p channelMetadata) fields() []string {
	fields := []string{}
	for _, f := range []struct {
		name string
		set  bool
	}{{"name", p.Name != nil}, {"enabled", p.Enabled != nil}, {"telegram", p.Telegram != nil}, {"email", p.Email != nil}, {"webhook", p.Webhook != nil}} {
		if f.set {
			fields = append(fields, f.name)
		}
	}
	return fields
}
