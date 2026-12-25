package collector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

const maxDashboardBody = 4 << 20
const maxProxies = 4096

var dashboard = &http.Client{
	Timeout: 3 * time.Second,
	// No environment proxy, redirects, or persistent idle connections. Never
	// forward dashboard credentials to another destination.
	Transport:     &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// v0.72.1's legacy /api/proxy/:type is unpaginated and reads the memory
// collector including offline proxies, unlike a query limited to active ones.
// The v2 API paginates a fresh, changing list on every request.
var proxyTypes = []string{"tcp", "udp", "http", "https", "tcpmux", "stcp", "xtcp", "sudp"}

func readProxies(ctx context.Context, t Target) ([]protocol.ProxySample, error) {
	endpoint, err := netip.ParseAddrPort(t.Address)
	if err != nil || !endpoint.Addr().IsLoopback() || endpoint.Port() == 0 {
		return nil, errors.New("frps dashboard 必须是本机回环地址")
	}
	out := make([]protocol.ProxySample, 0)
	seen := map[string]bool{}
	for _, kind := range proxyTypes {
		body, err := readType(ctx, endpoint, kind, t.User, t.Password)
		if err != nil {
			return nil, err
		}
		var decoded struct {
			Proxies []struct {
				Name  string `json:"name"`
				In    *int64 `json:"todayTrafficIn"`
				Out   *int64 `json:"todayTrafficOut"`
				Conns *int64 `json:"curConns"`
			} `json:"proxies"`
		}
		if err := json.Unmarshal(body, &decoded); err != nil || decoded.Proxies == nil {
			return nil, errors.New("frps dashboard 返回无效的代理列表")
		}
		for _, p := range decoded.Proxies {
			if p.Name == "" || len(p.Name) > 128 || p.In == nil || p.Out == nil || p.Conns == nil || *p.In < 0 || *p.Out < 0 || *p.Conns < 0 || seen[p.Name] || len(out) >= maxProxies {
				return nil, errors.New("frps dashboard 代理列表不完整或超限")
			}
			seen[p.Name] = true
			out = append(out, protocol.ProxySample{Name: p.Name, TodayIn: *p.In, TodayOut: *p.Out, CurrentConns: *p.Conns})
		}
	}
	return out, nil
}

func readType(ctx context.Context, endpoint netip.AddrPort, kind, user, password string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+endpoint.String()+"/api/proxy/"+kind, nil)
	if err != nil {
		return nil, errors.New("无法创建 frps dashboard 请求")
	}
	req.SetBasicAuth(user, password)
	resp, err := dashboard.Do(req)
	if err != nil {
		return nil, fmt.Errorf("读取 frps dashboard %s 失败", kind)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("读取 frps dashboard %s 返回 %d", kind, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDashboardBody+1))
	if err != nil || len(body) > maxDashboardBody {
		return nil, errors.New("frps dashboard 响应读取失败或超限")
	}
	return body, nil
}
