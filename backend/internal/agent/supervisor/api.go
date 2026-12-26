package supervisor

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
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

// healthy 使用不鉴权也不写日志的端点，只适合已经确认过归属的进程。
func (e endpoint) healthy(ctx context.Context) bool {
	code, _, err := e.get(ctx, "/healthz")
	return err == nil && code == http.StatusOK
}

// ready 确认本地接口可用，且响应的确实是用这组口令启动的 frp。
// 端口在选取后到监听前可能被其他程序占用，/healthz 又不鉴权，单凭 200 不能说明问题：
// 必须接受本次随机生成的口令、返回该类程序应有的内容，并拒绝没有口令的请求。
func (e endpoint) ready(ctx context.Context, kind protocol.Kind) bool {
	path := "/api/status"
	if kind == protocol.KindFRPS {
		path = "/api/serverinfo"
	}
	code, body, err := e.get(ctx, path)
	var got map[string]json.RawMessage
	if err != nil || code != http.StatusOK || json.Unmarshal(body, &got) != nil || got == nil {
		return false
	}
	if kind == protocol.KindFRPS && got["version"] == nil {
		return false
	}
	e.User, e.Password = "", ""
	code, _, err = e.get(ctx, path)
	return err == nil && code == http.StatusUnauthorized
}

// loggedIn 判断 frpc 自启动以来是否登录成功过。
func (e endpoint) loggedIn(ctx context.Context) bool {
	code, _, err := e.get(ctx, "/api/visitor/"+probeVisitor+"/config")
	return err == nil && code == http.StatusOK
}

// 重新加载失败只用这两种固定说法，不转述响应内容。
var (
	errReloadRejected = errors.New("frpc 拒绝重新加载配置")
	errReloadUnknown  = errors.New("frpc 没有答复重新加载请求，不能确定它在使用哪份配置")
)

// reload 通知 frpc 重新加载。只有收到答复才说明请求已处理完：frpc 不会因请求断开而取消，
// 它可能已经读入配置、稍后才应用。
func (e endpoint) reload(ctx context.Context) error {
	code, _, err := e.get(ctx, "/api/reload?strictConfig=true")
	switch {
	case err != nil:
		return errReloadUnknown
	case code != http.StatusOK:
		return fmt.Errorf("%w（HTTP %d）", errReloadRejected, code)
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
