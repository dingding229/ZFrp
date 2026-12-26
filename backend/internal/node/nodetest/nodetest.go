// Package nodetest 在测试中运行真实的 node 模块，供 node、agent/link 以及依赖 node.Gateway 的模块测试使用。
package nodetest

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/dingding229/ZFrp/backend/internal/auth"
	"github.com/dingding229/ZFrp/backend/internal/events"
	"github.com/dingding229/ZFrp/backend/internal/httpapi"
	"github.com/dingding229/ZFrp/backend/internal/node"
	"github.com/dingding229/ZFrp/backend/internal/secret"
	"github.com/dingding229/ZFrp/backend/internal/settings"
	"github.com/dingding229/ZFrp/backend/internal/store"
)

// Panel 是只含 node 模块的面板，管理员鉴权始终通过。
type Panel struct {
	URL      string
	DB       *store.DB
	Bus      *events.Bus
	Node     *node.Module // 每次 Start 后更换
	Audit    *Auditor
	Settings *Settings

	t       testing.TB
	setup   func(*node.Module)
	box     *secret.Box
	handler atomic.Pointer[http.Handler]
	cancel  context.CancelFunc
	done    chan struct{}
}

// New 启动面板。setup 在每次启动时调用，用于注册处理函数，可为 nil。
func New(t testing.TB, setup func(*node.Module)) *Panel {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "zfrp.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	box, err := secret.NewBox(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	p := &Panel{DB: db, Bus: events.NewBus(), Audit: &Auditor{}, Settings: &Settings{}, t: t, setup: setup, box: box}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h := p.handler.Load(); h != nil {
			(*h).ServeHTTP(w, r)
			return
		}
		http.Error(w, "panel down", http.StatusBadGateway)
	}))
	p.URL = srv.URL
	p.Start()
	t.Cleanup(func() {
		p.Stop()
		srv.Close()
		db.Close()
	})
	return p
}

// Start 用同一个数据库启动新的模块实例，相当于面板重启。
func (p *Panel) Start() {
	p.t.Helper()
	log := slog.New(slog.NewTextHandler(p.t.Output(), &slog.HandlerOptions{Level: slog.LevelDebug})).With("side", "panel")
	p.Node = node.New(node.Deps{Log: log, DB: p.DB, Secrets: p.box, Bus: p.Bus, Audit: p.Audit, Settings: p.Settings})
	if p.setup != nil {
		p.setup(p.Node)
	}
	h, err := httpapi.New(httpapi.Options{Log: log, AdminAuth: allow{}, AgentAuth: p.Node, Ready: p.DB.PingContext, Modules: []httpapi.Module{p.Node}})
	if err != nil {
		p.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel, p.done = cancel, make(chan struct{})
	go func(n *node.Module, done chan struct{}) {
		defer close(done)
		_ = n.Run(ctx) // 只在 ctx 取消后返回 nil
	}(p.Node, p.done)
	p.handler.Store(&h)
}

// Stop 停止面板并断开所有节点，可重复调用。
func (p *Panel) Stop() {
	p.handler.Store(nil)
	p.cancel()
	<-p.done
}

// Do 以管理员身份调用接口，返回状态码；out 可为 nil。
func (p *Panel) Do(method, path string, in, out any) int {
	p.t.Helper()
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			p.t.Fatal(err)
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, p.URL+httpapi.Prefix+path, body)
	if err != nil {
		p.t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		p.t.Fatal(err)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			p.t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, raw)
		}
	}
	return resp.StatusCode
}

// Code 创建注册码。nodeID 非空时用于已有节点重新接入。
func (p *Panel) Code(name, nodeID string) string {
	p.t.Helper()
	in := map[string]any{"node_name": name, "role": "hybrid"}
	if nodeID != "" {
		in = map[string]any{"node_id": nodeID}
	}
	var out struct {
		Code string `json:"code"`
	}
	if status := p.Do("POST", "/enrollments", in, &out); status != http.StatusCreated {
		p.t.Fatalf("创建注册码: HTTP %d", status)
	}
	return out.Code
}

// Count 执行返回单个整数的查询。
func (p *Panel) Count(query string, args ...any) int {
	p.t.Helper()
	var n int
	if err := p.DB.QueryRow(query, args...).Scan(&n); err != nil {
		p.t.Fatal(err)
	}
	return n
}

type allow struct{}

func (allow) AuthenticateAdmin(*http.Request) (httpapi.Principal, error) {
	return httpapi.Principal{SessionID: "ses_test"}, nil
}

// Auditor 记录审计条目。
type Auditor struct {
	mu      sync.Mutex
	entries []auth.AuditEntry
	err     error
}

// Fail 让之后的写入返回 err；nil 恢复正常。
func (a *Auditor) Fail(err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.err = err
}

func (a *Auditor) Record(_ context.Context, _ store.Querier, e auth.AuditEntry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.err != nil {
		return a.err
	}
	a.entries = append(a.entries, e)
	return nil
}

func (a *Auditor) Actions() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, e := range a.entries {
		out = append(out, e.Action)
	}
	return out
}

// Settings 返回测试指定的设置。
type Settings struct {
	settings.Service // 只实现测试用到的方法
	value            atomic.Value
}

func (s *Settings) Set(v settings.Settings) { s.value.Store(v) }

func (s *Settings) Get(context.Context) (settings.Settings, error) {
	v, _ := s.value.Load().(settings.Settings)
	return v, nil
}
