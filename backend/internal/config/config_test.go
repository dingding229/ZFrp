package config

import (
	"strings"
	"testing"
)

func env(kv map[string]string) Getenv { return func(k string) string { return kv[k] } }

func TestLoadServer(t *testing.T) {
	c, err := LoadServer(env(map[string]string{"ZFRP_TRUSTED_PROXIES": "10.0.0.0/8, 127.0.0.1/32"}))
	if err != nil || len(c.TrustedProxies) != 2 || c.Listen != ":8080" {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := LoadServer(env(map[string]string{"ZFRP_TRUSTED_PROXIES": "nope"})); err == nil {
		t.Fatal("应拒绝无效 CIDR")
	}
	if _, err := LoadServer(env(map[string]string{"ZFRP_SETUP_TOKEN": "short"})); err == nil {
		t.Fatal("应拒绝过短的初始化码")
	}
}

func TestPublicURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://Panel.example.com/":     "https://panel.example.com",
		"https://panel.example.com:443":  "https://panel.example.com",
		"http://127.0.0.1:8080":          "http://127.0.0.1:8080",
		"panel.example.com":              "",
		"https://panel.example.com/zfrp": "",
		"https://u:p@panel.example.com":  "",
		"ftp://panel.example.com":        "",
	} {
		c, err := LoadServer(env(map[string]string{"ZFRP_PUBLIC_URL": raw, "ZFRP_TRUSTED_PROXIES": "127.0.0.1/32"}))
		if want == "" {
			if err == nil {
				t.Errorf("应拒绝 %q", raw)
			}
		} else if err != nil || c.PublicURL.String() != want {
			t.Errorf("%q: %v %v", raw, c.PublicURL, err)
		}
	}
}

func TestLoadAgentRequiresTLS(t *testing.T) {
	for _, tc := range []struct {
		url, insecure string
		ok            bool
	}{
		{"https://panel.example.com", "", true},
		{"http://panel.example.com", "", false},
		{"http://panel.example.com", "true", true},
		{"ftp://panel.example.com", "true", false},
		{"", "", false},
	} {
		_, err := LoadAgent(env(map[string]string{"ZFRP_PANEL_URL": tc.url, "ZFRP_ALLOW_INSECURE": tc.insecure}))
		if (err == nil) != tc.ok {
			t.Errorf("%+v: err=%v", tc, err)
		}
	}
}

func TestPublicHTTPSRequiresNarrowTrustedProxy(t *testing.T) {
	for _, raw := range []string{"", "0.0.0.0/0", "::/0", "::ffff:0.0.0.0/96"} {
		if _, err := LoadServer(env(map[string]string{"ZFRP_PUBLIC_URL": "https://panel.example", "ZFRP_TRUSTED_PROXIES": raw})); err == nil {
			t.Fatalf("不安全的代理配置被接受：%q", raw)
		}
	}
	for _, raw := range []string{"127.0.0.1/32,::1/128", "172.20.0.0/24"} {
		if _, err := LoadServer(env(map[string]string{"ZFRP_PUBLIC_URL": "https://panel.example", "ZFRP_TRUSTED_PROXIES": raw})); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := LoadServer(env(nil)); err != nil {
		t.Fatal("本机直连不应受影响", err)
	}
}

func TestTrustedProxyCIDRDiagnostics(t *testing.T) {
	for input, hint := range map[string]string{"192.0.2.1": "/32", "2001:db8::1": "/128", "::ffff:192.0.2.1/128": "IPv4 映射"} {
		if _, err := LoadServer(env(map[string]string{"ZFRP_TRUSTED_PROXIES": input})); err == nil || !strings.Contains(err.Error(), hint) {
			t.Fatalf("%s: %v", input, err)
		}
	}
}
