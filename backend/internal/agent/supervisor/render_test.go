package supervisor

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

func TestRenderEscapesTemplatesAndOwnsLocalFields(t *testing.T) {
	const nasty = "{{ .Envs.PATH }}{{{\\{{\"引号\"\n[common]\n<&>"
	raw, _ := json.Marshal(map[string]any{
		"serverAddr": nasty,
		"webServer":  map[string]any{"addr": "0.0.0.0"},
		"auth":       map[string]any{"token": "明文"},
		"log":        map[string]any{"to": "/etc/x", "level": "debug", "maxDays": 5},
		"visitors":   []any{map[string]any{"name": "v"}},
	})
	out, err := source{Kind: protocol.KindFRPC, Config: string(raw)}.render(endpoint{Port: 12345, User: "u", Password: "p"}, "/tok", "/log")
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte("{{")) || bytes.ContainsAny(out, "\n") {
		t.Fatalf("输出含模板标记或换行：%s", out)
	}
	var got struct {
		ServerAddr    string
		LoginFailExit *bool
		WebServer     struct {
			Addr string
			Port int
		}
		Auth struct {
			Token       string
			TokenSource struct{ File struct{ Path string } }
		}
		Log struct {
			To, Level string
			MaxDays   int
		}
		Visitors []struct{ Name string }
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got.ServerAddr != nasty {
		t.Errorf("内容被改变：%q", got.ServerAddr)
	}
	if got.WebServer.Addr != "127.0.0.1" || got.WebServer.Port != 12345 || got.Auth.Token != "" || got.Auth.TokenSource.File.Path != "/tok" ||
		got.Log.To != "/log" || got.Log.Level != "debug" || got.Log.MaxDays != 5 || got.LoginFailExit == nil || *got.LoginFailExit ||
		len(got.Visitors) != 2 || got.Visitors[1].Name != probeVisitor {
		t.Errorf("本机字段不正确：%s", out)
	}
}

func TestCompare(t *testing.T) {
	base := source{AuthToken: "t", Config: `{"serverAddr":"a","serverPort":1,"log":{"level":"info"},"proxies":[{"name":"x"}]}`}
	with := func(cfg, token string) source { return source{AuthToken: token, Config: cfg} }
	for name, c := range map[string]struct {
		s            source
		common, link bool
	}{
		"仅隧道":   {with(`{"proxies":[],"log":{"level":"info"},"serverPort":1,"serverAddr":"a"}`, "t"), true, true},
		"日志级别":  {with(`{"serverAddr":"a","serverPort":1,"log":{"level":"warn"}}`, "t"), false, true},
		"端口":    {with(`{"serverAddr":"a","serverPort":2,"log":{"level":"info"}}`, "t"), false, false},
		"token": {with(base.Config, "u"), false, false},
	} {
		if got := sameCommon(base, c.s); got != c.common {
			t.Errorf("%s: sameCommon=%v", name, got)
		}
		if got := sameLink(base, c.s); got != c.link {
			t.Errorf("%s: sameLink=%v", name, got)
		}
	}
}

func TestCleanHidesSecrets(t *testing.T) {
	s := source{AuthToken: "tok-123456", Config: `{"proxies":[{"secretKey":"sk-abc","plugin":{"httpPassword":"pw-def"}}]}`}
	got := s.clean("\x1b[31m失败\x1b[0m tok-123456 sk-abc pw-def " + strings.Repeat("长", 2000))
	for _, bad := range []string{"tok-123456", "sk-abc", "pw-def", "\x1b"} {
		if strings.Contains(got, bad) {
			t.Errorf("错误信息泄露 %q", bad)
		}
	}
	if len([]rune(got)) > 801 {
		t.Error("错误信息过长")
	}
}

func TestUsedPorts(t *testing.T) {
	used := source{Config: `{"bindPort":7000,"allowPorts":[{"start":100,"end":200},{"single":300}],"visitors":[{"bindPort":9000}]}`}.usedPorts()
	for p, want := range map[int]bool{7000: true, 100: true, 150: true, 200: true, 201: false, 300: true, 9000: true, 8000: false} {
		if used(p) != want {
			t.Errorf("端口 %d: %v", p, used(p))
		}
	}
}

func TestCleanHidesHeaderValues(t *testing.T) {
	s := source{AuthToken: "hush0", Config: `{"proxies":[{"name":"web","httpPassword":"hush1",
		"requestHeaders":{"set":{"X-Auth":"hush2"}},"plugin":{"requestHeaders":{"set":{"Authorization":"hush3"}}}}]}`}
	if got := s.clean("web hush0 hush1 hush2 hush3"); got != "web *** *** *** ***" {
		t.Fatalf("实际 %q", got)
	}
}
