package alert

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/mail"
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
	ID, Name, Type       string
	Enabled              bool
	CreatedAt, UpdatedAt int64
	config               channelConfig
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
	return err == nil && a.Name == "" && a.Address == raw && !strings.ContainsAny(raw, "\r\n\x00")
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
	v := map[string]any{"id": c.ID, "name": c.Name, "type": c.Type, "enabled": c.Enabled, "created_at": store.FromMillis(c.CreatedAt), "updated_at": store.FromMillis(c.UpdatedAt)}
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

const channelCols = `id,name,type,enabled,created_at,updated_at,config_enc`

func (m *Module) scanChannel(scan func(...any) error) (channel, error) {
	var c channel
	var ciphertext []byte
	if err := scan(&c.ID, &c.Name, &c.Type, &c.Enabled, &c.CreatedAt, &c.UpdatedAt, &ciphertext); err != nil {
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
	err := m.DB.Tx(r.Context(), func(tx *sql.Tx) error { return m.saveChannel(r.Context(), tx, c, true) })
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
		if err = c.apply(p, false); err != nil {
			return err
		}
		c.UpdatedAt = store.Millis(time.Now())
		return m.saveChannel(r.Context(), tx, c, false)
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
		_, err = tx.ExecContext(ctx, `INSERT INTO alert_channels(`+channelCols+`) VALUES(?,?,?,?,?,?,?)`, c.ID, c.Name, c.Type, c.Enabled, c.CreatedAt, c.UpdatedAt, sealed)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE alert_channels SET name=?,enabled=?,updated_at=?,config_enc=? WHERE id=?`, c.Name, c.Enabled, c.UpdatedAt, sealed, c.ID)
	}
	return err
}
func (m *Module) deleteChannel(w http.ResponseWriter, r *http.Request) error {
	if err := m.DB.Tx(r.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(r.Context(), `UPDATE alert_deliveries SET status='failed',next_attempt_at=NULL,last_error='通知渠道已删除' WHERE channel_id=? AND status='pending'`, r.PathValue("id")); err != nil {
			return err
		}
		return deleteOne(r.Context(), tx, `DELETE FROM alert_channels WHERE id=?`, r.PathValue("id"), "通知渠道")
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
	if err = m.sender.send(r.Context(), c, notification{ID: id.New(id.Delivery), Kind: "test", Message: "ZFrp 通知渠道测试"}); err != nil {
		return apierr.New(502, "delivery_failed", err.Error())
	}
	w.WriteHeader(204)
	return nil
}
