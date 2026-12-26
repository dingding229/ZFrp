package frplog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

const (
	historyScanBytes = 4 << 20
	historyScanTime  = 900 * time.Millisecond
	contextBytes     = 64 << 10
	reverseBlock     = 16 << 10
)

var errScanBudget = errors.New("log scan budget exhausted")

type rawLine struct {
	pos  position
	rank uint64
	raw  []byte
	size int64 // physical bytes, including newline
	long bool
}

type scanBudget struct {
	ctx      context.Context
	left     int64
	deadline time.Time
}

func (b *scanBudget) check() error {
	if err := b.ctx.Err(); err != nil {
		return err
	}
	if time.Now().After(b.deadline) {
		return errScanBudget
	}
	return nil
}

const (
	incompleteSuffix        = -1
	coveredIncompleteSuffix = -2 // the previous page had a proven upper end
)

// reverseReader returns complete physical lines, in reverse order. A budget
// cursor may be inside a line: tail is the original newline offset, or negative
// while discarding an incomplete suffix. A zero tail requests a fresh seek.
type reverseReader struct {
	files            []*file
	i                int
	off, tail        int64
	resume           bool
	buf              [reverseBlock]byte
	lo, hi           int64
	read             *scanBudget
	upper            string
	emptyCurrentRank uint64
}

func backwards(files []*file, before position, tail int64, b *scanBudget) *reverseReader {
	r := &reverseReader{files: files, i: len(files) - 1, read: b, tail: tail, resume: tail != 0}
	if tail == coveredIncompleteSuffix {
		r.tail = incompleteSuffix
	}
	if before.gen != ^uint64(0) {
		// Generation numbers identify inodes, not timestamps. Discovered old
		// archives can have IDs greater than an already indexed active file.
		exact, fallback := -1, -1
		for i, f := range files {
			if f.Number == before.gen {
				exact = i
				break
			}
			if f.Number < before.gen {
				fallback = i
			}
		}
		r.i = exact
		if r.i == -1 {
			r.i = fallback
		}
	}
	if r.i >= 0 {
		f := files[r.i]
		r.off = f.size
		if f.Number == before.gen {
			r.off = min(f.size, before.off)
			if before.off == 0 && tail == 0 {
				// No bytes precede this cursor in its own file. The previous
				// file may end earlier in the position space, but there are
				// no complete rows between that end and this boundary.
				r.upper = logPos(f.rank, 0)
			} else if tail > 0 && tail <= f.size || tail == coveredIncompleteSuffix && before.off < f.size {
				// A scanning cursor excludes the as-yet-unread row at off.
				// The covered suffix variant preserves the verified boundary
				// across pages even when an archive ends in a giant half row.
				r.upper = logPos(f.rank, r.off+1)
			}
			// For ordinary nonzero offsets next() verifies the preceding
			// newline before treating the cursor as a complete-row boundary.
		} else {
			r.tail, r.resume = 0, false
		}
	}
	return r
}
func (r *reverseReader) priorFile() {
	r.i--
	r.lo, r.hi, r.tail, r.resume = 0, 0, 0, false
	if r.i >= 0 {
		r.off = r.files[r.i].size
	}
}
func (r *reverseReader) load() error {
	if r.off > r.lo && r.off <= r.hi {
		return nil
	}
	n := min(r.off, int64(len(r.buf)), r.read.left)
	if n == 0 {
		return errScanBudget
	}
	lo := r.off - n
	if _, err := r.files[r.i].ReadAt(r.buf[:n], lo); err != nil {
		return err
	}
	r.read.left -= n
	r.lo, r.hi = lo, r.off
	return nil
}

// lineAt reads only the timestamp/level prefix when an oversized row was
// resumed mid-line. Charge it to the same budget; on exhaustion the iterator
// still points at this row and can resume without losing it.
func (r *reverseReader) lineAt(raw []byte) (rawLine, error) {
	f := r.files[r.i]
	size := r.tail - r.off
	if r.resume {
		n := min(int64(maxLine), size-1)
		if n > r.read.left {
			return rawLine{}, errScanBudget
		}
		raw = make([]byte, n)
		if _, err := f.ReadAt(raw, r.off); err != nil {
			return rawLine{}, err
		}
		r.read.left -= n
	}
	return rawLine{pos: position{f.Number, r.off}, rank: f.rank, raw: raw, size: size, long: r.resume || size > maxLine+1}, nil
}

