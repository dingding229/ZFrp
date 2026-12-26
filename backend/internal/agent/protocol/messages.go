package protocol

import "time"

type Kind string

const (
	KindFRPS Kind = "frps"
	KindFRPC Kind = "frpc"
)

type DesiredState string

const (
	DesiredRunning DesiredState = "running"
	DesiredStopped DesiredState = "stopped"
)

type State string

const (
	StateStarting State = "starting"
	StateRunning  State = "running"
	StateStopped  State = "stopped"
	StateFailed   State = "failed"
)

// 能力标识。面板只向声明了对应能力的 agent 下发命令。
const (
	CapFRPS    = "frps"
	CapFRPC    = "frpc"
	CapUpgrade = "upgrade"
	CapLogs    = "logs"
	CapStats   = "stats"
)

// EnrollRequest 是 POST EnrollPath 的请求体。
// 密钥由 agent 生成并先写盘，这里只提交哈希；响应丢失时可用相同内容安全重试。
type EnrollRequest struct {
	Code         string `json:"code"`
	SecretSHA256 string `json:"secret_sha256"` // 十六进制
	Hostname     string `json:"hostname"`
	OS           string `json:"os"`
	Arch         string `json:"arch"`
	AgentVersion string `json:"agent_version"`
}

// EnrollResponse 返回节点 ID。此后的凭证为 "<node_id>.<secret>"。
type EnrollResponse struct {
	NodeID   string `json:"node_id"`
	NodeName string `json:"node_name"`
}

// Hello 必须是 agent 建立连接后的第一条消息。
type Hello struct {
	ProtocolMin  int              `json:"protocol_min"`
	ProtocolMax  int              `json:"protocol_max"`
	AgentVersion string           `json:"agent_version"`
	Hostname     string           `json:"hostname"`
	OS           string           `json:"os"`
	Arch         string           `json:"arch"`
	BootID       string           `json:"boot_id"` // agent 每次启动重新生成
	Capabilities []string         `json:"capabilities"`
	Instances    []InstanceReport `json:"instances"`
}

// Welcome 是面板对 Hello 的回复。
type Welcome struct {
	Protocol             int       `json:"protocol"`
	NodeID               string    `json:"node_id"`
	ServerTime           time.Time `json:"server_time"`
	HeartbeatSeconds     int       `json:"heartbeat_seconds"`
	StatsIntervalSeconds int       `json:"stats_interval_seconds"`
}

type Heartbeat struct {
	UptimeSeconds int64 `json:"uptime_seconds"`
}

// InstanceReport 是 agent 上某个 frp 进程的实际情况。
type InstanceReport struct {
	InstanceID      string        `json:"instance_id"`
	Kind            Kind          `json:"kind"`
	State           State         `json:"state"`
	DesiredState    DesiredState  `json:"desired_state"`
	FRPVersion      string        `json:"frp_version"`
	AppliedRevision int64         `json:"applied_revision"`
	AppliedDigest   string        `json:"applied_digest"`
	HighestRevision int64         `json:"highest_revision"` // 见过的最大修订号，含失败的
	HighestSeq      int64         `json:"highest_seq"`      // 见过的最大命令序号，含失败的
	Epoch           string        `json:"epoch"`            // frp 进程每次启动的标识
	StartedAt       *time.Time    `json:"started_at,omitempty"`
	StreamID        string        `json:"stream_id,omitempty"` // 仅 frps；hello 中的值决定面板接受哪个流量流
	LastError       string        `json:"last_error,omitempty"`
	Proxies         []ProxyStatus `json:"proxies,omitempty"` // 仅 frpc
}

// ProxyStatus 对应 frpc /api/status 中的一项。
type ProxyStatus struct {
	Name       string `json:"name"` // 即隧道 ID
	Type       string `json:"type"`
	Status     string `json:"status"` // frp 原始状态，如 running、start error
	Error      string `json:"error,omitempty"`
	RemoteAddr string `json:"remote_addr,omitempty"`
}

type InstanceStatus struct {
	Instances []InstanceReport `json:"instances"`
	Full      bool             `json:"full"` // 为真时未列出的实例视为不存在
}

// StatsBatch 携带 frps 当日累计值，由面板计算差值。
// 去重与排序只看 StreamID 与 Sequence；SampledAt 只用于归入时间段。
type StatsBatch struct {
	InstanceID string        `json:"instance_id"`
	StreamID   string        `json:"stream_id"` // 随 agent 本地状态创建，重启不变
	Sequence   int64         `json:"sequence"`  // 从 1 递增，发送前先写盘；重发时不变
	Epoch      string        `json:"epoch"`
	ServerDay  string        `json:"server_day"` // frps 所在机器的本地日期 YYYY-MM-DD
	SampledAt  time.Time     `json:"sampled_at"`
	Proxies    []ProxySample `json:"proxies"`
}

type ProxySample struct {
	Name         string `json:"name"`
	TodayIn      int64  `json:"today_in"`
	TodayOut     int64  `json:"today_out"`
	CurrentConns int64  `json:"current_conns"`
}

