// Package config 从环境变量读取启动配置。可在界面修改的选项放在 settings 模块，不在这里。
package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
)

// Server 是 zfrp server 的配置。
type Server struct {
	Listen         string         // ZFRP_LISTEN
	DataDir        string         // ZFRP_DATA_DIR
	WebDir         string         // ZFRP_WEB_DIR，为空则不提供前端
	AgentBinDir    string         // ZFRP_AGENT_BIN_DIR，存放 zfrp-<os>-<arch>，为空则只提供与面板相同平台的程序
	LogLevel       string         // ZFRP_LOG_LEVEL
	SetupToken     string         // ZFRP_SETUP_TOKEN，为空则首次启动时随机生成并打印
	TrustedProxies []netip.Prefix // ZFRP_TRUSTED_PROXIES，逗号分隔的 CIDR
	PublicURL      *url.URL       // ZFRP_PUBLIC_URL，浏览器访问面板的地址；nil 表示直接连接
}

func (s Server) DatabasePath() string { return filepath.Join(s.DataDir, "zfrp.db") }
func (s Server) KeyPath() string      { return filepath.Join(s.DataDir, "secret.key") }
func (s Server) BackupDir() string    { return filepath.Join(s.DataDir, "backups") }

// Agent 是 zfrp agent 的配置。
type Agent struct {
	PanelURL      *url.URL // ZFRP_PANEL_URL
	EnrollCode    string   // ZFRP_ENROLL_CODE，仅首次接入需要
	StateDir      string   // ZFRP_AGENT_DIR
	LogLevel      string   // ZFRP_LOG_LEVEL
	AllowInsecure bool     // ZFRP_ALLOW_INSECURE，允许 http:// 面板地址
}

// Getenv 便于测试时替换 os.Getenv。
type Getenv func(string) string

func (g Getenv) or(key, def string) string {
	if v := strings.TrimSpace(g(key)); v != "" {
		return v
	}
	return def
}

func LoadServer(env Getenv) (Server, error) {
	c := Server{
		Listen:      env.or("ZFRP_LISTEN", ":8080"),
		DataDir:     env.or("ZFRP_DATA_DIR", "./data"),
		WebDir:      env.or("ZFRP_WEB_DIR", ""),
		AgentBinDir: env.or("ZFRP_AGENT_BIN_DIR", ""),
		LogLevel:    env.or("ZFRP_LOG_LEVEL", "info"),
		SetupToken:  env.or("ZFRP_SETUP_TOKEN", ""),
	}
	for part := range strings.SplitSeq(env.or("ZFRP_TRUSTED_PROXIES", ""), ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		p, err := netip.ParsePrefix(part)
		if err != nil {
			return c, fmt.Errorf("ZFRP_TRUSTED_PROXIES 含无效 CIDR %q；单个 IPv4 地址请加 /32，单个 IPv6 地址请加 /128", part)
		}
		if p.Bits() == 0 {
			return c, errors.New("ZFRP_TRUSTED_PROXIES 不能信任所有地址（0.0.0.0/0 或 ::/0）；只填写实际代理的地址或专用网段")
		}
		if p.Addr().Is4In6() {
			return c, errors.New("ZFRP_TRUSTED_PROXIES 不接受 IPv4 映射形式；请直接填写 IPv4 CIDR，例如 10.0.0.1/32")
		}
		c.TrustedProxies = append(c.TrustedProxies, p.Masked())
	}
	if raw := env.or("ZFRP_PUBLIC_URL", ""); raw != "" {
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" ||
			strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return c, errors.New("ZFRP_PUBLIC_URL 应形如 https://panel.example.com，不含路径")
		}
		host := strings.ToLower(u.Host)
		// 浏览器的 Origin 不含默认端口，去掉后才能直接比较。
		if u.Scheme == "https" {
			host = strings.TrimSuffix(host, ":443")
		} else {
			host = strings.TrimSuffix(host, ":80")
		}
		c.PublicURL = &url.URL{Scheme: u.Scheme, Host: host}
	}
	if c.PublicURL != nil && c.PublicURL.Scheme == "https" && len(c.TrustedProxies) == 0 {
		return c, errors.New("ZFRP_PUBLIC_URL 使用 HTTPS 时必须设置 ZFRP_TRUSTED_PROXIES；按面板看到的来源填写：面板与代理均在宿主机时填回环地址；面板在 Compose、代理在宿主机时填 Docker 网桥网关（用 docker network inspect 查询 Gateway）；代理也在容器中时填其固定地址或专用网段；禁止填 0.0.0.0/0 或 ::/0")
	}
	if c.SetupToken != "" && len(c.SetupToken) < 16 {
		return c, errors.New("ZFRP_SETUP_TOKEN 至少需要 16 个字符，请使用随机值；也可留空，由程序生成")
	}
	return c, nil
}

func LoadAgent(env Getenv) (Agent, error) {
	c := Agent{
		EnrollCode: env.or("ZFRP_ENROLL_CODE", ""),
		StateDir:   env.or("ZFRP_AGENT_DIR", "/var/lib/zfrp-agent"),
		LogLevel:   env.or("ZFRP_LOG_LEVEL", "info"),
	}
	insecure, err := strconv.ParseBool(env.or("ZFRP_ALLOW_INSECURE", "false"))
	if err != nil {
		return c, errors.New("ZFRP_ALLOW_INSECURE 必须是 true 或 false")
	}
	c.AllowInsecure = insecure

	u, err := url.Parse(env.or("ZFRP_PANEL_URL", ""))
	if err != nil || u.Host == "" {
		return c, errors.New("必须设置有效的 ZFRP_PANEL_URL")
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && insecure:
	case u.Scheme == "http":
		return c, errors.New("面板地址使用 http:// 会明文传输凭证；如确需使用，请设置 ZFRP_ALLOW_INSECURE=true")
	default:
		return c, errors.New("ZFRP_PANEL_URL 必须以 https:// 开头")
	}
	c.PanelURL = u
	return c, nil
}