func (r *reverseReader) next() (rawLine, error) {
	var raw []byte
	for r.i >= 0 {
		if err := r.read.check(); err != nil {
			return rawLine{}, err
		}
		if r.off == 0 {
			if r.tail > 0 {
				row, err := r.lineAt(raw)
				if err != nil {
					return rawLine{}, err
				}
				r.priorFile()
				return row, nil
			}
			if r.upper == "" && r.emptyCurrentRank != 0 && r.files[r.i].rank == r.emptyCurrentRank {
				// Reaching byte zero without finding a newline proves that
				// the current file contributes no complete row to this page.
				r.upper = logPos(r.emptyCurrentRank, 0)
			}
			r.priorFile()
			raw = nil
			continue
		}
		if err := r.load(); err != nil {
			return rawLine{}, err
		}
		if r.tail == 0 {
			r.tail = incompleteSuffix
			if r.buf[r.off-r.lo-1] == '\n' {
				r.tail = r.off
				if r.upper == "" {
					r.upper = logPos(r.files[r.i].rank, r.tail)
				}
				r.off--
			}
			continue
		}
		data := r.buf[:r.off-r.lo]
		j := bytes.LastIndexByte(data, '\n') + 1
		if r.tail > 0 && !r.resume {
			part := data[j:]
			if len(part) >= maxLine {
				raw = append(raw[:0], part[:maxLine]...)
			} else if len(part) != 0 {
				p := make([]byte, 0, min(maxLine, len(part)+len(raw)))
				p = append(p, part...)
				raw = append(p, raw[:min(len(raw), maxLine-len(p))]...)
			}
		}
		r.off = r.lo + int64(j)
		if j > 0 {
			if r.tail > 0 {
				row, err := r.lineAt(raw)
				if err != nil {
					return rawLine{}, err
				}
				r.tail, r.resume = 0, false
				return row, nil
			}
			r.tail, r.resume = 0, false
		}
	}
	return rawLine{}, io.EOF
}
func (r *reverseReader) cursor(epoch string) string {
	if r.i < 0 || r.tail <= 0 && r.off == 0 && r.i == 0 {
		return ""
	}
	if r.tail > 0 && !r.resume && r.tail-r.off <= maxLine+1 {
		return cursor(epoch, r.files[r.i].Number, r.tail)
	}
	c := cursor(epoch, r.files[r.i].Number, r.off)
	if r.tail != 0 {
		tail := r.tail
		if tail == incompleteSuffix && r.upper != "" {
			tail = coveredIncompleteSuffix
		}
		c += "." + strconv.FormatInt(tail, 16)
	}
	return c
}