type EventLevel string

const (
	LevelInfo    EventLevel = "info"
	LevelWarning EventLevel = "warning"
	LevelError   EventLevel = "error"
)

// Event 以 Envelope.ID 去重；离线期间产生的事件在重连后补发。
type Event struct {
	InstanceID string            `json:"instance_id,omitempty"`
	Level      EventLevel        `json:"level"`
	Type       string            `json:"type"`
	Message    string            `json:"message"`
	Detail     map[string]string `json:"detail,omitempty"`
	OccurredAt time.Time         `json:"occurred_at"`
}

// Asset 描述一个 frp 官方压缩包。SHA256 由面板取自官方校验文件，与下载地址无关。
type Asset struct {
	Version  string `json:"version"`
	FileName string `json:"file_name"`
	URL      string `json:"url"`
	SHA256   string `json:"sha256"`
}

// InstanceApply 让实例收敛到给定修订。
type InstanceApply struct {
	InstanceID   string       `json:"instance_id"`
	Seq          int64        `json:"seq"` // 同一实例所有命令共用，递增
	Kind         Kind         `json:"kind"`
	Revision     int64        `json:"revision"`
	Digest       string       `json:"digest"` // ConfigDigest 的结果
	DesiredState DesiredState `json:"desired_state"`
	Asset        Asset        `json:"asset"`
	// Config 是 frp 的 JSON 配置文本，不含 agent 在本地填写的字段：
	// webServer、log、auth.token、auth.tokenSource，以及 frpc 的 loginFailExit。
	// 用字符串而非内嵌 JSON，保证摘要按原始字节计算。
	Config    string `json:"config"`
	AuthToken string `json:"auth_token"`
}

type ApplyResult struct {
	Report InstanceReport `json:"report"`
	Method string         `json:"method"` // none、reload、restart、install
}

type ControlAction string

const (
	ActionStart   ControlAction = "start"
	ActionStop    ControlAction = "stop"
	ActionRestart ControlAction = "restart"
)

type InstanceControl struct {
	InstanceID string        `json:"instance_id"`
	Seq        int64         `json:"seq"`
	Action     ControlAction `json:"action"`
}

type InstanceRemove struct {
	InstanceID string `json:"instance_id"`
	Seq        int64  `json:"seq"`
}

// InstanceUpgrade 切换 frp 版本并附带用新版本生成的修订；失败时恢复旧版本与旧配置。
type InstanceUpgrade struct {
	JobID string        `json:"job_id"`
	Apply InstanceApply `json:"apply"`
}

// Progress 的 Stage 与 upgrade_job_items.status 的进行中取值一致。
type Progress struct {
	Stage string `json:"stage"` // downloading、verifying、switching、checking
}

type LogsQuery struct {
	InstanceID string `json:"instance_id"`
	Cursor     string `json:"cursor,omitempty"`   // 空表示从最新开始向前
	Limit      int    `json:"limit"`              // 1 至 1000
	Level      string `json:"level,omitempty"`    // 该级别及以上；空表示全部
	Contains   string `json:"contains,omitempty"` // 纯文本包含，不区分大小写
}

type LogCoverage struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

type LogsResult struct {
	PosEpoch   string       `json:"pos_epoch"`
	Covered    *LogCoverage `json:"covered"`
	Lines      []LogLine    `json:"lines"` // 按时间升序
	NextCursor string       `json:"next_cursor,omitempty"`
}

type LogLine struct {
	Pos   string     `json:"pos"`
	ID    string     `json:"id"`              // 不透明；同一实例内唯一且稳定，查询与订阅相同
	Time  *time.Time `json:"time,omitempty"`  // 无法解析时为空
	Level string     `json:"level,omitempty"` // 续行沿用上一条有级别的行
	Text  string     `json:"text"`            // 已脱敏
}

type LogsSubscribe struct {
	SubscriptionID string `json:"subscription_id"`
	InstanceID     string `json:"instance_id"`
}

type LogsUnsubscribe struct {
	SubscriptionID string `json:"subscription_id"`
}

type LogChunk struct {
	PosEpoch       string       `json:"pos_epoch"`
	Covered        *LogCoverage `json:"covered"`
	SubscriptionID string       `json:"subscription_id"`
	Lines          []LogLine    `json:"lines"`
	Dropped        int          `json:"dropped,omitempty"` // 因限速丢弃的行数
}

// TypeLogsEnded is emitted by an agent when a confirmed log stream stops.
const TypeLogsEnded Type = "logs.ended"
const LogsReadFailed = "log_read_failed"

type LogsEnded struct {
	SubscriptionID string    `json:"subscription_id"`
	Code           string    `json:"code"`
	Reason         ErrorCode `json:"reason,omitempty"` // 可选的已知原因；旧面板仍按 code 停止订阅
}

type CredentialRotate struct{}

// CredentialRotateResult 只返回新密钥的哈希；agent 用新密钥重连成功后旧凭证才失效。
type CredentialRotateResult struct {
	SecretSHA256 string `json:"secret_sha256"`
}
