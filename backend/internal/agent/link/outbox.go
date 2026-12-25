package link

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/agent/state"
	"github.com/dingding229/ZFrp/backend/internal/id"
)

const (
	maxEvents = 1000
	// 已发送、等待确认的上限，须低于面板为每个连接保留的队列，否则积压较多时一重连就会被断开。
	windowCount = 64
	windowBytes = 4 << 20
)

// outbox 保存等待面板确认的事件与流量样本，每条一个文件，收到 ack 后删除。
type outbox struct {
	log     *slog.Logger
	dir     string
	streams string // streams.json 的路径
	wake    chan struct{}

	mu      sync.Mutex
	items   []*outboxItem // 按 Seq 升序
	seq     uint64
	dropped int
	last    map[string]stream // 实例 → 最后使用的序号
}

// stream 单独写盘：样本全部确认后，序号不能再由待发文件推算。
type stream struct {
	ID       string `json:"stream_id"`
	Sequence int64  `json:"sequence"`
}

type outboxItem struct {
	Seq      uint64            `json:"seq"`
	Envelope protocol.Envelope `json:"envelope"`
	// 仅流量样本。Instance 用于保证同一实例逐个确认；同一 StatsKey 只保留最新一份。
	Instance string `json:"instance,omitempty"`
	StatsKey string `json:"stats_key,omitempty"`

	sentAt time.Time
}

func openOutbox(root state.Dir, log *slog.Logger) (*outbox, error) {
	dir := root.Path("outbox")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	o := &outbox{log: log, dir: dir, streams: root.Path("streams.json"), wake: make(chan struct{}, 1), last: map[string]stream{}}
	if _, err := state.ReadJSON(o.streams, &o.last); err != nil {
		log.Warn("流量序号记录损坏，改用新的序列", "error", err) // 新的 stream_id 会让面板重新开始比较
		o.last = map[string]stream{}
	}
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		path := filepath.Join(dir, f.Name())
		if strings.HasPrefix(f.Name(), ".tmp-") {
			os.Remove(path)
			continue
		}
		if filepath.Ext(f.Name()) != ".json" {
			continue
		}
		var it outboxItem
		if _, err := state.ReadJSON(path, &it); err != nil {
			log.Warn("丢弃损坏的待发消息", "file", f.Name(), "error", err)
			os.Remove(path)
			continue
		}
		if it.Instance != "" {
			// 换流后面板只接受新的流；样本是当日累计值，下一份会补上。
			b, err := protocol.Decode[protocol.StatsBatch](it.Envelope)
			if err != nil || b.StreamID != o.last[it.Instance].ID {
				log.Warn("丢弃旧流量流的样本", "instance_id", it.Instance)
				os.Remove(path)
				continue
			}
		}
		o.items = append(o.items, &it)
		o.seq = max(o.seq, it.Seq)
	}
	slices.SortFunc(o.items, func(a, b *outboxItem) int { return cmp.Compare(a.Seq, b.Seq) })
	return o, nil
}

func (o *outbox) path(it *outboxItem) string {
	return filepath.Join(o.dir, fmt.Sprintf("%016x.json", it.Seq))
}

func (o *outbox) putEvent(e protocol.Event) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.putEventLocked(e)
}

func (o *outbox) putEventLocked(e protocol.Event) error {
	env, err := protocol.NewEnvelope(id.New(id.Event), protocol.TypeEvent, "", e)
	if err != nil {
		return err
	}
	if err := o.add(&outboxItem{Envelope: env}); err != nil {
		return err
	}
	events := 0
	for _, it := range o.items {
		if it.Envelope.Type == protocol.TypeEvent {
			events++
		}
	}
	o.items = slices.DeleteFunc(o.items, func(it *outboxItem) bool {
		if events <= maxEvents || it.Envelope.Type != protocol.TypeEvent {
			return false
		}
		events--
		o.dropped++
		o.remove(it)
		return true
	})
	return nil
}

// streamID 返回实例的流 ID，没有则建立并保存。
func (o *outbox) streamID(instance string) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if st, ok := o.last[instance]; ok {
		return st.ID, nil
	}
	streams := maps.Clone(o.last)
	streams[instance] = stream{ID: id.New("str")}
	if err := state.WriteJSON(o.streams, streams); err != nil {
		return "", err
	}
	o.last = streams
	return streams[instance].ID, nil
}

