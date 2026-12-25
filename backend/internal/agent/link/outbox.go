package link

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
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

const maxEvents = 1000

// outbox 保存等待面板确认的事件与流量样本，每条一个文件，收到 ack 后删除。
type outbox struct {
	log  *slog.Logger
	dir  string
	wake chan struct{}

	mu      sync.Mutex
	items   []*outboxItem // 按 Seq 升序
	seq     uint64
	dropped int
}

type outboxItem struct {
	Seq      uint64            `json:"seq"`
	Envelope protocol.Envelope `json:"envelope"`
	// 仅流量样本：同一实例、日期与 epoch 只保留最新一份。
	StatsKey string `json:"stats_key,omitempty"`

	sentAt time.Time
}

func openOutbox(dir string, log *slog.Logger) (*outbox, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	o := &outbox{log: log, dir: dir, wake: make(chan struct{}, 1)}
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
	if err := o.add(env, ""); err != nil {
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

func (o *outbox) putStats(b protocol.StatsBatch) error {
	env, err := protocol.NewEnvelope(id.New("sts"), protocol.TypeStatsBatch, "", b)
	if err != nil {
		return err
	}
	key := b.InstanceID + "|" + b.ServerDay + "|" + b.Epoch
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.add(env, key); err != nil {
		return err
	}
	last := o.items[len(o.items)-1]
	o.items = slices.DeleteFunc(o.items, func(it *outboxItem) bool {
		if it.StatsKey != key || it == last {
			return false
		}
		o.remove(it) // 样本是当日累计值，新的包含旧的
		return true
	})
	return nil
}

func (o *outbox) add(env protocol.Envelope, statsKey string) error {
	o.seq++
	it := &outboxItem{Seq: o.seq, Envelope: env, StatsKey: statsKey}
	if err := state.WriteJSON(o.path(it), it); err != nil {
		return err
	}
	o.items = append(o.items, it)
	select {
	case o.wake <- struct{}{}:
	default:
	}
	return nil
}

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

// due 返回未发送或超过 resend 仍未确认的消息，并标记为已发送。
func (o *outbox) due(resend time.Duration) []protocol.Envelope {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	var out []protocol.Envelope
	for _, it := range o.items {
		if it.sentAt.IsZero() || now.Sub(it.sentAt) >= resend {
			it.sentAt = now
			out = append(out, it.Envelope)
		}
	}
	return out
}
