package supervisor

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

// 本地接口不能走环境变量里的代理。
var localClient = &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}

func (e endpoint) get(ctx context.Context, path string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+e.addr()+path, nil)
	if err != nil {
		return 0, nil, err
	}
	req.SetBasicAuth(e.User, e.Password)
	resp, err := localClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return resp.StatusCode, body, err
}

func (e endpoint) healthy(ctx context.Context) bool {
	code, _, err := e.get(ctx, "/healthz")
	return err == nil && code == http.StatusOK
}

// loggedIn 判断 frpc 自启动以来是否登录成功过。
func (e endpoint) loggedIn(ctx context.Context) bool {
	code, _, err := e.get(ctx, "/api/visitor/"+probeVisitor+"/config")
	return err == nil && code == http.StatusOK
}

func (e endpoint) reload(ctx context.Context) error {
	code, body, err := e.get(ctx, "/api/reload?strictConfig=true")
	if err != nil {
		return err
	}
	if code != http.StatusOK {
		return fmt.Errorf("frpc 拒绝重新加载（%d）: %s", code, strings.TrimSpace(string(body)))
	}
	return nil
}

func (e endpoint) proxies(ctx context.Context) ([]protocol.ProxyStatus, error) {
	code, body, err := e.get(ctx, "/api/status")
	if err != nil {
		return nil, err
	}
	if code != http.StatusOK {
		return nil, fmt.Errorf("读取隧道状态返回 %d", code)
	}
	var byType map[string][]struct {
		Name       string `json:"name"`
		Type       string `json:"type"`
		Status     string `json:"status"`
		Err        string `json:"err"`
		RemoteAddr string `json:"remote_addr"`
	}
	if err := json.Unmarshal(body, &byType); err != nil {
		return nil, err
	}
	var out []protocol.ProxyStatus
	for _, list := range byType {
		for _, p := range list {
			out = append(out, protocol.ProxyStatus{Name: p.Name, Type: p.Type, Status: p.Status, Error: p.Err, RemoteAddr: p.RemoteAddr})
		}
	}
	slices.SortFunc(out, func(a, b protocol.ProxyStatus) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}
