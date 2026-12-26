package frplog

import (
	"bytes"
	"context"
	"errors"
	"io"
	"time"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

type live struct {
	ctx          context.Context
	cancel       context.CancelFunc
	ack          chan bool
	done         chan struct{}
	epoch        string
	posEpoch     string
	boundary     string
	epochChanged bool
	resetNotice  bool
	gen          uint64
	rank         uint64
	scan         scanner
	state        lineState
	skipPartial  bool
	keep         *file // keep previous active inode alive through rename/unlink
	queued       []liveLine
	dropped      int
	next, used   int
	sent         [rate]time.Time
}

type liveLine struct {
	line   protocol.LogLine
	end    string
	hidden bool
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
	init, stop := context.WithTimeout(ctx, historyScanTime)
	defer stop()
	src, err := s.source(init, q.InstanceID)
	if err != nil {
		return nil, err
	}
	snap, err := s.snapshot(init, src)
	if err != nil {
		return nil, err
	}
	defer snap.close()
	l := &live{ack: make(chan bool, 1), done: make(chan struct{}), epoch: snap.epoch, posEpoch: snap.posEpoch}
	if err = l.seekEnd(init, snap); err != nil {
		return nil, err
	}
	defer func() {
		if !run && l.keep != nil {
			l.keep.Close()
		}
	}()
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

// seekEnd establishes the same tail boundary for a new subscription and for
// a live subscription whose persistent generation index was rebuilt. The
// snapshot keeps ownership of all handles except the transferred active file.
func (l *live) seekEnd(ctx context.Context, snap snapshot) error {
	var gen, rank uint64
	var scan scanner
	var state lineState
	var skipPartial bool
	boundary := logPos(0, 0)
	var keep *file
	if last := len(snap.files) - 1; last >= 0 {
		f := snap.files[last]
		gen, rank = f.Number, f.rank
		size := min(f.size, int64(contextBytes))
		data := make([]byte, size)
		if _, err := f.ReadAt(data, f.size-size); err != nil && !(size == 0 && err == io.EOF) {
			return err
		}
		end := bytes.LastIndexByte(data, '\n') + 1
		start := f.size - size + int64(end)
		scan = scanner{off: f.size, start: start, long: len(data)-end > maxLine, raw: append([]byte(nil), data[end:min(len(data), end+maxLine)]...)}
		skipPartial = end == 0 && f.size > size
		boundary = logPos(f.rank, start)
		if skipPartial {
			start = 0
			boundary = ""
		}
		deadline, ok := ctx.Deadline()
		if !ok {
			deadline = time.Now().Add(historyScanTime)
		}
		var err error
		state, err = seedContext(ctx, snap.files, position{f.Number, start}, deadline, nil)
		if err != nil {
			return err
		}
		if err = checkHistory(ctx, snap); err != nil {
			return err
		}
		if f.current {
			keep = f
			snap.files[last] = nil
		}
	}
	if l.keep != nil {
		l.keep.Close()
	}
	l.gen, l.rank, l.scan, l.state, l.skipPartial, l.boundary, l.keep = gen, rank, scan, state, skipPartial, boundary, keep
	return nil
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
	var failingSince time.Time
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
			l.flush(q.SubscriptionID, send)
		case <-tick.C:
			rctx, stop := context.WithTimeout(l.ctx, 500*time.Millisecond)
			src, err := s.source(rctx, q.InstanceID)
			if err == nil {
				err = s.pollLive(rctx, src, l)
			}
			stop()
			if err != nil {
				l.drop(1) // unknown line count; signal the reader to backfill
				if failingSince.IsZero() {
					failingSince = time.Now()
				}
				if ack == nil && time.Since(failingSince) >= s.readFailureLimit {
					l.end(q.SubscriptionID, send, tick.C)
					return
				}
				continue
			}
			failingSince = time.Time{}
			if ack == nil {
				l.flush(q.SubscriptionID, send)
			}
		}
	}
}

func (l *live) end(id string, send Sender, tick <-chan time.Time) {
	for l.ctx.Err() == nil {
		ctx, cancel := context.WithTimeout(l.ctx, 30*time.Second)
		err := send(ctx, protocol.TypeLogsEnded, protocol.LogsEnded{SubscriptionID: id, Code: protocol.LogsReadFailed})
		cancel()
		if err == nil {
			return
		}
		select {
		case <-l.ctx.Done():
			return
		case <-tick:
		}
	}
}

