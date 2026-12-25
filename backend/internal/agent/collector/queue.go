package collector

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
	"github.com/dingding229/ZFrp/backend/internal/id"
)

const (
	maxPending  = 64
	maxEnvelope = 512 << 10
	maxStreams  = 256
	maxState    = 36 << 20
)

var ErrQueueFull = errors.New("流量待发队列已满且仍在等待确认")

type Stream struct {
	ID       string `json:"stream_id"`
	Sequence int64  `json:"sequence"`
	Epoch    string `json:"epoch"`
	Day      string `json:"day"`
}

type pending struct {
	Batch   protocol.StatsBatch `json:"batch"`
	ID      string              `json:"id"`
	Offered bool                `json:"offered,omitempty"`
}

type queueState struct {
	Streams map[string]Stream `json:"streams"`
	Pending []pending         `json:"pending"`
	Dropped uint64            `json:"dropped"`
}

// Queue has one writer per agent state directory. Sequence high-water marks
// live independently of pending files/items and are committed atomically with
// changes to pending batches. A sent item is immutable until its ack arrives.
type Queue struct {
	mu      sync.Mutex
	path    string
	state   queueState
	blocked error
}

func Open(dir string) (*Queue, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	// There is only one owner of a state directory. A killed writer may leave
	// an unpublished tempfile; it cannot contain an offered batch.
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, file := range files {
		if strings.HasPrefix(file.Name(), ".traffic-") && file.Type().IsRegular() {
			if err := os.Remove(filepath.Join(dir, file.Name())); err != nil {
				return nil, err
			}
		}
	}
	q := &Queue{path: filepath.Join(dir, "traffic.json"), state: queueState{Streams: map[string]Stream{}}}
	f, err := os.Open(q.path)
	if errors.Is(err, os.ErrNotExist) {
		return q, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxState+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxState || json.Unmarshal(raw, &q.state) != nil || !validState(q.state) {
		return nil, errors.New("流量队列损坏或超限；保留原文件，不重用序列")
	}
	return q, nil
}

func validState(s queueState) bool {
	if s.Streams == nil || len(s.Streams) > maxStreams || len(s.Pending) > maxPending {
		return false
	}
	for k, v := range s.Streams {
		if !validID(k) || !validID(v.ID) || !validID(v.Epoch) || v.Sequence <= 0 {
			return false
		}
		if _, err := time.Parse(time.DateOnly, v.Day); err != nil {
			return false
		}
	}
	seq := map[string]int64{}
	ids := map[string]bool{}
	for _, p := range s.Pending {
		b := p.Batch
		v := s.Streams[b.InstanceID]
		if !validID(p.ID) || ids[p.ID] || !validBatch(b) || b.StreamID != v.ID || b.Sequence <= seq[b.InstanceID] || b.Sequence > v.Sequence || p.Offered && seq[b.InstanceID] != 0 {
			return false
		}
		ids[p.ID] = true
		seq[b.InstanceID] = b.Sequence
	}
	return true
}

func validID(s string) bool { return len(s) > 0 && len(s) <= 128 }
func validBatch(b protocol.StatsBatch) bool {
	if !validID(b.InstanceID) || !validID(b.Epoch) || b.SampledAt.IsZero() || len(b.Proxies) > maxProxies {
		return false
	}
	if _, err := time.Parse(time.DateOnly, b.ServerDay); err != nil {
		return false
	}
	seen := make(map[string]bool, len(b.Proxies))
	for _, p := range b.Proxies {
		if !validID(p.Name) || seen[p.Name] || p.TodayIn < 0 || p.TodayOut < 0 || p.CurrentConns < 0 {
			return false
		}
		seen[p.Name] = true
	}
	return true
}

// Streams is a snapshot for the link adapter's handshake. A new stream must
// be bound to the current connection before its first envelope is offered.
func (q *Queue) Streams() map[string]Stream {
	q.mu.Lock()
	defer q.mu.Unlock()
	return maps.Clone(q.state.Streams)
}
func (q *Queue) Dropped() uint64 { q.mu.Lock(); defer q.mu.Unlock(); return q.state.Dropped }

func (q *Queue) Record(b protocol.StatsBatch) error {
	if !validBatch(b) {
		return errors.New("无效的 frps 流量样本")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.blocked != nil {
		return q.blocked
	}
	next := q.state
	next.Streams = maps.Clone(next.Streams)
	next.Pending = slices.Clone(next.Pending)
	st, ok := next.Streams[b.InstanceID]
	if !ok {
		if len(next.Streams) >= maxStreams {
			return errors.New("frps 流数量超限")
		}
		st.ID = id.New("str")
	}
	if st.Sequence == math.MaxInt64 {
		return errors.New("frps 流序号耗尽")
	}
	if b.Epoch == st.Epoch && b.ServerDay < st.Day {
		b.ServerDay = st.Day
	}
	st.Sequence++
	st.Epoch, st.Day = b.Epoch, b.ServerDay
	b.StreamID, b.Sequence = st.ID, st.Sequence
	b.Proxies = slices.Clone(b.Proxies)
	it := pending{ID: id.New("sts"), Batch: b}
	env, err := it.envelope()
	if err != nil {
		return err
	}
	raw, err := json.Marshal(env)
	if err != nil {
		return err
	}
	if len(raw) > maxEnvelope {
		return errors.New("frps 流量样本大小超限")
	}
	next.Streams[b.InstanceID] = st
	// Coalesce only a consecutive compatible tail for this instance, never
	// across date/epoch transitions, disappearances or counter regressions.
	for i := len(next.Pending) - 1; i >= 0; i-- {
		old := next.Pending[i]
		if old.Batch.InstanceID != b.InstanceID {
			continue
		}
		if !old.Offered && covers(b, old.Batch) {
			next.Pending = slices.Delete(next.Pending, i, i+1)
		}
		break
	}
	if len(next.Pending) >= maxPending {
		i := slices.IndexFunc(next.Pending, func(p pending) bool { return !p.Offered })
		if i < 0 {
			return ErrQueueFull
		}
		next.Pending = slices.Delete(next.Pending, i, i+1)
		if next.Dropped < math.MaxUint64 {
			next.Dropped++
		}
	}
	next.Pending = append(next.Pending, it)
	return q.save(next)
}

func covers(b, old protocol.StatsBatch) bool {
	if b.Epoch != old.Epoch || b.ServerDay != old.ServerDay || len(b.Proxies) != len(old.Proxies) {
		return false
	}
	newer := make(map[string]protocol.ProxySample, len(b.Proxies))
	for _, p := range b.Proxies {
		newer[p.Name] = p
	}
	for _, p := range old.Proxies {
		n, ok := newer[p.Name]
		if !ok || n.TodayIn < p.TodayIn || n.TodayOut < p.TodayOut {
			return false
		}
	}
	return true
}

func (p pending) envelope() (protocol.Envelope, error) {
	e, err := protocol.NewEnvelope(p.ID, protocol.TypeStatsBatch, "", p.Batch)
	e.SentAt = p.Batch.SampledAt // Stable across transport retries and restarts.
	return e, err
}

// Ready returns at most one envelope per bound instance. Its durable Offered
// bit must be committed before handing it to the transport. Calling it again
// before Confirm returns the same message, so retries should be paced by link.
func (q *Queue) Ready(bound map[string]string) ([]protocol.Envelope, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.blocked != nil {
		return nil, q.blocked
	}
	next := q.state
	next.Pending = slices.Clone(next.Pending)
	var out []protocol.Envelope
	var changed bool
	seen := map[string]bool{}
	for i, p := range next.Pending {
		key := p.Batch.InstanceID
		if seen[key] || bound[key] != p.Batch.StreamID {
			continue
		}
		seen[key] = true
		e, err := p.envelope()
		if err != nil {
			return nil, err
		}
		out = append(out, e)
		if !p.Offered {
			next.Pending[i].Offered = true
			changed = true
		}
	}
	if changed {
		if err := q.save(next); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Confirm removes only an actually offered item with a matching panel ack ID.
func (q *Queue) Confirm(replyTo string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.blocked != nil {
		return q.blocked
	}
	i := slices.IndexFunc(q.state.Pending, func(p pending) bool { return p.Offered && p.ID == replyTo })
	if i < 0 {
		return nil
	}
	next := q.state
	next.Pending = slices.Delete(slices.Clone(next.Pending), i, i+1)
	return q.save(next)
}

// Forget retires local state for permanently deleted instances after the
// transport has settled their queue. Temporarily stopped instances keep it.
func (q *Queue) Forget(instanceID string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.blocked != nil {
		return q.blocked
	}
	if slices.ContainsFunc(q.state.Pending, func(p pending) bool { return p.Batch.InstanceID == instanceID }) {
		return errors.New("实例仍有待确认的流量")
	}
	if _, ok := q.state.Streams[instanceID]; !ok {
		return nil
	}
	next := q.state
	next.Streams = maps.Clone(next.Streams)
	delete(next.Streams, instanceID)
	return q.save(next)
}

func (q *Queue) save(next queueState) error {
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if len(raw) > maxState {
		return errors.New("流量队列文件过大")
	}
	dir := filepath.Dir(q.path)
	f, err := os.CreateTemp(dir, ".traffic-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = io.Copy(f, bytes.NewReader(raw))
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), q.path); err != nil {
		return err
	}
	q.state = next
	parent, err := os.Open(dir)
	if err == nil {
		err = errors.Join(parent.Sync(), parent.Close())
	}
	if err != nil {
		// Rename may or may not survive a crash; do not offer a message or reuse
		// an uncertain sequence in this process after the durability barrier fails.
		q.blocked = fmt.Errorf("流量队列目录同步失败：%w", err)
		return q.blocked
	}
	return nil
}
