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
	"net/textproto"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const sendTimeout = 10 * time.Second
const mailTimeout = 30 * time.Second

type deliveryClass int

const (
	deliveryRetry deliveryClass = iota
	deliveryConfig
	deliveryRate
	deliveryPartialRetry
	deliveryMessage
	deliveryCanceled
	deliveryBlocked
)

type deliveryError struct {
	class     deliveryClass
	message   string
	delay     time.Duration
	remaining []int
	accepted  []int
	refused   bool
}

func (e *deliveryError) Error() string { return e.message }
func failure(class deliveryClass, message string) *deliveryError {
	return &deliveryError{class: class, message: message}
}

// Only locally authored diagnostics cross the transport boundary. Never return raw
// provider responses, request URLs, SMTP replies or wrapped network errors.
var errWebhookIP = errors.New("Webhook 目标不是允许的公网地址，请检查域名解析及地址")
var errWebhookDNS = errors.New("Webhook 域名解析失败，请检查 DNS")
var errSMTPIP = errors.New("SMTP 目标地址不允许，请检查主机设置及域名解析")
var errSMTPDNS = errors.New("SMTP 域名解析失败，请检查 DNS")

type resolveIP func(context.Context, string, string) ([]netip.Addr, error)
type dialContext func(context.Context, string, string) (net.Conn, error)

var smtpInfrastructure = map[netip.Addr]bool{
	netip.MustParseAddr("fd00:ec2::254"):   true,
	netip.MustParseAddr("100.100.100.200"): true,
	netip.MustParseAddr("168.63.129.16"):   true,
}

var (
	zeroV4     = netip.MustParsePrefix("0.0.0.0/8")
	reservedV4 = netip.MustParsePrefix("240.0.0.0/4")
)

func smtpIP(ip netip.Addr) bool {
	if ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !smtpInfrastructure[ip] && !zeroV4.Contains(ip) && !reservedV4.Contains(ip)
}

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
func guardedDial(resolve resolveIP, dial dialContext, local func() ([]net.Addr, error)) dialContext {
	return filteredDial(resolve, dial, local, publicIP, errWebhookIP, errWebhookDNS)
}

