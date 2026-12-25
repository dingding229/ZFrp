// Package events 是进程内的事件总线：业务模块发布，realtime 转发给浏览器，alert 据此判断告警。
// 事件只用于通知，不保证送达；可靠数据必须先写入数据库。
package events

import (
	"sync"
	"sync/atomic"
	"time"
)

type Topic string

const (
	NodeChanged     Topic = "node.changed"
	InstanceChanged Topic = "instance.changed"
	TunnelChanged   Topic = "tunnel.changed"
	RevisionChanged Topic = "revision.changed"
	UpgradeChanged  Topic = "upgrade.changed"
	TrafficUpdated  Topic = "traffic.updated"
	AlertChanged    Topic = "alert.changed"
	BackupChanged   Topic = "backup.changed"
	NodeEvent       Topic = "node.event"
	LoginFailed     Topic = "auth.login_failed"
)

// Event 的 Data 必须可序列化为 JSON，且不得含敏感信息。
type Event struct {
	Topic    Topic     `json:"topic"`
	EntityID string    `json:"entity_id,omitempty"`
	At       time.Time `json:"at"`
	Data     any       `json:"data,omitempty"`
}

// Subscription 是一个订阅者。
type Subscription struct {
	C       <-chan Event
	c       chan Event
	dropped atomic.Int64
	bus     *Bus
}

// Dropped 返回因处理过慢而丢弃的事件数；大于 0 时订阅者应重新读取完整状态。
func (s *Subscription) Dropped() int64 { return s.dropped.Load() }

// Close 停止订阅。不关闭 C，接收方应同时监听自己的 context。
func (s *Subscription) Close() {
	s.bus.mu.Lock()
	defer s.bus.mu.Unlock()
	delete(s.bus.subs, s)
}

type Bus struct {
	mu   sync.RWMutex
	subs map[*Subscription]struct{}
}

func NewBus() *Bus { return &Bus{subs: map[*Subscription]struct{}{}} }

func (b *Bus) Subscribe(buffer int) *Subscription {
	c := make(chan Event, buffer)
	s := &Subscription{C: c, c: c, bus: b}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.subs[s] = struct{}{}
	return s
}

// Publish 从不阻塞。应在事务提交之后调用。
func (b *Bus) Publish(topic Topic, entityID string, data any) {
	e := Event{Topic: topic, EntityID: entityID, At: time.Now().UTC(), Data: data}
	b.mu.RLock()
	defer b.mu.RUnlock()
	for s := range b.subs {
		select {
		case s.c <- e:
		default:
			s.dropped.Add(1)
		}
	}
}