func (o *outbox) putStats(b protocol.StatsBatch) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	st, ok := o.last[b.InstanceID]
	if !ok {
		st.ID = id.New("str")
	}
	st.Sequence++
	streams := maps.Clone(o.last)
	streams[b.InstanceID] = st
	// 先保存序号再保存样本：中断时只会跳号，不会重复使用。
	if err := state.WriteJSON(o.streams, streams); err != nil {
		return err
	}
	o.last = streams

	b.StreamID, b.Sequence = st.ID, st.Sequence
	env, err := protocol.NewEnvelope(id.New("sts"), protocol.TypeStatsBatch, "", b)
	if err != nil {
		return err
	}
	it := &outboxItem{Envelope: env, Instance: b.InstanceID, StatsKey: b.InstanceID + "|" + b.ServerDay + "|" + b.Epoch}
	if err := o.add(it); err != nil {
		return err
	}
	o.items = slices.DeleteFunc(o.items, func(old *outboxItem) bool {
		// 样本是当日累计值，新的包含旧的。已发出、等待确认的不动，否则新样本会抢在确认之前发送。
		if old == it || old.StatsKey != it.StatsKey || !old.sentAt.IsZero() {
			return false
		}
		o.remove(old)
		return true
	})
	return nil
}

func (o *outbox) add(it *outboxItem) error {
	o.seq++
	it.Seq = o.seq
	if err := state.WriteJSON(o.path(it), it); err != nil {
		return err
	}
	o.items = append(o.items, it)
	o.notify()
	return nil
}

func (o *outbox) notify() {
	select {
	case o.wake <- struct{}{}:
	default:
	}
}

// remove 删除文件但不同步目录：断电后文件可能重新出现，重发即可，面板按消息 ID 与样本序号去重。
func (o *outbox) remove(it *outboxItem) {
	if err := os.Remove(o.path(it)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		o.log.Warn("删除已处理的待发消息失败", "error", err)
	}
}

func (o *outbox) ack(msgID string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.items = slices.DeleteFunc(o.items, func(it *outboxItem) bool {
		if it.Envelope.ID != msgID {
			return false
		}
		o.remove(it)
		o.notify() // 腾出了名额，同一实例的下一份样本也可以发送了
		return true
	})
}

// reconnected 让全部未确认的消息重新发送，并补一条丢弃说明。
func (o *outbox) reconnected() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for _, it := range o.items {
		it.sentAt = time.Time{}
	}
	if o.dropped == 0 {
		return
	}
	n := o.dropped
	err := o.putEventLocked(protocol.Event{Level: protocol.LevelWarning, Type: "agent.events_dropped",
		Message: fmt.Sprintf("离线期间事件过多，至少丢弃了最早的 %d 条", n), OccurredAt: time.Now().UTC()})
	if err != nil {
		o.log.Warn("记录事件丢弃说明失败", "error", err)
		return
	}
	// 缓存已满时，写入说明本身会再挤掉一条；计入已报告的数量，避免每次重连都重复说明。
	o.dropped = 0
}

// due 返回未发送或超过 resend 仍未确认的消息，并标记为已发送。未确认的总量不超过窗口。
// 同一实例的样本逐个确认：前一个处理失败而后一个成功，会让面板丢弃前一个。
func (o *outbox) due(resend time.Duration) []protocol.Envelope {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	pending := func(it *outboxItem) bool { return !it.sentAt.IsZero() && now.Sub(it.sentAt) < resend }
	count, size := 0, 0
	for _, it := range o.items {
		if pending(it) {
			count, size = count+1, size+len(it.Envelope.Payload)
		}
	}
	var out []protocol.Envelope
	waiting := map[string]bool{}
	for _, it := range o.items {
		if it.Instance != "" {
			if waiting[it.Instance] {
				continue
			}
			waiting[it.Instance] = true
		}
		if pending(it) {
			continue
		}
		if n := len(it.Envelope.Payload); count > 0 && (count >= windowCount || size+n > windowBytes) {
			break
		} else {
			count, size = count+1, size+n
		}
		it.sentAt = now
		out = append(out, it.Envelope)
	}
	return out
}
