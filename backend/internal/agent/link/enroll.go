package link

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

// ErrNeedsEnrollment 表示没有可用的注册码，继续运行没有意义。
var ErrNeedsEnrollment = errors.New("需要有效的注册码，请在面板重新创建并设置 ZFRP_ENROLL_CODE")

// errEnrollRejected 是面板的明确拒绝，重试不会成功。
type errEnrollRejected struct{ message string }

func (e errEnrollRejected) Error() string { return "面板拒绝接入: " + e.message }

// ensureEnrolled 保证本地有节点凭证。
//
// 已接入时，只有换了一个新的注册码才重新接入，用于凭证被吊销后恢复；失败则继续使用原有凭证。
func (l *Link) ensureEnrolled(ctx context.Context) error {
	cur, code := l.identity(), l.opts.EnrollCode
	if code == "" || cur.CodeSHA256 == hashCode(code) {
		if cur.enrolled() {
			return nil
		}
		return ErrNeedsEnrollment
	}

	if cur.Enrolling == nil || cur.Enrolling.CodeSHA256 != hashCode(code) {
		e := &enrolling{Secret: protocol.NewSecret(), CodeSHA256: hashCode(code)}
		if err := l.updateIdentity(func(i *identity) { i.Enrolling = e }); err != nil {
			return fmt.Errorf("保存节点密钥: %w", err)
		}
		cur = l.identity()
	}

	var wait backoff
	for {
		resp, err := l.enroll(ctx, code, cur.Enrolling.Secret)
		if err == nil {
			l.log.Info("已接入面板", "node_id", resp.NodeID, "name", resp.NodeName)
			return l.updateIdentity(func(i *identity) {
				*i = identity{NodeID: resp.NodeID, NodeName: resp.NodeName, Secret: i.Enrolling.Secret, CodeSHA256: i.Enrolling.CodeSHA256}
			})
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if rejected, ok := errors.AsType[errEnrollRejected](err); ok {
			if cur.enrolled() {
				l.log.Warn("注册码无效，继续使用原有凭证", "error", rejected.Error())
				return nil
			}
			return fmt.Errorf("%w（%s）", ErrNeedsEnrollment, rejected.message)
		}
		d := wait.next(l.timing)
		l.log.Warn("接入面板失败，稍后重试", "error", err.Error(), "retry_in", d.String())
		if !sleep(ctx, d) {
			return ctx.Err()
		}
	}
}

func (l *Link) enroll(ctx context.Context, code, secret string) (protocol.EnrollResponse, error) {
	var out protocol.EnrollResponse
	hash, err := protocol.HashSecret(secret)
	if err != nil {
		return out, err
	}
	body, err := json.Marshal(protocol.EnrollRequest{Code: code, SecretSHA256: hex.EncodeToString(hash),
		Hostname: l.opts.Hostname, OS: l.opts.OS, Arch: l.opts.Arch, AgentVersion: l.opts.Version})
	if err != nil {
		return out, err
	}
	ctx, cancel := context.WithTimeout(ctx, l.timing.dial)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.opts.PanelURL.JoinPath(protocol.EnrollPath).String(), bytes.NewReader(body))
	if err != nil {
		return out, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := l.http.Do(req)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return out, err
	}
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &out); err != nil || out.NodeID == "" {
			return out, errors.New("面板返回了无法识别的内容，请检查 ZFRP_PANEL_URL")
		}
		return out, nil
	}
	// 只有面板自己的错误格式才算明确拒绝；反向代理返回的 4xx 可能是暂时的。
	var e struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	if json.Unmarshal(raw, &e) == nil && e.Error.Code != "" {
		switch resp.StatusCode {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusConflict, http.StatusUnprocessableEntity:
			return out, errEnrollRejected{e.Error.Message}
		}
	}
	return out, fmt.Errorf("面板返回 HTTP %d %s", resp.StatusCode, e.Error.Code)
}