func (s *Service) pollLive(ctx context.Context, src Source, l *live) error {
	var active *file
	if l.keep != nil && l.gen == l.keep.Number {
		active = l.keep
	}
	snap, err := s.snapshot(ctx, src, active)
	if err != nil {
		return err
	}
	if snap.activeOnly && (l.posEpoch != snap.posEpoch || l.epoch != snap.epoch) {
		// Rebuilding level and PEM state requires the preceding archives,
		// even if the active inode itself has not changed.
		snap.close()
		snap, err = s.snapshot(ctx, src)
		if err != nil {
			return err
		}
	}
	return l.read(ctx, snap, src)
}

func (l *live) read(ctx context.Context, snap snapshot, src Source) error {
	defer func() { snap.close() }()
	if snap.epoch == "" {
		if l.epoch != "" {
			return errors.New("log directory disappeared")
		}
		return nil
	}
	if l.epoch != "" && l.epoch != snap.epoch {
		if err := l.seekEnd(ctx, snap); err != nil {
			return err
		}
		l.drop(len(l.queued))
		clear(l.queued)
		l.queued = nil
		l.epoch, l.posEpoch = snap.epoch, snap.posEpoch
		l.epochChanged, l.resetNotice = false, true
		return nil
	}
	rebased := l.posEpoch != snap.posEpoch
	if rebased && !l.skipPartial {
		// Recompute once, from the full snapshot supplied by pollLive. Do not
		// commit the epoch or discard pending rows until seeding succeeds, so
		// a failed seed is retried with archive context on the next poll.
		for _, f := range snap.files {
			if f.Number != l.gen {
				continue
			}
			deadline, ok := ctx.Deadline()
			if !ok {
				deadline = time.Now().Add(historyScanTime)
			}
			state, err := seedContext(ctx, snap.files, position{l.gen, l.scan.start}, deadline, nil)
			if err != nil {
				return err
			}
			l.state = state
			break
		}
	}
	if rebased {
		// Pending old-epoch rows cannot be sent under the new ordering. A
		// separate marker also notifies quiet subscriptions of the change.
		l.drop(len(l.queued))
		clear(l.queued)
		l.queued = nil
		l.boundary = ""
		l.posEpoch, l.epochChanged = snap.posEpoch, true
		l.rank = 0
		if l.keep != nil {
			l.keep.Close()
			l.keep = nil
		}
	}
	if l.epoch != snap.epoch {
		if l.keep != nil {
			l.keep.Close()
			l.keep = nil
		}
		l.gen, l.rank, l.scan, l.state, l.epoch, l.skipPartial = 0, 0, scanner{}, lineState{}, snap.epoch, false
	}
	scrub, err := src.scrubber(ctx)
	if err != nil {
		return err
	}
	budget := int64(1 << 20)
	start := 0
	found := false
	for i, f := range snap.files {
		if f.Number == l.gen {
			start, l.rank = i, f.rank
			found = true
			break
		}
	}

	if !found && l.gen != 0 {
		// After a chronological insertion, ID generations are no longer
		// ordered. A pruned active inode must not make the tail read older
		// archives (which may have higher generation numbers) again.
		for start < len(snap.files) {
			f := snap.files[start]
			if l.rank != 0 && f.rank > l.rank || l.rank == 0 && f.Number >= l.gen {
				break
			}
			start++
		}
		if start < len(snap.files) && l.keep == nil {
			l.drop(1)
		}
	}
	if !found && l.keep != nil && l.keep.Number == l.gen {
		st, err := l.keep.Stat()
		if err != nil {
			return err
		}
		l.keep.size = st.Size()
		if !matches(l.keep, l.keep.generation) {
			l.drop(1)
		} else {
			if err = l.consume(ctx, snap.epoch, l.keep, scrub, src.Suppress, &budget); err != nil {
				return err
			}
			if l.scan.off < l.keep.size {
				return nil
			}
		}
	}
	for i := start; i < len(snap.files); i++ {
		f := snap.files[i]
		if f.Number != l.gen {
			l.gen, l.rank, l.scan, l.skipPartial = f.Number, f.rank, scanner{}, false
		}
		if err := l.consume(ctx, snap.epoch, f, scrub, src.Suppress, &budget); err != nil {
			return err
		}
		if f.current {
			if l.keep != nil {
				l.keep.Close()
			}
			l.keep = f
			snap.files[i] = nil // transfer ownership
		}
		if l.scan.off < f.size {
			return nil
		}
	}
	return nil
}

