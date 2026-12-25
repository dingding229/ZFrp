package link

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/agent/state"
)

// identity 对应 identity.json。所有密钥都先写盘再告诉面板哈希，任何一步中断后都能继续。
type identity struct {
	NodeID     string `json:"node_id,omitempty"`
	NodeName   string `json:"node_name,omitempty"`
	Secret     string `json:"secret,omitempty"`
	CodeSHA256 string `json:"code_sha256,omitempty"` // 已用过的注册码，避免重启时重复接入

	Next      *nextSecret `json:"next,omitempty"`      // 更换凭证中
	Enrolling *enrolling  `json:"enrolling,omitempty"` // 注册中
}

type nextSecret struct {
	Secret    string `json:"secret"`
	CommandID string `json:"command_id"`
	Confirmed bool   `json:"confirmed"` // 面板已保存新哈希
}

type enrolling struct {
	Secret     string `json:"secret"`
	CodeSHA256 string `json:"code_sha256"`
}

func (i identity) enrolled() bool { return i.NodeID != "" && i.Secret != "" }

// candidates 返回依次尝试的密钥。面板确认前优先用旧密钥，此时新密钥多半还不被接受。
func (i identity) candidates() []string {
	switch {
	case i.Next == nil:
		return []string{i.Secret}
	case i.Next.Confirmed:
		return []string{i.Next.Secret, i.Secret}
	default:
		return []string{i.Secret, i.Next.Secret}
	}
}

func hashCode(code string) string {
	sum := sha256.Sum256([]byte(code))
	return hex.EncodeToString(sum[:])
}

// loadIdentity 读取节点身份。内容损坏时把文件移走留作排查，等同于尚未接入，由管理员用新的注册码恢复。
func (l *Link) loadIdentity() error {
	path := l.dir.Path("identity.json")
	_, err := state.ReadJSON(path, &l.ident)
	if err == nil {
		return nil
	}
	l.ident = identity{}
	if !errors.Is(err, state.ErrCorrupt) {
		return fmt.Errorf("读取节点身份: %w", err)
	}
	if renameErr := os.Rename(path, path+".corrupt"); renameErr != nil {
		return fmt.Errorf("%w；且无法移走: %w", err, renameErr)
	}
	l.log.Error("节点身份损坏，已改名保留；请在面板为该节点创建新的注册码后重新接入", "error", err)
	return nil
}

// updateIdentity 先写盘，成功后才更新内存。
func (l *Link) updateIdentity(fn func(*identity)) error {
	l.identMu.Lock()
	defer l.identMu.Unlock()
	next := l.ident
	fn(&next)
	if err := state.WriteJSON(l.dir.Path("identity.json"), next); err != nil {
		return err
	}
	l.ident = next
	return nil
}

func (l *Link) identity() identity {
	l.identMu.Lock()
	defer l.identMu.Unlock()
	return l.ident
}

// promote 在用 secret 连接成功后调用。
func (l *Link) promote(secret string) error {
	cur := l.identity()
	switch {
	case cur.Next == nil:
		return nil
	case secret == cur.Next.Secret:
		l.log.Info("节点凭证已更换")
		return l.updateIdentity(func(i *identity) { i.Secret, i.Next = secret, nil })
	case cur.Next.Confirmed:
		l.log.Warn("新的节点凭证被拒绝，继续使用旧凭证")
		return l.updateIdentity(func(i *identity) {
			n := *i.Next
			n.Confirmed = false
			i.Next = &n
		})
	}
	return nil
}

// rotate 处理 credential.rotate：生成新密钥并写盘，只返回哈希。
func (l *Link) rotate(cmd protocol.Envelope) (any, error) {
	next := l.identity().Next
	if next == nil || next.CommandID != cmd.ID { // 相同则是上次写盘后中断，须返回同一哈希
		next = &nextSecret{Secret: protocol.NewSecret(), CommandID: cmd.ID}
		if err := l.updateIdentity(func(i *identity) { i.Next = next }); err != nil {
			return nil, err
		}
	}
	hash, err := protocol.HashSecret(next.Secret)
	if err != nil {
		return nil, err
	}
	return protocol.CredentialRotateResult{SecretSHA256: hex.EncodeToString(hash)}, nil
}
