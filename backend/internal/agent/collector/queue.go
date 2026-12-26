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
	maxPending        = 64
	maxEnvelope       = 512 << 10
	maxStreams        = 256
	maxState          = 36 << 20
	reconnectInterval = 30 * time.Second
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
	Streams         map[string]Stream `json:"streams"`
	Pending         []pending         `json:"pending"`
	Dropped         uint64            `json:"dropped"`
	ReportedDropped uint64            `json:"reported_dropped,omitempty"`
}

// Queue has one writer per agent state directory. Sequence high-water marks
// live independently of pending files/items and are committed atomically with
// changes to pending batches. A sent item is immutable until its ack arrives.
type Queue struct {
	mu          sync.Mutex
	path        string
	state       queueState
	blocked     error
	reconnectAt time.Time
	attempted   map[string]string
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
	q := &Queue{path: filepath.Join(dir, "streams.json"), state: queueState{Streams: map[string]Stream{}}}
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
	if s.Streams == nil || len(s.Streams) > maxStreams || len(s.Pending) > maxPending || s.ReportedDropped > s.Dropped {
		return false
	}
	for k, v := range s.Streams {
		if !validID(k) || !validID(v.ID) || v.Sequence < 0 {
			return false
		}
		if v.Sequence == 0 {
			if v.Epoch != "" || v.Day != "" {
				return false
			}
			continue
		}
		if !validID(v.Epoch) {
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

// EnsureStream persists the stream before the frps process/dashboard is ready.
// Call for every local frps (including stopped ones) before sending hello.
func (q *Queue) EnsureStream(instanceID string) (string, error) {
	if !validID(instanceID) {
		return "", errors.New("无效的 frps 实例标识")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.blocked != nil {
		return "", q.blocked
	}
	if st, ok := q.state.Streams[instanceID]; ok {
		return st.ID, nil
	}
	if len(q.state.Streams) >= maxStreams {
		return "", errors.New("frps 流数量超限")
	}
	next := q.state
	next.Streams = maps.Clone(next.Streams)
	st := Stream{ID: id.New("str")}
	next.Streams[instanceID] = st
	if err := q.save(next); err != nil {
		return "", err
	}
	return st.ID, nil
}

// PrepareHello adds the already durable frps stream IDs to a copy of the reports.
// Return the exact map that the link should later pass to Ready/RequestReconnect.
func (q *Queue) PrepareHello(reports []protocol.InstanceReport) ([]protocol.InstanceReport, map[string]string, error) {
	out := slices.Clone(reports)
	bound := map[string]string{}
	var failed int
	var first error
	for i, r := range out {
		if r.Kind != protocol.KindFRPS {
			continue
		}
		st, err := q.EnsureStream(r.InstanceID)
		if err != nil {
			failed++
			if first == nil {
				first = err
			}
			out[i].StreamID = ""
			continue
		}
		out[i].StreamID = st
		bound[r.InstanceID] = st
	}
	if first != nil {
		return out, bound, fmt.Errorf("%d 个 frps 未能宣告流量流: %w", failed, first)
	}
	return out, bound, nil
}

// RequestReconnect asks link to make a fresh hello when an unannounced
// stream has pending samples. The callback must be nonblocking and must not
// call back into Queue. A rejected request never consumes the attempt.
func (q *Queue) RequestReconnect(bound map[string]string, now time.Time, request func() bool) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.blocked != nil || !q.reconnectAt.IsZero() && now.Sub(q.reconnectAt) < reconnectInterval {
		return false
	}
	var unannounced map[string]string
	for _, p := range q.state.Pending {
		id, stream := p.Batch.InstanceID, p.Batch.StreamID
		if bound[id] != stream && q.attempted[id] != stream {
			if unannounced == nil {
				unannounced = make(map[string]string)
			}
			unannounced[id] = stream
		}
	}
	if len(unannounced) == 0 || !request() {
		return false
	}
	if q.attempted == nil {
		q.attempted = make(map[string]string)
	}
	maps.Copy(q.attempted, unannounced)
	q.reconnectAt = now
	return true
}

// Streams is a snapshot for the link adapter's handshake. A replacement
// stream must be announced in hello before its first envelope is offered.
func (q *Queue) Streams() map[string]Stream {
	q.mu.Lock()
	defer q.mu.Unlock()
	return maps.Clone(q.state.Streams)
}

// Blocked reports a failed durability barrier. The process cannot safely
// reuse the queue until it has been reopened from disk.
func (q *Queue) Blocked() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.blocked != nil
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
		i := evictionIndex(next.Pending, b.InstanceID)
		if i < 0 {
			// Refuse the new batch without exposing its uncommitted sequence.
			refused := q.state
			if refused.Dropped < math.MaxUint64 {
				refused.Dropped++
			}
			return errors.Join(ErrQueueFull, q.save(refused))
		}
		next.Pending = slices.Delete(next.Pending, i, i+1)
		if next.Dropped < math.MaxUint64 {
			next.Dropped++
		}
	}
	next.Pending = append(next.Pending, it)
	return q.save(next)
}

// Evict the oldest unsent batch of the instance using most slots. Count
// the incoming batch too; a flapping frps should exhaust its own history first.
func evictionIndex(items []pending, incoming string) int {
	counts := map[string]int{incoming: 1}
	for _, p := range items {
		counts[p.Batch.InstanceID]++
	}
	index, best := -1, -1
	for i, p := range items {
		if n := counts[p.Batch.InstanceID]; !p.Offered && n > best {
			index, best = i, n
		}
	}
	return index
}

func (q *Queue) dropNotice() (total, delta uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.state.Dropped, q.state.Dropped - q.state.ReportedDropped
}

func (q *Queue) markDropNotice(total uint64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.blocked != nil {
		return q.blocked
	}
	if total <= q.state.ReportedDropped {
		return nil
	}
	next := q.state
	next.ReportedDropped = min(total, next.Dropped)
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

// Ready returns at most one envelope per approved instance. Its durable Offered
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

// PruneRemoved retires streams and pending samples of permanently removed
// instances in one write. Such samples can no longer be attributed on the
// panel; keeping them until ACK would block reclamation while offline, or
// forever when the removed instance can no longer be announced.
// The nonblocking predicate must not call back into Queue.
func (q *Queue) PruneRemoved(removed func(string) bool) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.blocked != nil {
		return q.blocked
	}
	var deleted map[string]bool
	for id := range q.state.Streams {
		if removed(id) {
			if deleted == nil {
				deleted = make(map[string]bool)
			}
			deleted[id] = true
		}
	}
	if len(deleted) == 0 {
		return nil
	}
	next := q.state
	next.Streams = maps.Clone(next.Streams)
	for id := range deleted {
		delete(next.Streams, id)
	}
	next.Pending = slices.DeleteFunc(slices.Clone(next.Pending), func(p pending) bool { return deleted[p.Batch.InstanceID] })
	if err := q.save(next); err != nil {
		return err
	}
	for id := range deleted {
		delete(q.attempted, id)
	}
	return nil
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