// Seed from bounded preceding context. The same byte-distance limit applies
// as live reading; a partial line intersecting the lower boundary is omitted.
func seedContext(ctx context.Context, files []*file, before position, deadline time.Time, rd *scanBudget) (lineState, error) {
	b := &scanBudget{ctx: ctx, left: contextBytes, deadline: deadline}
	if rd != nil {
		b.left = min(b.left, rd.left)
		if b.left < contextBytes {
			return lineState{}, errScanBudget
		}
	}
	initial := b.left
	r := backwards(files, before, 0, b)
	var state lineState
	var dist int64
	var pemKnown bool
	pendingKnown := false
	for {
		row, err := r.next()
		if errors.Is(err, io.EOF) || errors.Is(err, errScanBudget) && b.left == 0 && b.check() == nil {
			break
		}
		if err != nil {
			return lineState{}, err
		}
		dist += row.size
		if dist >= contextBytes {
			break
		}
		if !pendingKnown && !row.long {
			text := string(terminalText(trimCR(row.raw)))
			body := strings.TrimSpace(normalize(text[textBody(text):]))
			if body != "" {
				state.pending = assignments(body, nil)
				state.sincePending = dist
				pendingKnown = true
			}
		}
		if state.level == "" && len(row.raw) > 20 && (row.raw[0] < 32 || row.raw[0] >= '0' && row.raw[0] <= '9') {
			levelTime(terminalText(row.raw), &state.level)
			if state.level != "" {
				state.sinceLevel = dist
			}
		}
		if !pemKnown && !row.long && (bytes.Contains(row.raw, []byte("--")) || bytes.IndexAny(row.raw, `%\`+"\x1b") >= 0) {
			text := normalize(string(terminalText(row.raw)))
			if endPEM.MatchString(text) {
				pemKnown = true
			} else if beginPEM.MatchString(text) {
				pemKnown = true
				state.pem = true
				state.sincePEM = dist
			}
		}
		if state.level != "" && pemKnown && pendingKnown {
			break
		}
	}
	if rd != nil {
		rd.left -= initial - b.left
	}
	return state, nil
}

func (s *Service) Query(ctx context.Context, q protocol.LogsQuery) (protocol.LogsResult, error) {
	out := protocol.LogsResult{Lines: []protocol.LogLine{}}
	if q.Limit < 1 || q.Limit > 1000 || q.Level != "" && severity[q.Level] == 0 || !utf8.ValidString(q.Contains) || utf8.RuneCountInString(q.Contains) > 200 || len(q.Cursor) > 256 {
		return out, invalid()
	}
	// Reserve time for returning and sending a partial result rather than running
	// until the panel's request deadline. Metadata acquisition has its own bound.
	meta, cancel := context.WithTimeout(ctx, historyScanTime)
	src, err := s.source(meta, q.InstanceID)
	if err != nil {
		cancel()
		return out, err
	}
	snap, err := s.snapshot(meta, src)
	cancel()
	if err != nil {
		return out, err
	}
	defer snap.close()
	out.PosEpoch = snap.posEpoch
	before := position{^uint64(0), 0}
	var tail int64
	if q.Cursor != "" {
		a := strings.Split(q.Cursor, ".")
		if len(a) == 4 {
			tail, err = strconv.ParseInt(a[3], 16, 64)
			if err != nil || tail < coveredIncompleteSuffix || tail == 0 {
				return out, invalid()
			}
			a = a[:3]
		}
		var ok bool
		before.gen, before.off, ok = parseCursor(strings.Join(a, "."), snap.epoch)
		if !ok || tail > 0 && (tail <= before.off || tail-before.off <= maxLine+1) {
			return out, invalid()
		}
	}
	started := time.Now()
	budget := &scanBudget{ctx: ctx, left: s.scanBytes, deadline: started.Add(historyScanTime)}
	r := backwards(snap.files, before, tail, budget)
	if q.Cursor == "" && r.i >= 0 && snap.files[r.i].current {
		r.emptyCurrentRank = snap.files[r.i].rank
	}
	filter := strings.ToLower(q.Contains)
	scrub, err := src.scrubber(ctx)
	if err != nil {
		return protocol.LogsResult{}, err
	}
	used := 0
	lower := ""
	finish := func() (protocol.LogsResult, error) {
		if lower != "" && r.upper != "" && lower <= r.upper {
			out.Covered = &protocol.LogCoverage{Start: lower, End: r.upper}
		}
		slices.Reverse(out.Lines)
		if err := checkHistory(ctx, snap); err != nil {
			return protocol.LogsResult{}, err
		}
		return out, nil
	}
	for {
		start := r.cursor(snap.epoch)
		budget.left -= contextBytes
		var rows []rawLine
		var stop error
		for len(rows) < 128 {
			if budget.left < 0 {
				stop = errScanBudget
				break
			}
			var row rawLine
			row, stop = r.next()
			if stop != nil {
				break
			}
			rows = append(rows, row)
		}
		budget.left += contextBytes
		if stop != nil && !errors.Is(stop, io.EOF) && !errors.Is(stop, errScanBudget) {
			return out, stop
		}
		if len(rows) > 0 {
			state, e := seedContext(ctx, snap.files, rows[len(rows)-1].pos, budget.deadline, budget)
			if errors.Is(e, errScanBudget) {
				out.NextCursor = start
				return finish()
			}
			if e != nil {
				return out, e
			}
			decoded := make([]protocol.LogLine, len(rows))
			for i := len(rows) - 1; i >= 0; i-- {
				if e = budget.check(); e != nil {
					if !errors.Is(e, errScanBudget) {
						return out, e
					}
					out.NextCursor = start
					return finish()
				}
				row := rows[i]
				decoded[i] = state.render(row, scrub, cursor(snap.epoch, row.pos.gen, row.pos.off))
				decoded[i].Pos = logPos(row.rank, row.pos.off)
			}
			for i, line := range decoded {
				if src.Suppress != nil && !rows[i].long && src.Suppress(rows[i].raw) ||
					q.Level != "" && severity[line.Level] < severity[q.Level] || filter != "" && !strings.Contains(strings.ToLower(line.Text), filter) {
					lower = line.Pos
					continue
				}
				raw, _ := json.Marshal(line)
				n := len(raw) + 1
				if used+n > historyBytes {
					oldest := out.Lines[len(out.Lines)-1]
					out.NextCursor, lower = oldest.ID, oldest.Pos
					return finish()
				}
				used += n
				out.Lines = append(out.Lines, line)
				lower = line.Pos
				if len(out.Lines) == q.Limit {
					if i != len(decoded)-1 || !errors.Is(stop, io.EOF) {
						out.NextCursor = line.ID
					}
					return finish()
				}
			}
		}
		if stop != nil {
			out.NextCursor = r.cursor(snap.epoch)
			if errors.Is(stop, io.EOF) {
				lower = logPos(0, 0)
				if len(snap.files) > 0 {
					lower = logPos(snap.files[0].rank, 0)
				}
				if r.upper == "" {
					r.upper = lower
				}
			} else if r.i >= 0 && r.tail > 0 {
				// The still-unexamined row may start exactly at off. Exclude it;
				// a resumed page can use this same position as its upper bound.
				off := r.off + 1
				if !r.resume && r.tail-r.off <= maxLine+1 {
					off = r.tail
				}
				lower = logPos(r.files[r.i].rank, off)
			} else if r.i >= 0 && r.tail < 0 {
				// Only an incomplete suffix was discarded here; report the bound
				// when an upper endpoint in this or a newer file is known.
				lower = logPos(r.files[r.i].rank, r.off+1)
			}
			return finish()
		}
	}
}

func checkHistory(ctx context.Context, snap snapshot) error {
	for _, f := range snap.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !matches(f, f.generation) {
			return errSnapshotChanged
		}
	}
	return nil
}
