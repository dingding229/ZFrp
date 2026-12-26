package supervisor

import (
	"bytes"
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

// probeVisitor 是 agent 加入 frpc 配置的占位访问端：不监听端口，也不与 frps 通信。
// frpc 只有登录成功后才会建立访问端管理器，因此能否查到它就说明是否已登录；
// /api/status 做不到这一点，没有隧道时登录前后都返回空对象。
const probeVisitor = "zfrp.login-probe"

// endpoint 是 frp 本地管理接口，只监听 127.0.0.1。
type endpoint struct {
	Port     int
	User     string
	Password string
}

func (e endpoint) addr() string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(e.Port)) }

func parseConfig(raw string) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var cfg map[string]any
	if err := dec.Decode(&cfg); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("配置包含多余内容")
	}
	if cfg == nil {
		return nil, errors.New("配置必须是 JSON 对象")
	}
	return cfg, nil
}

func object(v any) map[string]any {
	m, _ := v.(map[string]any)
	if m == nil {
		m = map[string]any{}
	}
	return m
}

// render 补充本机字段，生成 frp 实际加载的配置。
func (s source) render(admin endpoint, tokenPath, logPath string) ([]byte, error) {
	cfg, err := parseConfig(s.Config)
	if err != nil {
		return nil, err
	}
	cfg["webServer"] = map[string]any{"addr": "127.0.0.1", "port": admin.Port, "user": admin.User, "password": admin.Password}
	log := object(cfg["log"])
	log["to"], log["disablePrintColor"] = logPath, true
	cfg["log"] = log
	auth := object(cfg["auth"])
	delete(auth, "token")
	auth["method"] = "token"
	auth["tokenSource"] = map[string]any{"type": "file", "file": map[string]any{"path": tokenPath}}
	cfg["auth"] = auth
	if s.Kind == protocol.KindFRPC {
		cfg["loginFailExit"] = false
		visitors, _ := cfg["visitors"].([]any)
		cfg["visitors"] = append(visitors, map[string]any{
			"name": probeVisitor, "type": "stcp", "serverName": probeVisitor, "bindAddr": "127.0.0.1", "bindPort": -1,
		})
	}
	return encode(cfg)
}

// encode 生成单行 JSON。frp 会先把文件当作 Go 模板执行，因此转义 "{{"；
// 紧凑 JSON 中 "{{" 只可能出现在字符串内，替换为 \u007b 不改变含义。
// 单行还避免了 frp 把某一行误认成旧版 INI 的 "[common]" 段。
func encode(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return bytes.ReplaceAll(raw, []byte("{{"), []byte(`\u007b\u007b`)), nil
}

// pick 返回配置中部分字段的规范文本，用于比较。
func pick(cfg map[string]any, keep func(key string) bool) string {
	out := map[string]any{}
	for k, v := range cfg {
		if keep(k) {
			out[k] = v
		}
	}
	raw, _ := json.Marshal(out) // 值来自 JSON 解析，不会失败
	return string(raw)
}

// sameCommon 判断除隧道与访问端外是否完全相同，相同才能用 reload 生效。
func sameCommon(a, b source) bool {
	return compare(a, b, func(k string) bool { return k != "proxies" && k != "visitors" })
}

// sameLink 判断连接 frps 的方式是否相同。相同时登录失败与本次修改无关，不应回滚。
func sameLink(a, b source) bool {
	return compare(a, b, func(k string) bool {
		return k == "serverAddr" || k == "serverPort" || k == "transport" || k == "dnsServer"
	})
}

func compare(a, b source, keep func(string) bool) bool {
	x, err1 := parseConfig(a.Config)
	y, err2 := parseConfig(b.Config)
	return err1 == nil && err2 == nil && a.AuthToken == b.AuthToken && pick(x, keep) == pick(y, keep)
}

