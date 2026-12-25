// Package frplog reads frp logs on the device. Raw log text never leaves it.
package frplog

import (
	"bufio"
	"bytes"
	"container/list"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dingding229/ZFrp/backend/internal/agent/protocol"
)

const (
	maxLine          = 2048
	historyBytes     = 3 << 20
	maxSubscriptions = 32
	chunkLines       = 16 // Even all JSON-escaped 2 KiB lines are below the panel frame bound.
	rate             = 200
	defaultPoll      = 100 * time.Millisecond
)

// Source is provided by the supervisor only for a known, existing instance.
// Secrets includes current and retained historical literal values (e.g. frp
// tokens) that could be present without labels. Resolve must not read log text.
// Rotated, if supplied, lists uncompressed names oldest to newest, excluding Path.
type Source struct {
	Path    string
	Secrets []string
	Rotated func() ([]string, error)
}
type Resolver func(ctx context.Context, instanceID string) (Source, error)
type Sender func(context.Context, protocol.LogChunk) error

type Service struct {
	resolve Resolver
	poll    time.Duration
	files   sync.Mutex // serializes generation metadata writes, not line scans
	mu      sync.Mutex
	subs    map[string]*live
	slots   chan struct{}
}

func New(resolve Resolver) *Service {
	return &Service{resolve: resolve, poll: defaultPoll, subs: make(map[string]*live), slots: make(chan struct{}, maxSubscriptions)}
}
func randomEpoch() string { var b [12]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }
func invalid() *protocol.Error {
	return &protocol.Error{Code: protocol.ErrInvalid, Message: "日志参数无效"}
}
func offlineSource() *protocol.Error {
	return &protocol.Error{Code: protocol.ErrUnsupported, Message: "日志读取未接线"}
}

func (s *Service) source(ctx context.Context, id string) (Source, error) {
	if s.resolve == nil {
		return Source{}, offlineSource()
	}
	if id == "" || len(id) > 128 {
		return Source{}, invalid()
	}
	src, err := s.resolve(ctx, id)
	if err != nil {
		return src, err
	}
	if !filepath.IsAbs(src.Path) {
		return src, errors.New("log path must be absolute")
	}
	return src, nil
}
func (s *Service) snapshot(src Source) (snapshot, error) {
	s.files.Lock()
	defer s.files.Unlock()
	dir := filepath.Dir(src.Path)
	// A known instance may not yet have a log directory. Never create it:
	// the supervisor owns its lifecycle, including concurrent removal.
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return snapshot{}, nil
	} else if err != nil {
		return snapshot{}, err
	}
	var idx index
	var out snapshot
	var changed bool
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		idx, err = readIndex(dir)
		if err != nil {
			return snapshot{}, err
		}
		before, e := activeInfo(src.Path)
		if e != nil {
			return snapshot{}, e
		}
		out, changed, err = scanFiles(src, &idx)
		if errors.Is(err, errSnapshotChanged) {
			continue
		}
		if err != nil {
			return snapshot{}, err
		}
		after, e := activeInfo(src.Path)
		if e != nil {
			out.close()
			return snapshot{}, e
		}
		if before == nil && after == nil || before != nil && after != nil && os.SameFile(before, after) {
			break
		}
		out.close()
		err = errSnapshotChanged
	}
	if err != nil {
		return snapshot{}, err
	}
	if !changed {
		if _, e := os.Stat(filepath.Join(dir, indexName)); errors.Is(e, os.ErrNotExist) {
			changed = true
		}
	}
	if changed {
		if err = saveIndex(dir, idx); err != nil {
			out.close()
			return snapshot{}, err
		}
	}
	return out, nil
}

func activeInfo(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return info, err
}

type position struct {
	gen uint64
	off int64
}
type scanner struct {
	off   int64 // last byte observed + 1; partial data lives in raw
	start int64
	raw   []byte
	long  bool
}

