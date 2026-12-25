package alert

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"

	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/smtp"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const sendTimeout = 10 * time.Second

// Only locally authored diagnostics cross the transport boundary. Never return raw
// provider responses, request URLs, SMTP replies or wrapped network errors.
var errWebhookIP = errors.New("Webhook 目标不是允许的公网地址，请检查域名解析及地址")
var errWebhookDNS = errors.New("Webhook 域名解析失败，请检查 DNS")

var blockedNetworks = func() []netip.Prefix {
	raw := []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "168.63.129.16/32", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20"}
	out := make([]netip.Prefix, 0, len(raw))
	for _, s := range raw {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()
var globalV6 = netip.MustParsePrefix("2000::/3")

func publicIP(ip netip.Addr) bool {
	if ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || (ip.Is6() && !globalV6.Contains(ip)) {
		return false
	}
	for _, p := range blockedNetworks {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// Resolve once, reject the whole answer if any address is forbidden, and pass
// only validated numeric addresses to the dialer. TLS still verifies the URL host.
func guardedDial(resolve func(context.Context, string, string) ([]netip.Addr, error), dial func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, errWebhookDNS
		}
		var ips []netip.Addr
		if ip, err := netip.ParseAddr(host); err == nil {
			ips = []netip.Addr{ip}
		} else {
			ips, err = resolve(ctx, "ip", host)
			if err != nil || len(ips) == 0 {
				return nil, errWebhookDNS
			}
		}
		for _, ip := range ips {
			if !publicIP(ip) {
				return nil, errWebhookIP
			}
		}
		for _, ip := range ips {
			conn, err := dial(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			if err == nil {
				return conn, nil
			}
			if ctx.Err() != nil {
				break
			}
		}
		return nil, errors.New("Webhook 无法连接，请检查目标端口或网络")
	}
}

func webhookURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u == nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || u.Fragment != "" || strings.Contains(u.Hostname(), "%") {
		return nil, errors.New("Webhook 需要有效的 HTTP(S) 地址，不能包含用户信息、区域标识或片段")
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return nil, errors.New("Webhook 端口无效")
		}
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && !publicIP(ip) {
		return nil, errWebhookIP
	}
	return u, nil
}

type notification struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	RuleType   string `json:"rule_type,omitempty"`
	TargetType string `json:"target_type,omitempty"`
	TargetID   string `json:"target_id,omitempty"`
	Message    string `json:"message"`
}

type deliverySender struct {
	webhook, telegram *http.Client
	telegramBase      string
	smtpTLS           *tls.Config // tests can trust a private fixture CA; production uses system roots
}

func newSender() deliverySender {
	d := &net.Dialer{Timeout: sendTimeout}
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return deliverySender{
		webhook:      &http.Client{Transport: &http.Transport{DialContext: guardedDial(net.DefaultResolver.LookupNetIP, d.DialContext), DisableKeepAlives: true}, CheckRedirect: noRedirect, Timeout: sendTimeout},
		telegram:     &http.Client{Transport: &http.Transport{DialContext: d.DialContext, IdleConnTimeout: 30 * time.Second}, CheckRedirect: noRedirect, Timeout: sendTimeout},
		telegramBase: "https://api.telegram.org",
	}
}

func (s deliverySender) send(ctx context.Context, c channel, n notification) error {
	ctx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	switch c.Type {
	case "webhook":
		u, err := webhookURL(c.config.Webhook.URL)
		if err != nil {
			return err
		}
		b, _ := json.Marshal(n)
		sig := ""
		if key := c.config.Webhook.SigningSecret; key != "" {
			mac := hmac.New(sha256.New, []byte(key))
			mac.Write(b)
			sig = hex.EncodeToString(mac.Sum(nil))
		}
		return post(ctx, s.webhook, "Webhook", u.String(), b, sig)
	case "telegram":
		cfg := c.config.Telegram
		b, _ := json.Marshal(map[string]string{"chat_id": cfg.ChatID, "text": n.Message})
		return post(ctx, s.telegram, "Telegram", s.telegramBase+"/bot"+url.PathEscape(cfg.BotToken)+"/sendMessage", b, "")
	case "email":
		return s.sendMail(ctx, *c.config.Email, n.Message)
	}
	return errors.New("未知的通知渠道")
}

func post(ctx context.Context, client *http.Client, provider, endpoint string, b []byte, sig string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return errors.New(provider + " 地址无效")
	}
	req.Header.Set("Content-Type", "application/json")
	if sig != "" {
		req.Header.Set("X-ZFrp-Signature", sig)
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errWebhookIP) {
			return errWebhookIP
		}
		if errors.Is(err, errWebhookDNS) {
			return errWebhookDNS
		}
		return errors.New(provider + " 连接失败，请检查网络、端口和 TLS 证书")
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return errors.New(provider + " 不跟随重定向，请填写最终接收地址")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if provider == "Telegram" && (resp.StatusCode == 400 || resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 404) {
			return fmt.Errorf("Telegram 返回 HTTP %d，请检查机器人令牌、聊天 ID 和机器人权限", resp.StatusCode)
		}
		return fmt.Errorf("%s 返回 HTTP %d，请检查接收服务", provider, resp.StatusCode)
	}
	if provider == "Telegram" {
		var result struct {
			OK bool `json:"ok"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&result) != nil || !result.OK {
			return errors.New("Telegram 未确认发送，请检查机器人、聊天及发送权限")
		}
	}
	return nil
}

func (s deliverySender) sendMail(ctx context.Context, c emailConfig, message string) error {
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
	if err != nil {
		return errors.New("无法连接 SMTP，请检查主机、端口和网络")
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	conn.SetDeadline(deadline)
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: c.Host}
	if s.smtpTLS != nil {
		tlsConfig = s.smtpTLS.Clone()
		tlsConfig.ServerName = c.Host
	}
	var wire net.Conn = conn
	if c.Security == "tls" {
		tc := tls.Client(conn, tlsConfig)
		if err := tc.HandshakeContext(ctx); err != nil {
			return errors.New("SMTP TLS 握手失败，请检查端口和证书")
		}
		wire = tc
	}
	client, err := smtp.NewClient(wire, c.Host)
	if err != nil {
		return errors.New("SMTP 握手失败，请检查端口和安全模式")
	}
	defer client.Close()
	if c.Security == "starttls" {
		if err := client.StartTLS(tlsConfig); err != nil {
			return errors.New("SMTP STARTTLS 失败，请检查服务器支持和证书")
		}
	}
	if c.Username != "" {
		if c.Security == "none" {
			return errors.New("SMTP 认证必须启用 STARTTLS 或 TLS")
		}
		if err := client.Auth(smtp.PlainAuth("", c.Username, c.Password, c.Host)); err != nil {
			return errors.New("SMTP 认证失败，请检查用户名、密码和 PLAIN 认证支持")
		}
	}
	if err := client.Mail(c.From); err != nil {
		return errors.New("SMTP 拒绝发件人，请检查地址和发送权限")
	}
	for _, to := range c.To {
		if err := client.Rcpt(to); err != nil {
			return errors.New("SMTP 拒绝收件人，请检查收件地址和中继权限")
		}
	}
	w, err := client.Data()
	if err != nil {
		return errors.New("SMTP 拒绝邮件内容，请检查服务器策略")
	}
	_, err = fmt.Fprintf(w, "From: %s\r\nTo: %s\r\nSubject: ZFrp notification\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n%s", c.From, strings.Join(c.To, ", "), encodeMail(message))
	if err != nil {
		return errors.New("SMTP 写入失败，请检查网络")
	}
	if err = w.Close(); err != nil {
		return errors.New("SMTP 未接受邮件，请检查服务器策略和网络")
	}
	// Acceptance is the DATA response; a subsequent QUIT failure must not resend.
	return nil
}

func encodeMail(message string) string {
	b := base64.StdEncoding.EncodeToString([]byte(message))
	var s strings.Builder
	for len(b) > 76 {
		s.WriteString(b[:76])
		s.WriteString("\r\n")
		b = b[76:]
	}
	s.WriteString(b)
	s.WriteString("\r\n")
	return s.String()
}