// usedPorts 收集配置中会被监听的端口，供选取管理端口时避开。
func (s source) usedPorts() func(int) bool {
	cfg, err := parseConfig(s.Config)
	if err != nil {
		return func(int) bool { return false }
	}
	num := func(v any) int {
		n, _ := v.(json.Number)
		i, _ := strconv.Atoi(n.String())
		return i
	}
	type span struct{ from, to int }
	var spans []span
	for k, v := range cfg {
		if strings.HasSuffix(k, "Port") {
			spans = append(spans, span{num(v), num(v)})
		}
	}
	list := func(key string) []any { l, _ := cfg[key].([]any); return l }
	for _, v := range list("allowPorts") {
		r := object(v)
		if n := num(r["single"]); n > 0 {
			spans = append(spans, span{n, n})
		}
		spans = append(spans, span{num(r["start"]), num(r["end"])})
	}
	for _, v := range list("visitors") {
		n := num(object(v)["bindPort"])
		spans = append(spans, span{n, n})
	}
	return func(p int) bool {
		for _, s := range spans {
			if s.from <= p && p <= s.to {
				return true
			}
		}
		return false
	}
}

var (
	secretKey = regexp.MustCompile(`(?i)(token|password|secret|groupkey)`)
	ansi      = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
)

// clean 去掉文本中的敏感值与终端颜色，并限制长度，用于错误信息。
func (s source) clean(text string) string { return s.cleaner()(text) }

// cleaner 返回 clean 所用的函数，处理多段文本时只需解析一次配置。
func (s source) cleaner(extra ...string) func(string) string {
	forms := map[string]bool{}
	add := func(v string) {
		for _, line := range append(strings.Split(v, "\n"), v) { // 多行内容可能只输出其中几行
			if line = strings.TrimSpace(line); line != "" {
				for _, f := range escaped(line) {
					forms[f] = true
				}
			}
		}
	}
	add(s.AuthToken)
	for _, val := range extra {
		add(val)
	}
	if cfg, err := parseConfig(s.Config); err == nil {
		walkSecrets(cfg, false, add)
	}
	// 长的优先，否则先替换其中一段后就认不出完整的值。
	order := slices.SortedFunc(maps.Keys(forms), func(a, b string) int {
		return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a, b))
	})
	return func(text string) string {
		text = ansi.ReplaceAllString(text, "")
		for _, v := range order {
			text = mask(text, v)
		}
		text = strings.TrimSpace(text)
		if r := []rune(text); len(r) > 800 {
			text = "…" + string(r[len(r)-800:])
		}
		return text
	}
}

// escaped 列出一个值在日志与错误信息中可能出现的写法。
func escaped(v string) []string {
	quoted := strconv.Quote(v)
	ascii := strconv.QuoteToASCII(v)
	html, _ := json.Marshal(v)
	return []string{v, quoted[1 : len(quoted)-1], ascii[1 : len(ascii)-1], string(html[1 : len(html)-1]),
		url.QueryEscape(v), url.PathEscape(v), base64.StdEncoding.EncodeToString([]byte(v))}
}

// mask 隐藏 text 中的 v。过短的值只在独立出现时替换，否则错误信息会无法阅读。
func mask(text, v string) string {
	if len(v) >= 4 {
		return strings.ReplaceAll(text, v, "***")
	}
	word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	var out strings.Builder
	last := rune(-1)
	for text != "" {
		if rest, ok := strings.CutPrefix(text, v); ok && !word(last) {
			if next, _ := utf8.DecodeRuneInString(rest); rest == "" || !word(next) {
				out.WriteString("***")
				last, text = '*', rest
				continue
			}
		}
		r, n := utf8.DecodeRuneInString(text)
		out.WriteString(text[:n])
		last, text = r, text[n:]
	}
	return out.String()
}

// walkSecrets 找出敏感值。请求头、响应头的值也可能是凭证。
func walkSecrets(v any, header bool, found func(string)) {
	switch v := v.(type) {
	case map[string]any:
		for k, x := range v {
			if s, ok := x.(string); ok && secretKey.MatchString(k) {
				found(s)
			} else {
				walkSecrets(x, header || k == "requestHeaders" || k == "responseHeaders", found)
			}
		}
	case []any:
		for _, x := range v {
			walkSecrets(x, header, found)
		}
	case string:
		if header {
			found(v)
		}
	}
}

// freePort 选取一个空闲的本地端口，避开 frp 将要监听的端口。
func freePort(used func(int) bool) (int, error) {
	fallback := 0
	for range 200 {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return 0, err
		}
		p := l.Addr().(*net.TCPAddr).Port
		l.Close()
		if !used(p) {
			return p, nil
		}
		fallback = p
	}
	if fallback == 0 {
		return 0, fmt.Errorf("没有可用的本地端口")
	}
	return fallback, nil // 允许范围覆盖了全部临时端口，只能共用
}