func filteredDial(resolve resolveIP, dial dialContext, local func() ([]net.Addr, error), allowed func(netip.Addr) bool, blocked, dnsFailed error) dialContext {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, dnsFailed
		}
		var ips []netip.Addr
		if ip, err := netip.ParseAddr(host); err == nil {
			ips = []netip.Addr{ip}
		} else {
			ips, err = resolve(ctx, "ip", host)
			if err != nil || len(ips) == 0 {
				return nil, dnsFailed
			}
		}
		var addresses []net.Addr
		if local != nil {
			addresses, err = local()
			if err != nil {
				return nil, dnsFailed
			}
		}
		for _, ip := range ips {
			if !allowed(ip) || localAddress(ip, addresses) {
				return nil, blocked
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
		return nil, errors.New("无法连接，请检查目标端口或网络")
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

type notificationTarget struct {
	Type string `json:"type"`
	ID   string `json:"id"`
	Kind string `json:"kind"`
}

type notification struct {
	ID                 string               `json:"id"`
	Kind               string               `json:"kind"`
	RuleType           string               `json:"rule_type,omitempty"`
	TargetType         string               `json:"target_type,omitempty"`
	TargetID           string               `json:"target_id,omitempty"`
	Message            string               `json:"message"`
	Targets            []notificationTarget `json:"targets,omitempty"`
	recipients         []int
	smtpAcceptedBefore bool
}

type deliverySender struct {
	webhook, telegram *http.Client
	telegramBase      string
	smtpDial          dialContext
	smtpTLS           *tls.Config // tests can trust a private fixture CA; production uses system roots
}

func newSender() deliverySender {
	d := &net.Dialer{Timeout: sendTimeout}
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return deliverySender{
		webhook:      &http.Client{Transport: &http.Transport{DialContext: guardedDial(net.DefaultResolver.LookupNetIP, d.DialContext, net.InterfaceAddrs), DisableKeepAlives: true}, CheckRedirect: noRedirect, Timeout: sendTimeout},
		telegram:     &http.Client{Transport: &http.Transport{DialContext: d.DialContext, IdleConnTimeout: 30 * time.Second}, CheckRedirect: noRedirect, Timeout: sendTimeout},
		telegramBase: "https://api.telegram.org",
		smtpDial:     filteredDial(net.DefaultResolver.LookupNetIP, (&net.Dialer{}).DialContext, net.InterfaceAddrs, smtpIP, errSMTPIP, errSMTPDNS),
	}
}

func localAddress(ip netip.Addr, addresses []net.Addr) bool {
	for _, a := range addresses {
		if a == nil {
			continue
		}
		raw, _, _ := strings.Cut(a.String(), "/")
		raw, _, _ = strings.Cut(raw, "%")
		if local, err := netip.ParseAddr(raw); err == nil && ip.Unmap() == local.Unmap() {
			return true
		}
	}
	return false
}

func (s deliverySender) send(ctx context.Context, c channel, n notification) *deliveryError {
	timeout := sendTimeout
	if c.Type == "email" {
		timeout = mailTimeout
	}
	send, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var result *deliveryError
	switch c.Type {
	case "webhook":
		u, err := webhookURL(c.config.Webhook.URL)
		if err != nil {
			return failure(deliveryConfig, err.Error())
		}
		b, _ := json.Marshal(n)
		sig := ""
		if key := c.config.Webhook.SigningSecret; key != "" {
			mac := hmac.New(sha256.New, []byte(key))
			mac.Write(b)
			sig = hex.EncodeToString(mac.Sum(nil))
		}
		result = post(send, s.webhook, "Webhook", u.String(), b, sig)
	case "telegram":
		cfg := c.config.Telegram
		b, _ := json.Marshal(map[string]string{"chat_id": cfg.ChatID, "text": n.Message})
		result = post(send, s.telegram, "Telegram", s.telegramBase+"/bot"+url.PathEscape(cfg.BotToken)+"/sendMessage", b, "")
	case "email":
		result = s.sendMail(send, *c.config.Email, n)
	default:
		return failure(deliveryConfig, "未知的通知渠道")
	}
	if result != nil && result.class == deliveryRetry && ctx.Err() != nil {
		return failure(deliveryCanceled, "发送因停机取消")
	}
	return result
}

type telegramReply struct {
	OK          bool   `json:"ok"`
	ErrorCode   int    `json:"error_code"`
	Description string `json:"description"`
	Parameters  struct {
		RetryAfter int64 `json:"retry_after"`
	} `json:"parameters"`
}

func post(ctx context.Context, client *http.Client, provider, endpoint string, b []byte, sig string) *deliveryError {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return failure(deliveryConfig, provider+" 地址无效")
	}
	req.Header.Set("Content-Type", "application/json")
	if sig != "" {
		req.Header.Set("X-ZFrp-Signature", sig)
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errWebhookIP) {
			return failure(deliveryConfig, errWebhookIP.Error())
		}
		if errors.Is(err, errWebhookDNS) {
			return failure(deliveryRetry, errWebhookDNS.Error())
		}
		return failure(tlsClass(err), provider+" 连接失败，请检查网络、端口和 TLS 证书")
	}
	defer resp.Body.Close()
	var reply telegramReply
	telegram := provider == "Telegram"
	if telegram {
		_ = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&reply)
	}
	code := resp.StatusCode
	if code == 429 || (telegram && reply.ErrorCode == 429) {
		delay := max(retryHeader(resp.Header.Get("Retry-After"), time.Now()), boundedDelay(reply.Parameters.RetryAfter))
		if delay <= 0 {
			delay = time.Minute
		}
		return &deliveryError{class: deliveryRate, message: provider + " 限流，已暂停此通知渠道", delay: delay}
	}
	if code >= 300 && code < 400 {
		return failure(deliveryConfig, provider+" 不跟随重定向，请填写最终接收地址")
	}
	if telegram && code >= 200 && code < 300 && reply.ErrorCode >= 400 && reply.ErrorCode <= 599 {
		code = reply.ErrorCode
	}
	if code < 200 || code >= 300 {
		class := deliveryRetry
		if code >= 400 && code < 500 && code != 408 && code != 425 {
			class = deliveryConfig
		}
		if code == 413 || code == 422 || code == 400 && (!telegram || telegramRejectsContent(reply.Description)) {
			return failure(deliveryMessage, fmt.Sprintf("%s 拒绝此通知内容（HTTP %d）", provider, code))
		}
		if telegram && class == deliveryConfig {
			return failure(class, fmt.Sprintf("Telegram 返回 HTTP %d，请检查机器人令牌、聊天 ID 和机器人权限", code))
		}
		return failure(class, fmt.Sprintf("%s 返回 HTTP %d，请检查接收服务", provider, code))
	}
	if telegram && !reply.OK {
		return failure(deliveryRetry, "Telegram 未确认发送，请检查机器人、聊天及发送权限")
	}
	return nil
}

