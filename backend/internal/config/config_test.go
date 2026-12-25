package config

import "testing"

func env(kv map[string]string) Getenv { return func(k string) string { return kv[k] } }

func TestLoadServer(t *testing.T) {
	c, err := LoadServer(env(map[string]string{"ZFRP_TRUSTED_PROXIES": "10.0.0.0/8, 127.0.0.1/32"}))
	if err != nil || len(c.TrustedProxies) != 2 || c.Listen != ":8080" {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := LoadServer(env(map[string]string{"ZFRP_TRUSTED_PROXIES": "nope"})); err == nil {
		t.Fatal("应拒绝无效 CIDR")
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
