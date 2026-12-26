// Package frplog reads frp logs on the device. Raw log text never leaves it.
package frplog

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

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
	// ReadSecrets runs after pinning file sizes, so concurrent credential
	// changes cannot put a newer credential in the scanned bytes.
	ReadSecrets func(context.Context) ([]string, error)
	// Suppress may hide lines conclusively attributable to the local collector.
	// It does not change offsets, context parsing, or coverage.
	Suppress func([]byte) bool
}

func (s Source) scrubber(ctx context.Context) (scrubber, error) {
	secrets := s.Secrets
	if s.ReadSecrets != nil {
		current, err := s.ReadSecrets(ctx)
		if err != nil {
			return scrubber{}, err
		}
		secrets = append(append([]string(nil), secrets...), current...)
	}
	return newScrubber(secrets), nil
}

type Resolver func(ctx context.Context, instanceID string) (Source, error)

// Sender must use the session that received the subscription command.
type Sender func(context.Context, protocol.Type, any) error

type Service struct {
	resolve          Resolver
	writeIndex       func(string, index) error
	poll             time.Duration
	readFailureLimit time.Duration
	scanBytes        int64
	files            sync.Map // resolved directory -> *fileState; unrelated instances never wait
	mu               sync.Mutex
	subs             map[string]*live
	slots            chan struct{}
}

func New(resolve Resolver) *Service {
	return &Service{resolve: resolve, writeIndex: saveIndex, scanBytes: historyScanBytes, poll: defaultPoll, readFailureLimit: 30 * time.Second, subs: make(map[string]*live), slots: make(chan struct{}, maxSubscriptions)}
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

type fileState struct {
	gate      chan struct{}
	idx       index
	disk      os.FileInfo
	retry     time.Time // nonzero only when disk capacity prevented persistence
	positions logPositions
}

func sameIndexFile(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func (s *Service) persist(dir string, state *fileState, idx index, changed bool) error {
	if !changed && state.retry.IsZero() || time.Now().Before(state.retry) {
		return nil
	}
	if err := s.writeIndex(dir, idx); err != nil {
		if !errors.Is(err, syscall.ENOSPC) && !errors.Is(err, syscall.EDQUOT) {
			return err
		}
		if state.retry.IsZero() {
			slog.Warn("frp log generation index could not be persisted: storage full")
		}
		state.retry = time.Now().Add(5 * time.Second)
	} else {
		state.retry = time.Time{}
	}
	state.disk, _ = activeInfo(filepath.Join(dir, indexName))
	return nil
}

func (s *Service) snapshot(ctx context.Context, src Source, liveFile ...*file) (snapshot, error) {
	dir := filepath.Dir(src.Path)
	v, _ := s.files.LoadOrStore(dir, &fileState{gate: make(chan struct{}, 1)})
	state := v.(*fileState)
	select {
	case state.gate <- struct{}{}:
		defer func() { <-state.gate }()
	case <-ctx.Done():
		return snapshot{}, ctx.Err()
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		state.idx = index{}
		state.disk, state.retry = nil, time.Time{}
		if state.positions.epoch == "" {
			state.positions.epoch = randomEpoch()
		}
		return snapshot{posEpoch: state.positions.epoch}, nil
	} else if err != nil {
		return snapshot{}, err
	}
	disk, err := activeInfo(filepath.Join(dir, indexName))
	if err != nil {
		return snapshot{}, err
	}
	if !sameIndexFile(disk, state.disk) {
		state.idx = index{}
		state.retry = time.Time{}
	}
	state.disk = disk
	for attempt := 0; attempt < 3; attempt++ {
		if err := ctx.Err(); err != nil {
			return snapshot{}, err
		}
		idx := state.idx
		fresh := idx.Epoch == ""
		if fresh {
			var err error
			idx, err = readIndex(dir)
			if err != nil {
				return snapshot{}, err
			}
		}
		before, err := activeInfo(src.Path)
		if err != nil {
			return snapshot{}, err
		}
		// Stable active inode: do not reopen the entire rotation catalog on a tail poll.
		if !fresh && src.Rotated == nil && len(liveFile) > 0 && liveFile[0] != nil && before != nil && before.Mode().IsRegular() {
			old := liveFile[0]
			for j, g := range idx.Files {
				if !g.Current || g.Number != old.Number || g.Key != old.Key {
					continue
				}
				f, e := os.Open(src.Path)
				if errors.Is(e, os.ErrNotExist) {
					break
				}
				if e != nil {
					return snapshot{}, e
				}
				info, e := f.Stat()
				if e != nil {
					f.Close()
					return snapshot{}, e
				}
				prior, e := old.Stat()
				if e != nil {
					f.Close()
					return snapshot{}, e
				}
				active := &file{File: f, generation: g, size: info.Size(), current: true}
				if !os.SameFile(info, before) || !os.SameFile(info, prior) || !matches(active, g) {
					f.Close()
					break
				}
				if active.size != g.Length {
					active.Length = active.size
					active.Anchor, e = fingerprint(active, active.size)
					if e != nil {
						f.Close()
						if errors.Is(e, io.EOF) {
							break
						}
						return snapshot{}, e
					}
					idx.Files = append([]generation(nil), idx.Files...)
					idx.Files[j] = active.generation
				}
				if e = s.persist(dir, state, idx, g.Length == 0 && active.Length > 0); e != nil {
					f.Close()
					return snapshot{}, e
				}
				state.idx = idx
				active.rank = state.positions.ranks[active.Number]
				return snapshot{epoch: idx.Epoch, posEpoch: state.positions.epoch, activeOnly: true, files: []*file{active}}, nil
			}
		}
		out, changed, err := scanFiles(ctx, src, &idx)
		if errors.Is(err, errSnapshotChanged) {
			continue
		}
		if err != nil {
			return snapshot{}, err
		}
		after, err := activeInfo(src.Path)
		if err != nil {
			out.close()
			return snapshot{}, err
		}
		if (before == nil) != (after == nil) || before != nil && !os.SameFile(before, after) {
			out.close()
			continue
		}
		if err := s.persist(dir, state, idx, changed); err != nil {
			out.close()
			return snapshot{}, err
		}
		state.idx = idx
		state.disk, _ = activeInfo(filepath.Join(dir, indexName))
		state.positions.assign(&out)
		return out, nil
	}
	return snapshot{}, errSnapshotChanged
}

// Device metadata is advisory. Preserve corruption for investigation, then rebuild.
func recoverIndex(dir string) error {
	backup := filepath.Join(dir, indexName+".corrupt-"+randomEpoch())
	if err := os.Rename(filepath.Join(dir, indexName), backup); err != nil {
		return err
	}
	slog.Warn("corrupt frp log generation index preserved and rebuilt")
	return nil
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
	header   = regexp.MustCompile(`^(\d{4}[-/]\d\d[-/]\d\d[ T]\d\d:\d\d:\d\d(?:[.,]\d{1,9})?)\s+\[([TDIWE]|TRACE|DEBUG|INFO|WARN|ERROR)\]`)
	levels   = map[string]string{"T": "trace", "D": "debug", "I": "info", "W": "warn", "E": "error", "TRACE": "trace", "DEBUG": "debug", "INFO": "info", "WARN": "warn", "ERROR": "error"}
	severity = map[string]int{"trace": 1, "debug": 2, "info": 3, "warn": 4, "error": 5}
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
