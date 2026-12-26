// Package protocol 定义面板与 agent 之间的消息，双方共用。说明见 docs/agent-protocol.md。
package protocol

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// 本程序支持的协议版本范围。不兼容的改动才增加版本；新增可选字段或能力不增加。
// 首次发布前协议仍可修改，版本保持为 1。
const (
	MinVersion = 1
	MaxVersion = 1
)

const (
	EnrollPath      = "/api/v1/agent/enroll"
	ConnectPath     = "/api/v1/agent/ws"
	MaxMessageBytes = 4 << 20
	HelloTimeout    = 10 * time.Second
)

// WebSocket 关闭码。
const (
	CloseProtocolError      = 4400 // 消息不符合协议
	CloseCredentialRevoked  = 4401 // 凭证已吊销
	CloseReplaced           = 4409 // 同一节点建立了新连接
	CloseVersionUnsupported = 4426 // 没有共同支持的协议版本
)

type Type string

const (
	// agent → 面板
	TypeHello          Type = "hello"
	TypeHeartbeat      Type = "heartbeat"
	TypeInstanceStatus Type = "instance.status"
	TypeStatsBatch     Type = "stats.batch" // 需要 ack
	TypeEvent          Type = "event"       // 需要 ack
	TypeLogChunk       Type = "logs.chunk"
	TypeProgress       Type = "progress" // 命令执行进度，ReplyTo 指向命令
	TypeResult         Type = "result"   // 命令最终结果，ReplyTo 指向命令

	// 面板 → agent
	TypeWelcome          Type = "welcome"
	TypeAck              Type = "ack" // ReplyTo 指向已持久化的消息
	TypeInstanceApply    Type = "instance.apply"
	TypeInstanceControl  Type = "instance.control"
	TypeInstanceRemove   Type = "instance.remove"
	TypeInstanceUpgrade  Type = "instance.upgrade"
	TypeLogsQuery        Type = "logs.query"
	TypeLogsSubscribe    Type = "logs.subscribe"
	TypeLogsUnsubscribe  Type = "logs.unsubscribe"
	TypeCredentialRotate Type = "credential.rotate"
)

// IsCommand 判断该类型是否为需要 result 回复的命令。
func (t Type) IsCommand() bool {
	switch t {
	case TypeInstanceApply, TypeInstanceControl, TypeInstanceRemove, TypeInstanceUpgrade,
		TypeLogsQuery, TypeLogsSubscribe, TypeLogsUnsubscribe, TypeCredentialRotate:
		return true
	}
	return false
}

// Durable 判断命令是否由面板持久保存并在重连后重发，agent 须记录其结果以保证只执行一次。
func (t Type) Durable() bool {
	switch t {
	case TypeInstanceApply, TypeInstanceControl, TypeInstanceRemove, TypeInstanceUpgrade, TypeCredentialRotate:
		return true
	}
	return false
}

// Envelope 是每条 WebSocket 文本消息的外层结构。
type Envelope struct {
	ID      string    `json:"id"`
	Type    Type      `json:"type"`
	ReplyTo string    `json:"reply_to,omitempty"`
	SentAt  time.Time `json:"sent_at"`
	// TTLMillis 仅用于持久命令：发送时的剩余有效期，0 表示不限。用时长而非绝对时间，避免两端时钟偏差。
	TTLMillis int64           `json:"ttl_ms,omitempty"`
	Payload   json.RawMessage `json:"payload,omitempty"`
	Error     *Error          `json:"error,omitempty"`
}

// NewEnvelope 组装一条消息。
func NewEnvelope(id string, t Type, replyTo string, payload any) (Envelope, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return Envelope{}, err
	}
	return Envelope{ID: id, Type: t, ReplyTo: replyTo, SentAt: time.Now().UTC(), Payload: raw}, nil
}

// ParseEnvelope 解析并检查外层结构。未知类型不算错误，由接收方按协议处理。
func ParseEnvelope(b []byte) (Envelope, error) {
	var e Envelope
	if err := json.Unmarshal(b, &e); err != nil {
		return e, err
	}
	if e.ID == "" || e.Type == "" {
		return e, errors.New("消息缺少 id 或 type")
	}
	return e, nil
}

// Decode 解析 payload。为保持向前兼容，未知字段会被忽略。
func Decode[T any](e Envelope) (T, error) {
	var v T
	if len(e.Payload) == 0 {
		return v, fmt.Errorf("%s 消息缺少 payload", e.Type)
	}
	err := json.Unmarshal(e.Payload, &v)
	return v, err
}

// ErrorCode 是稳定的错误码，界面按它决定提示。
type ErrorCode string

const (
	ErrUnsupported      ErrorCode = "unsupported"       // 不认识的命令或缺少能力
	ErrInvalid          ErrorCode = "invalid"           // 参数无效
	ErrStaleRevision    ErrorCode = "stale_revision"    // seq 或修订号过旧；payload 必须附带实例状态
	ErrDigestMismatch   ErrorCode = "digest_mismatch"   // 下发内容校验不符
	ErrConfigInvalid    ErrorCode = "config_invalid"    // frp verify 未通过，旧进程未受影响
	ErrRolledBack       ErrorCode = "rolled_back"       // 切换失败，已恢复旧配置或旧版本
	ErrRollbackFailed   ErrorCode = "rollback_failed"   // 恢复也失败，需要人工处理
	ErrDownloadFailed   ErrorCode = "download_failed"   // 下载 frp 失败
	ErrChecksumMismatch ErrorCode = "checksum_mismatch" // frp 压缩包 SHA256 不符
	ErrInstanceNotFound ErrorCode = "instance_not_found"
	ErrInterrupted      ErrorCode = "interrupted" // agent 在执行中重启，已恢复到一致状态
	ErrInternal         ErrorCode = "internal"

	// ErrSuperseded 只由面板产生：尚未发送就被同一实例更新的修订取代，两者之间没有其他命令。
	ErrSuperseded ErrorCode = "superseded"
	// ErrExpired 由面板产生时表示有效期内没有收到结果；由 agent 产生时表示到期且没有保存的结果：
	// 可能从未执行，也可能执行到一半时 agent 重启，因此不能据此断定没有生效。
	ErrExpired ErrorCode = "expired"
)

const ErrLogSecretsUnavailable ErrorCode = "log_secrets_unavailable"

type Error struct {
	Code    ErrorCode `json:"code"`
	Message string    `json:"message"` // 已脱敏
}

func (e *Error) Error() string { return string(e.Code) + ": " + e.Message }

// Negotiate 选出双方都支持的最高版本。
func Negotiate(peerMin, peerMax int) (int, error) {
	v := min(MaxVersion, peerMax)
	if peerMin > peerMax || v < max(MinVersion, peerMin) {
		return 0, fmt.Errorf("没有共同的协议版本：对端 %d-%d，本端 %d-%d", peerMin, peerMax, MinVersion, MaxVersion)
	}
	return v, nil
}

// ConfigDigest 计算一份下发内容的摘要，双方用它判断配置是否一致。
// 每段带长度前缀，避免不同分段拼出相同字节。
func ConfigDigest(kind Kind, frpVersion, config, authToken string) string {
	h := sha256.New()
	for _, s := range []string{string(kind), frpVersion, config, authToken} {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(s)))
		h.Write(n[:])
		h.Write([]byte(s))
	}
	return hex.EncodeToString(h.Sum(nil))
}
