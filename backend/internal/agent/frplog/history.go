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

// reverseReader returns complete physical lines, in reverse order. A budget
// cursor may be inside a line: tail is the original newline offset, or -1
// while discarding an incomplete suffix. A zero tail requests a fresh seek.
type reverseReader struct {
	files     []*file
	i         int
	off, tail int64
	resume    bool
	buf       [reverseBlock]byte
	lo, hi    int64
	read      *scanBudget
}

func backwards(files []*file, before position, tail int64, b *scanBudget) *reverseReader {
	r := &reverseReader{files: files, i: len(files) - 1, read: b, tail: tail, resume: tail != 0}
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
	return rawLine{position{f.Number, r.off}, raw, size, r.resume || size > maxLine+1}, nil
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
			r.priorFile()
			raw = nil
			continue
		}
		if err := r.load(); err != nil {
			return rawLine{}, err
		}
		if r.tail == 0 {
			r.tail = -1
			if r.buf[r.off-r.lo-1] == '\n' {
				r.tail = r.off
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
		c += "." + strconv.FormatInt(r.tail, 16)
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
	before := position{^uint64(0), 0}
	var tail int64
	if q.Cursor != "" {
		a := strings.Split(q.Cursor, ".")
		if len(a) == 4 {
			tail, err = strconv.ParseInt(a[3], 16, 64)
			if err != nil || tail < -1 || tail == 0 {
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
	budget := &scanBudget{ctx: ctx, left: historyScanBytes, deadline: started.Add(historyScanTime)}
	r := backwards(snap.files, before, tail, budget)
	filter := strings.ToLower(q.Contains)
	scrub := newScrubber(src.Secrets)
	used := 0
	for {
		start := r.cursor(snap.epoch)
		// Keep one context window in reserve, even when the main scan stops inside a giant line.
		budget.left -= contextBytes
		var rows []rawLine
		var stop error
		for len(rows) < 128 {
			var row rawLine
			if budget.left < 0 {
				stop = errScanBudget
				break
			}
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
				// At initial position use an exclusive synthetic boundary at the
				// observed EOF (no line is omitted), not a new "latest" query.
				out.NextCursor = start
				break
			}
			if e != nil {
				return out, e
			}
			decoded := make([]protocol.LogLine, len(rows))
			for i := len(rows) - 1; i >= 0; i-- {
				if e := budget.check(); e != nil {
					if !errors.Is(e, errScanBudget) {
						return out, e
					}
					out.NextCursor = start
					slices.Reverse(out.Lines)
					return out, checkHistory(ctx, snap)
				}
				decoded[i] = state.render(rows[i], scrub, cursor(snap.epoch, rows[i].pos.gen, rows[i].pos.off))
			}
			for i, line := range decoded {
				if q.Level != "" && severity[line.Level] < severity[q.Level] || filter != "" && !strings.Contains(strings.ToLower(line.Text), filter) {
					continue
				}
				raw, _ := json.Marshal(line)
				n := len(raw) + 1
				if len(out.Lines) == q.Limit || used+n > historyBytes {
					// Resume at the previous physical line (exclusive), including
					// intervening filtered-out lines as already examined.
					if i > 0 {
						start = decoded[i-1].ID
					}
					out.NextCursor = start
					slices.Reverse(out.Lines)
					if err := checkHistory(ctx, snap); err != nil {
						return protocol.LogsResult{}, err
					}
					return out, nil
				}
				used += n
				out.Lines = append(out.Lines, line)
			}
		}
		if stop != nil {
			out.NextCursor = r.cursor(snap.epoch)
			break
		}
	}
	slices.Reverse(out.Lines)
	if err := checkHistory(ctx, snap); err != nil {
		return protocol.LogsResult{}, err
	}
	return out, nil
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
