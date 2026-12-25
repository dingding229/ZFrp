package frplog

import (
	"context"
	"errors"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

type live struct {
	ctx        context.Context
	cancel     context.CancelFunc
	ack        chan bool
	done       chan struct{}
	epoch      string
	gen        uint64
	scan       scanner
	level      string
	keep       *file // keep previous active inode alive through rename/unlink
	queued     []protocol.LogLine
	dropped    int
	next, used int
	sent       [rate]time.Time
}

// Prepare fixes a read position and starts buffering before returning success.
// afterResult(true) MUST be called only after the matching success result has
// physically been written to the same device session. On failure call it with
// false. ctx and send must both be scoped to that exact O1 session.
func (s *Service) Prepare(ctx context.Context, q protocol.LogsSubscribe, send Sender) (afterResult func(bool), err error) {
	if q.SubscriptionID == "" || len(q.SubscriptionID) > 128 || send == nil {
		return nil, invalid()
	}
	select {
	case s.slots <- struct{}{}:
	default:
		return nil, &protocol.Error{Code: protocol.ErrInternal, Message: "设备日志订阅过多"}
	}
	run := false
	defer func() {
		if !run {
			<-s.slots
		}
	}()
	src, err := s.source(ctx, q.InstanceID)
	if err != nil {
		return nil, err
	}
	snap, err := s.snapshot(src)
	if err != nil {
		return nil, err
	}
	l := &live{ack: make(chan bool, 1), done: make(chan struct{}), epoch: snap.epoch}
	defer func() {
		if !run {
			snap.close()
		}
	}()
	for _, f := range snap.files {
		l.scan = scanner{}
		l.gen = f.Number
		if err = l.scan.scan(ctx, f, f.size, func(_ int64, b []byte, _ bool) error { levelTime(terminalText(b), &l.level); return nil }); err != nil {
			return nil, err
		}
		if !matches(f, f.generation) {
			return nil, errors.New("log file changed during subscribe; retry")
		}
		if f.current {
			l.keep = f
		}
	}
	for _, f := range snap.files {
		if f != l.keep {
			f.Close()
		}
	}
	l.ctx, l.cancel = context.WithCancel(ctx)
	s.mu.Lock()
	if s.subs[q.SubscriptionID] != nil {
		s.mu.Unlock()
		l.cancel()
		return nil, invalid()
	}
	s.subs[q.SubscriptionID] = l
	s.mu.Unlock()
	run = true
	go s.tail(l, q, send)
	return func(ok bool) {
		select {
		case l.ack <- ok:
		default:
		}
	}, nil
}

func (s *Service) HandleSubscribe(ctx context.Context, e protocol.Envelope, send Sender) (func(bool), error) {
	q, err := protocol.Decode[protocol.LogsSubscribe](e)
	if err != nil {
		return nil, invalid()
	}
	return s.Prepare(ctx, q, send)
}
func (s *Service) Unsubscribe(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l := s.subs[id]; l != nil {
		l.cancel()
		delete(s.subs, id)
	}
}
func (s *Service) HandleUnsubscribe(e protocol.Envelope) error {
	q, err := protocol.Decode[protocol.LogsUnsubscribe](e)
	if err != nil || q.SubscriptionID == "" || len(q.SubscriptionID) > 128 {
		return invalid()
	}
	s.Unsubscribe(q.SubscriptionID)
	return nil
}

func (s *Service) tail(l *live, q protocol.LogsSubscribe, send Sender) {
	defer close(l.done)
	defer func() {
		l.cancel()
		if l.keep != nil {
			l.keep.Close()
		}
		s.mu.Lock()
		if s.subs[q.SubscriptionID] == l {
			delete(s.subs, q.SubscriptionID)
		}
		s.mu.Unlock()
		<-s.slots
	}()
	tick := time.NewTicker(s.poll)
	defer tick.Stop()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	var ack <-chan bool = l.ack
	var wait <-chan time.Time = deadline.C
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-wait:
			return
		case ok := <-ack:
			if !ok {
				return
			}
			ack = nil
			wait = nil
			if l.flush(q.SubscriptionID, send) != nil {
				return
			}
		case <-tick.C:
			src, err := s.source(l.ctx, q.InstanceID)
			if err != nil {
				continue
			}
			snap, err := s.snapshot(src)
			if err != nil {
				continue
			}
			l.read(snap, src)
			if ack == nil && l.flush(q.SubscriptionID, send) != nil {
				return
			}
		}
	}
}