// scan ignores unterminated lines until a newline appears, including when only
// the last few bytes of a multibyte character or a secret arrived in this poll.
func (a *scanner) scan(ctx context.Context, f *file, limit int64, visit func(int64, []byte, bool) error) error {
	if a.off >= limit {
		return nil
	}
	r := bufio.NewReaderSize(io.NewSectionReader(f, a.off, limit-a.off), 4096)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		b, err := r.ReadSlice(10)
		a.off += int64(len(b))
		complete := err == nil
		if complete {
			b = b[:len(b)-1]
		}
		if !a.long {
			if len(b) > maxLine-len(a.raw) {
				a.long = true
				a.raw = append(a.raw, b[:maxLine-len(a.raw)]...)
			} else {
				a.raw = append(a.raw, b...)
			}
		}
		if complete {
			if err := visit(a.start, a.raw, a.long); err != nil {
				return err
			}
			a.raw = a.raw[:0]
			a.long = false
			a.start = a.off
		} else if err != bufio.ErrBufferFull {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

var (
	header     = regexp.MustCompile(`^(\d{4}[-/]\d\d[-/]\d\d[ T]\d\d:\d\d:\d\d(?:[.,]\d{1,9})?)\s+\[([TDIWE]|TRACE|DEBUG|INFO|WARN|ERROR)\]`)
	sensitive  = regexp.MustCompile(`(?i)\b(?:[a-z_.-]*(?:token|password|passwd|secret|authorization|api[_-]?key|cookie|credential)[a-z_.-]*\s*["\x27]?\s*[:=]|(?:basic|bearer)\s+\S+|[a-z][a-z0-9+.-]*://[^\s/]+@)`)
	headerOnly = regexp.MustCompile(`(?i)\b(?:token|password|passwd|secret|authorization|api[_-]?key|cookie|credential)\b`)
	levels     = map[string]string{"T": "trace", "D": "debug", "I": "info", "W": "warn", "E": "error", "TRACE": "trace", "DEBUG": "debug", "INFO": "info", "WARN": "warn", "ERROR": "error"}
	severity   = map[string]int{"trace": 1, "debug": 2, "info": 3, "warn": 4, "error": 5}
)

// terminalText strips terminal escapes before matching credentials, so ANSI cannot
// split a key or value. Unterminated escape sequences are discarded to end of line.
func terminalText(raw []byte) []byte {
	out := make([]byte, 0, len(raw))
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c != 27 {
			if c == 9 || c >= 32 && c != 127 {
				out = append(out, c)
			}
			continue
		}
		i++
		if i >= len(raw) {
			break
		}
		switch raw[i] {
		case 91: // CSI
			for i++; i < len(raw); i++ {
				if raw[i] >= 64 && raw[i] <= 126 {
					break
				}
			}
		case 93, 80, 94, 95, 88: // OSC, DCS, PM, APC, SOS
			for i++; i < len(raw); i++ {
				if raw[i] == 7 {
					break
				}
				if raw[i] == 27 && i+1 < len(raw) && raw[i+1] == 92 {
					i++
					break
				}
			}
		default:
			for i < len(raw) && raw[i] >= 32 && raw[i] <= 47 {
				i++
			}
		}
	}
	return out
}
func levelTime(raw []byte, curr *string) *time.Time {
	m := header.FindSubmatch(raw)
	if m == nil {
		return nil
	}
	*curr = levels[string(m[2])]
	stamp := strings.ReplaceAll(strings.ReplaceAll(string(m[1]), "/", "-"), "T", " ")
	t, err := time.ParseInLocation("2006-01-02 15:04:05", stamp, time.Local)
	if err != nil {
		return nil
	}
	t = t.UTC()
	return &t
}
func line(raw []byte, long bool, level *string, src Source, id string) protocol.LogLine {
	var stamp *time.Time
	if len(raw) > 0 {
		raw = terminalText(raw)
		stamp = levelTime(raw, level)
	}
	text := "[REDACTED: oversized log line]"
	if !long {
		text = strings.ToValidUTF8(string(raw), "\uFFFD")
		// Fail closed for credential-bearing lines, including unlabeled continuation
		// syntax and quoted values with spaces. Never include a partial match or key.
		if sensitive.MatchString(text) || headerOnly.MatchString(text) {
			text = "[REDACTED]"
		} else {
			for _, secret := range src.Secrets {
				parts := strings.FieldsFunc(secret, func(r rune) bool { return r == 10 || r == 13 })
				for _, part := range parts {
					if strings.Contains(text, part) || strings.Contains(string(raw), part) {
						text = "[REDACTED]"
						break
					}
				}
			}
		}
	}
	if len(text) > maxLine {
		text = "[REDACTED: oversized log line]"
	}
	return protocol.LogLine{ID: id, Level: *level, Time: stamp, Text: text}
}

// Query returns a stable exclusive cursor and ascending physical log order.
// A forward scan retains only the newest matching page, preserving inherited
// levels across files and across arbitrarily many continuation lines.
func (s *Service) Query(ctx context.Context, q protocol.LogsQuery) (protocol.LogsResult, error) {
	out := protocol.LogsResult{Lines: []protocol.LogLine{}}
	if q.Limit < 1 || q.Limit > 1000 || q.Level != "" && severity[q.Level] == 0 || !utf8.ValidString(q.Contains) || utf8.RuneCountInString(q.Contains) > 200 || len(q.Cursor) > 256 {
		return out, invalid()
	}
	src, err := s.source(ctx, q.InstanceID)
	if err != nil {
		return out, err
	}
	snap, err := s.snapshot(src)
	if err != nil {
		return out, err
	}
	defer snap.close()
	before := position{^uint64(0), 0}
	if q.Cursor != "" {
		var ok bool
		before.gen, before.off, ok = parseCursor(q.Cursor, snap.epoch)
		if !ok {
			return out, invalid()
		}
	}
	var page list.List
	type row struct {
		line protocol.LogLine
		n    int
	}
	var used int
	var more bool
	filter := strings.ToLower(q.Contains)
	var level string
	for _, f := range snap.files {
		if f.Number > before.gen {
			break
		}
		end := f.size
		if f.Number == before.gen {
			end = min(end, before.off)
		}
		var sc scanner
		err = sc.scan(ctx, f, end, func(off int64, b []byte, long bool) error {
			l := line(b, long, &level, src, cursor(snap.epoch, f.Number, off))
			if q.Level != "" && severity[l.Level] < severity[q.Level] || filter != "" && !strings.Contains(strings.ToLower(l.Text), filter) {
				return nil
			}
			raw, _ := json.Marshal(l)
			n := len(raw) + 1
			page.PushBack(row{l, n})
			used += n
			for page.Len() > q.Limit || used > historyBytes {
				head := page.Front()
				used -= head.Value.(row).n
				page.Remove(head)
				more = true
			}
			return nil
		})
		if err != nil {
			return out, err
		}
		if !matches(f, f.generation) {
			return out, errors.New("log file changed during query; retry")
		}
	}
	for e := page.Front(); e != nil; e = e.Next() {
		out.Lines = append(out.Lines, e.Value.(row).line)
	}
	if more && len(out.Lines) > 0 {
		out.NextCursor = out.Lines[0].ID
	}
	return out, nil
}

// HandleQuery adapts the O1 wire command to Query without depending on O1 link.
func (s *Service) HandleQuery(ctx context.Context, cmd protocol.Envelope) (protocol.LogsResult, error) {
	q, err := protocol.Decode[protocol.LogsQuery](cmd)
	if err != nil {
		return protocol.LogsResult{}, invalid()
	}
	return s.Query(ctx, q)
}

// Keep whitespace handling consistent with frp CRLF output; scanner retains
// all other bytes so credential matching is independent of read boundaries.
func trimCR(b []byte) []byte { return bytes.TrimSuffix(b, []byte{13}) }