func (l *live) consume(ctx context.Context, epoch string, f *file, scrub scrubber, suppress func([]byte) bool, budget *int64) error {
	oldScan := l.scan
	oldScan.raw = append([]byte(nil), oldScan.raw...)
	var oldEnd string
	if len(l.queued) != 0 {
		oldEnd = l.queued[len(l.queued)-1].end
	}
	oldState, n, dropped, skip := l.state, len(l.queued), l.dropped, l.skipPartial
	limit := min(f.size, l.scan.off+*budget)
	err := l.scan.scan(ctx, f, limit, func(off int64, b []byte, long bool) error {
		if l.skipPartial {
			l.skipPartial = false
			l.drop(1)
			return nil
		}
		row := rawLine{pos: position{f.Number, off}, raw: b, long: long, size: l.scan.off - off}
		if suppress != nil && !long && suppress(b) {
			l.state.observe(row)
			end := logPos(f.rank, l.scan.off)
			if len(l.queued) == 0 {
				l.queued = append(l.queued, liveLine{hidden: true, end: end})
			} else {
				l.queued[len(l.queued)-1].end = end
			}
			return nil
		}
		if len(l.queued) >= rate {
			l.drop(1)
			l.state.observe(row)
			return nil
		}
		line := l.state.render(row, scrub, cursor(epoch, f.Number, off))
		line.Pos = logPos(f.rank, off)
		l.queued = append(l.queued, liveLine{line: line, end: logPos(f.rank, l.scan.off)})
		return nil
	})
	if err != nil || !matches(f, f.generation) {
		l.scan, l.state, l.dropped, l.skipPartial = oldScan, oldState, dropped, skip
		clear(l.queued[n:])
		l.queued = l.queued[:n]
		if n != 0 {
			l.queued[n-1].end = oldEnd
		}
		if err == nil {
			err = errSnapshotChanged
		}
		return err
	}
	*budget -= l.scan.off - oldScan.off
	return nil
}

func (l *live) drop(n int) { l.dropped = min(l.dropped+n, 1<<30) }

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
	if l.resetNotice {
		ctx, cancel := context.WithTimeout(l.ctx, 30*time.Second)
		err := send(ctx, protocol.TypeLogChunk, protocol.LogChunk{SubscriptionID: id, PosEpoch: l.posEpoch, Lines: []protocol.LogLine{}})
		cancel()
		if err != nil {
			return err
		}
		l.resetNotice = false
	}
	// Reserve the rolling budget per emitted frame. The next frame is considered
	// only after the previous write, so a blocked write cannot accumulate sends.
	uncertain := l.dropped > 0 || l.epochChanged
	for len(l.queued) > 0 || l.dropped > 0 || l.epochChanged {
		if err := l.ctx.Err(); err != nil {
			return err
		}
		n := min(len(l.queued), chunkLines)
		batch := make([]protocol.LogLine, 0, n)
		end := ""
		for _, row := range l.queued[:n] {
			if row.hidden {
				end = row.end
			} else if l.allow(time.Now()) {
				batch = append(batch, row.line)
				end = row.end
			} else {
				l.drop(1)
				uncertain = true
			}
		}
		clear(l.queued[:n])
		l.queued = l.queued[n:]
		if end != "" || len(l.queued) == 0 && (l.dropped > 0 || l.epochChanged) {
			chunk := protocol.LogChunk{SubscriptionID: id, Lines: batch, Dropped: l.dropped, PosEpoch: l.posEpoch}
			if !uncertain && end != "" && (l.boundary != "" || len(batch) > 0) {
				start := l.boundary
				if start == "" {
					start = batch[0].Pos
				}
				chunk.Covered = &protocol.LogCoverage{Start: start, End: end}
			}
			ctx, cancel := context.WithTimeout(l.ctx, 30*time.Second)
			err := send(ctx, protocol.TypeLogChunk, chunk)
			cancel()
			if err != nil {
				l.drop(max(1, len(batch)))
				l.boundary = ""
				return err
			}
			l.dropped = 0
			l.epochChanged = false
			l.boundary = end
		}
	}
	if uncertain {
		l.boundary = ""
	}
	l.queued = nil
	return nil
}