func (l *live) read(snap snapshot, src Source) {
	if snap.epoch == "" {
		return
	}
	if l.epoch != snap.epoch {
		if l.keep != nil {
			l.keep.Close()
			l.keep = nil
		}
		l.gen, l.scan, l.level, l.epoch = 0, scanner{}, "", snap.epoch
	}
	// If an old file is no longer visible, consume its final bytes from the open
	// inode before proceeding. With copy-truncate the anchor invalidates that inode.
	found := false
	for _, f := range snap.files {
		if f.Number == l.gen {
			found = true
			break
		}
	}
	if !found && l.keep != nil && l.keep.Number == l.gen {
		if st, err := l.keep.Stat(); err == nil && st.Size() >= l.scan.off {
			l.keep.size = st.Size()
			if matches(l.keep, l.keep.generation) {
				l.consume(snap.epoch, l.keep, src)
			}
		}
	}
	var keep *file
	for _, f := range snap.files {
		if f.Number >= l.gen {
			if f.Number != l.gen {
				l.gen = f.Number
				l.scan = scanner{}
			}
			l.consume(snap.epoch, f, src)
		}
		if f.current {
			keep = f
		} else {
			f.Close()
		}
	}
	if l.keep != nil && (keep != nil || found) {
		l.keep.Close()
		l.keep = nil
	}
	if keep != nil {
		l.keep = keep
	}
}

func (l *live) consume(epoch string, f *file, src Source) {
	oldScan := l.scan
	oldScan.raw = append([]byte(nil), oldScan.raw...)
	oldLevel, n, dropped := l.level, len(l.queued), l.dropped
	err := l.scan.scan(l.ctx, f, f.size, func(off int64, b []byte, long bool) error {
		if len(l.queued) >= rate {
			if l.dropped < 1<<30 {
				l.dropped++
			}
			if len(b) > 0 {
				levelTime(terminalText(b), &l.level)
			}
			return nil
		}
		l.queued = append(l.queued, line(trimCR(b), long, &l.level, src, cursor(epoch, f.Number, off)))
		return nil
	})
	if err != nil || !matches(f, f.generation) {
		// Do not expose lines read across a concurrent truncation/rewrite.
		l.scan, l.level, l.dropped = oldScan, oldLevel, dropped
		clear(l.queued[n:])
		l.queued = l.queued[:n]
	}
}

func (l *live) allow(now time.Time) bool {
	if l.used == rate && now.Sub(l.sent[l.next]) < time.Second {
		return false
	}
	l.sent[l.next] = now
	l.next = (l.next + 1) % rate
	if l.used < rate {
		l.used++
	}
	return true
}
func (l *live) flush(id string, send Sender) error {
	// Reserve the rolling budget per emitted frame. The next frame is considered
	// only after the previous write, so a blocked write cannot accumulate sends.
	for len(l.queued) > 0 || l.dropped > 0 {
		if err := l.ctx.Err(); err != nil {
			return err
		}
		n := min(len(l.queued), chunkLines)
		batch := make([]protocol.LogLine, 0, n)
		for _, row := range l.queued[:n] {
			if l.allow(time.Now()) {
				batch = append(batch, row)
			} else {
				l.dropped++
			}
		}
		clear(l.queued[:n])
		l.queued = l.queued[n:]
		if len(batch) > 0 || len(l.queued) == 0 && l.dropped > 0 {
			ctx, cancel := context.WithTimeout(l.ctx, 5*time.Second)
			err := send(ctx, protocol.LogChunk{SubscriptionID: id, Lines: batch, Dropped: l.dropped})
			cancel()
			if err != nil {
				return err
			}
			l.dropped = 0
		}
	}
	l.queued = nil
	return nil
}