// Bot API uses HTTP 400 for missing chats as well as invalid messages.
// Inspect the response only here; no diagnostics include the raw description.
func telegramRejectsContent(description string) bool {
	text := strings.ToLower(description)
	return strings.Contains(text, "message is too long") || strings.Contains(text, "can't parse entities") || strings.Contains(text, "cannot parse entities") || strings.Contains(text, "message text is empty") || strings.Contains(text, "message is empty")
}

func boundedDelay(seconds int64) time.Duration {
	return time.Duration(max(0, min(seconds, 86400))) * time.Second
}
func retryHeader(value string, now time.Time) time.Duration {
	if n, err := strconv.ParseInt(value, 10, 64); err == nil {
		return boundedDelay(n)
	}
	if date, err := http.ParseTime(value); err == nil {
		return min(24*time.Hour, max(0, date.Sub(now)))
	}
	return 0
}
func tlsClass(err error) deliveryClass {
	var cert *tls.CertificateVerificationError
	if errors.As(err, &cert) {
		return deliveryConfig
	}
	return deliveryRetry
}
func smtpFailure(err error, message string) *deliveryError {
	class := tlsClass(err)
	var reply *textproto.Error
	if errors.As(err, &reply) && reply.Code >= 500 && reply.Code < 600 {
		class = deliveryConfig
	}
	return failure(class, message)
}
func (s deliverySender) sendMail(ctx context.Context, c emailConfig, n notification) *deliveryError {
	conn, err := s.smtpDial(ctx, "tcp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
	if errors.Is(err, errSMTPIP) {
		return failure(deliveryConfig, errSMTPIP.Error())
	}
	if errors.Is(err, errSMTPDNS) {
		return failure(deliveryRetry, errSMTPDNS.Error())
	}
	if err != nil {
		return failure(deliveryRetry, "无法连接 SMTP，请检查主机、端口和网络")
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: c.Host}
	if s.smtpTLS != nil {
		tlsConfig = s.smtpTLS.Clone()
		tlsConfig.ServerName = c.Host
	}
	var wire net.Conn = conn
	if c.Security == "tls" {
		tc := tls.Client(conn, tlsConfig)
		if err := tc.HandshakeContext(ctx); err != nil {
			return smtpFailure(err, "SMTP TLS 握手失败，请检查端口和证书")
		}
		wire = tc
	}
	client, err := smtp.NewClient(wire, c.Host)
	if err != nil {
		return smtpFailure(err, "SMTP 握手失败，请检查端口和安全模式")
	}
	defer client.Close()
	if err := client.Hello(mailHostname()); err != nil {
		return smtpFailure(err, "SMTP 拒绝 EHLO，请检查服务器设置")
	}
	if c.Security == "starttls" {
		if supported, _ := client.Extension("STARTTLS"); !supported {
			return failure(deliveryConfig, "SMTP 服务器不支持 STARTTLS，请检查端口和模式")
		}
		if err := client.StartTLS(tlsConfig); err != nil {
			return smtpFailure(err, "SMTP STARTTLS 失败，请检查服务器支持和证书")
		}
	}
	if c.Username != "" {
		if c.Security == "none" {
			return failure(deliveryConfig, "SMTP 认证必须启用 STARTTLS 或 TLS")
		}
		if supported, mechanisms := client.Extension("AUTH"); !supported || !strings.Contains(" "+strings.ToUpper(mechanisms)+" ", " PLAIN ") {
			return failure(deliveryConfig, "SMTP 服务器不支持 PLAIN 认证")
		}
		if err := client.Auth(smtp.PlainAuth("", c.Username, c.Password, c.Host)); err != nil {
			return smtpFailure(err, "SMTP 认证失败，请检查用户名、密码和 PLAIN 认证支持")
		}
	}
	if err := client.Mail(c.From); err != nil {
		return smtpFailure(err, "SMTP 拒绝发件人，请检查地址和发送权限")
	}
	indexes := n.recipients
	if len(indexes) == 0 {
		indexes = make([]int, len(c.To))
		for i := range c.To {
			indexes[i] = i
		}
	}
	accepted := make([]string, 0, len(indexes))
	acceptedIndexes := make([]int, 0, len(indexes))
	var remaining, invalid []int
	refused := false
	for _, i := range indexes {
		if i < 0 || i >= len(c.To) {
			return failure(deliveryBlocked, "邮件待重试收件人索引无效")
		}
		to := c.To[i]
		if err := client.Rcpt(to); err != nil {
			var reply *textproto.Error
			if errors.As(err, &reply) && reply.Code >= 500 && reply.Code < 600 {
				if invalidMailbox(reply.Msg) {
					invalid = append(invalid, i)
					continue
				}
				refused = true
			}
			remaining = append(remaining, i)
			continue
		}
		accepted = append(accepted, to)
		acceptedIndexes = append(acceptedIndexes, i)
	}
	if len(accepted) == 0 {
		if n.smtpAcceptedBefore && len(invalid) > 0 {
			return smtpRecipientProgress(nil, remaining, len(invalid), refused)
		}
		if refused || len(invalid) > 0 {
			return failure(deliveryConfig, "SMTP 拒绝待发收件人，请检查额度、地址与中继权限")
		}
		return failure(deliveryRetry, "SMTP 暂未接受收件人，请检查服务器策略")
	}
	w, err := client.Data()
	if err != nil {
		return smtpMessageFailure(err, "SMTP 拒绝邮件内容，请检查服务器策略")
	}

	_, err = fmt.Fprintf(w, "From: %s\r\nTo: %s\r\nDate: %s\r\nMessage-ID: <%s@zfrp.local>\r\nSubject: ZFrp notification\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\nContent-Transfer-Encoding: base64\r\n\r\n%s", c.From, strings.Join(accepted, ",\r\n "), time.Now().UTC().Format(time.RFC1123Z), n.ID, encodeMail(n.Message))
	if err != nil {
		return failure(deliveryRetry, "SMTP 写入失败，请检查网络")
	}
	if err = w.Close(); err != nil {
		return smtpMessageFailure(err, "SMTP 未接受此邮件，请检查服务器策略和网络")
	}
	if len(remaining) > 0 || len(invalid) > 0 {
		return smtpRecipientProgress(acceptedIndexes, remaining, len(invalid), refused)
	}
	return nil
}

func invalidMailbox(reply string) bool {
	code, _, _ := strings.Cut(strings.TrimSpace(reply), " ")
	switch code {
	case "5.1.1", "5.1.2", "5.1.3", "5.1.6", "5.1.10":
		return true
	default:
		return false
	}
}

func smtpRecipientProgress(accepted, remaining []int, invalid int, refused bool) *deliveryError {
	text := fmt.Sprintf("SMTP 已投递给部分收件人，%d 位收件人稍后单独重试", len(remaining))
	if invalid > 0 {
		text = fmt.Sprintf("SMTP 已投递给部分收件人，%d 个收件地址明确无效，另有 %d 位待重试", invalid, len(remaining))
	}
	return &deliveryError{class: deliveryPartialRetry, message: text, accepted: accepted, remaining: remaining, refused: refused}
}
func smtpMessageFailure(err error, text string) *deliveryError {
	var reply *textproto.Error
	if errors.As(err, &reply) && reply.Code >= 500 && reply.Code < 600 {
		// Enhanced media-status codes and bounded fixed content markers scope
		// a failure to the message. A generic 550/554 or quota response stays
		// retryable via channel probes. Provider text is never surfaced.
		details := strings.ToLower(reply.Msg)
		if strings.HasPrefix(details, "5.6.") || strings.HasPrefix(details, "5.3.4") || strings.Contains(details, "rejected as spam") || strings.Contains(details, "message content rejected") || strings.Contains(details, "message too large") || strings.Contains(details, "virus detected") {
			return failure(deliveryMessage, text)
		}
	}
	return smtpFailure(err, text)
}
func mailHostname() string {
	host, err := os.Hostname()
	if err != nil || len(host) == 0 || len(host) > 253 || strings.Trim(host, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789.-") != "" {
		return "zfrp.local"
	}
	return host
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
