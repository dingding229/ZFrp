package frplog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const maxFiles = 128
const anchorBytes = 4096
const indexName = ".zfrp-log-generations.json"

var errSnapshotChanged = errors.New("log files changed during snapshot")
var errInvalidIndex = errors.New("invalid log generation index")

type generation struct {
	Key     string
	Number  uint64
	Length  int64
	Anchor  [32]byte
	Current bool
}
type index struct {
	Epoch string
	Next  uint64
	Files []generation
}
type file struct {
	*os.File
	generation
	rank    uint64 // in-memory position rank, independent of the persisted ID generation
	name    string
	current bool
	size    int64
}
type snapshot struct {
	epoch      string
	posEpoch   string
	activeOnly bool // the fast poll snapshot omits archived context
	files      []*file
}

func (s snapshot) close() {
	for _, f := range s.files {
		if f != nil {
			f.Close()
		}
	}
}

func readIndex(dir string) (index, error) {
	var idx index
	f, err := os.Open(filepath.Join(dir, indexName))
	if errors.Is(err, os.ErrNotExist) {
		return index{Epoch: randomEpoch(), Next: 1}, nil
	}
	if err != nil {
		return idx, err
	}
	defer f.Close()
	err = json.NewDecoder(io.LimitReader(f, 128<<10)).Decode(&idx)
	b, e := hex.DecodeString(idx.Epoch)
	if err == nil && (e != nil || len(b) != 12 || idx.Next == 0 || len(idx.Files) > maxFiles) {
		err = errInvalidIndex
	}
	if err == nil {
		known := make(map[uint64]bool, len(idx.Files))
		for _, g := range idx.Files {
			if g.Key == "" || g.Number == 0 || g.Number >= idx.Next || g.Length < 0 || known[g.Number] {
				err = errInvalidIndex
				break
			}
			known[g.Number] = true
		}
	}
	if err != nil {
		if !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
			var syntax *json.SyntaxError
			var typeErr *json.UnmarshalTypeError
			if !errors.As(err, &syntax) && !errors.As(err, &typeErr) && !errors.Is(err, errInvalidIndex) {
				return idx, err
			}
		}
		if e := recoverIndex(dir); e != nil {
			return idx, e
		}
		return index{Epoch: randomEpoch(), Next: 1}, nil
	}
	return idx, nil
}
func saveIndex(dir string, idx index) error {
	f, err := os.CreateTemp(dir, ".zfrp-log-index-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if err = json.NewEncoder(f).Encode(idx); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(dir, indexName)); err != nil {
		return err
	}
	return syncDirectory(dir)
}

// fingerprint recognizes append-only growth and normal copy-truncate/overwrite.
// It samples both the start and the former end without storing log text in metadata.
func fingerprint(f *file, n int64) ([32]byte, error) {
	var b [2 * anchorBytes]byte
	k := int(min(n, anchorBytes))
	if k == 0 {
		return sha256.Sum256(nil), nil
	}
	if _, err := f.ReadAt(b[:k], 0); err != nil {
		return [32]byte{}, err
	}
	if _, err := f.ReadAt(b[k:2*k], n-int64(k)); err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(b[:2*k]), nil
}
func matches(f *file, g generation) bool {
	if f.size < g.Length {
		return false
	}
	sum, err := fingerprint(f, g.Length)
	return err == nil && sum == g.Anchor
}

// golib's RotateFileWriter renames frp.log to frp.YYYYMMDD-HHMMSS.log.
func rotationTime(base, name string) (time.Time, error) {
	ext := filepath.Ext(base)
	tail, ok := strings.CutPrefix(name, strings.TrimSuffix(base, ext)+".")
	stamp, suffix := strings.CutSuffix(tail, ext)
	if !ok || !suffix || len(stamp) != len("20060102-150405") {
		return time.Time{}, errSnapshotChanged
	}
	return time.Parse("20060102-150405", stamp)
}

type named struct {
	name string
	info os.FileInfo
}

func names(ctx context.Context, src Source) ([]named, error) {
	dir, base := filepath.Dir(src.Path), filepath.Base(src.Path)
	var out []named
	if src.Rotated != nil {
		rotated, err := src.Rotated()
		if err != nil {
			return nil, err
		}
		if len(rotated) >= maxFiles {
			return nil, errors.New("too many rotated log files")
		}
		for _, name := range rotated {
			if name == base || name != filepath.Base(name) || strings.HasPrefix(name, ".") {
				return nil, errors.New("invalid rotated log file name")
			}
			info, err := os.Lstat(filepath.Join(dir, name))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if info.Mode().IsRegular() {
				out = append(out, named{name, info})
			}
		}
	} else {
		d, err := os.Open(dir)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		defer d.Close()
		for {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			entries, err := d.ReadDir(128)
			for _, e := range entries {
				if _, invalid := rotationTime(base, e.Name()); invalid != nil || !e.Type().IsRegular() {
					continue
				}
				info, err := e.Info()
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				if err != nil {
					return nil, err
				}
				out = append(out, named{e.Name(), info})
				if len(out) >= maxFiles {
					return nil, errors.New("too many rotated log files")
				}
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
		}
		sort.Slice(out, func(i, j int) bool {
			a, _ := rotationTime(base, out[i].name)
			b, _ := rotationTime(base, out[j].name)
			return a.Before(b)
		})
	}
	if len(out) >= maxFiles {
		return nil, errors.New("too many rotated log files")
	}
	info, err := os.Lstat(src.Path)
	if err == nil && info.Mode().IsRegular() {
		out = append(out, named{base, info})
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	return out, nil
}

func scanFiles(ctx context.Context, src Source, idx *index) (s snapshot, changed bool, err error) {
	s.epoch = idx.Epoch
	defer func() {
		if err != nil {
			s.close()
		}
	}()
	entries, err := names(ctx, src)
	if err != nil {
		return s, false, err
	}
	dir := filepath.Dir(src.Path)
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return s, false, err
		}
		handle, openErr := os.Open(filepath.Join(dir, e.name))
		if errors.Is(openErr, os.ErrNotExist) {
			return s, false, errSnapshotChanged
		}
		if openErr != nil {
			return s, false, openErr
		}
		info, statErr := handle.Stat()
		if statErr != nil {
			handle.Close()
			return s, false, statErr
		}
		if !info.Mode().IsRegular() || !os.SameFile(info, e.info) {
			handle.Close()
			return s, false, errSnapshotChanged
		}
		key, keyErr := fileKey(handle, info)
		if keyErr != nil {
			handle.Close()
			return s, false, keyErr
		}
		f := &file{File: handle, name: e.name, size: info.Size(), current: e.name == filepath.Base(src.Path), generation: generation{Key: key}}
		s.files = append(s.files, f)
	}
	old := make(map[string]generation, len(idx.Files))
	var active generation
	for _, g := range idx.Files {
		old[g.Key] = g
		if g.Current {
			active = g
		}
	}
	used := make(map[uint64]bool)
	keys := make(map[string]bool)
	activeRotated := false
	for _, f := range s.files {
		g, ok := old[f.Key]
		if !ok {
			// Migrate older device-qualified xattr keys; the xattr is unique.
			if _, tag, tagged := strings.Cut(f.Key, "tag:"); tagged {
				for _, candidate := range idx.Files {
					if strings.HasSuffix(candidate.Key, ":"+tag) {
						g, ok = candidate, true
						break
					}
				}
			} else {
				// Without a persistent tag, tolerate changed device numbers when
				// an unclaimed inode and its nonempty content anchor both agree.
				_, inode, _ := strings.Cut(f.Key, ":")
				for _, candidate := range idx.Files {
					if _, oldInode, found := strings.Cut(candidate.Key, ":"); inode != "" && found && oldInode == inode && candidate.Length > 0 {
						g, ok = candidate, true
						break
					}
				}
			}
		}
		if ok && matches(f, g) {
			f.Number = g.Number
			if g.Number == active.Number {
				activeRotated = true
			}
		}
	}
	// The old inode may have been truncated in place after a copy. If the newest
	// new archive contains exactly the old append-only prefix, retain its IDs.
	if active.Number != 0 && active.Length > 0 && !activeRotated {
		for i := len(s.files) - 1; i >= 0; i-- {
			f := s.files[i]
			if !f.current && f.Number == 0 && f.Key != active.Key && f.size >= active.Length && matches(f, active) {
				f.Number = active.Number
				break
			}
		}
	}
	// A copy-truncate archive can appear before the live inode is truncated.
	// While that exact data is still present in the live file, do not list a
	// second copy of the same generation.
	var copying *file
	if activeRotated {
		for _, f := range s.files {
			if f.current && f.Number == active.Number {
				sum, e := fingerprint(f, f.size)
				if e == nil {
					for i := len(s.files) - 1; i >= 0; i-- {
						a := s.files[i]
						if !a.current && a.Number == 0 && a.size == f.size && a.size > 0 && matches(a, generation{Length: f.size, Anchor: sum}) {
							copying = a
							break
						}
					}
				}
			}
		}
	}
	kept := s.files[:0]
	defer func() { s.files = kept }()
	for i, f := range s.files {
		if f == copying || keys[f.Key] {
			f.Close()
			continue
		}
		keys[f.Key] = true
		if f.Number == 0 || used[f.Number] {
			f.Number = idx.Next
			idx.Next++
		}
		used[f.Number] = true
		f.Length = f.size
		f.Current = f.current
		f.Anchor, err = fingerprint(f, f.size)
		if err != nil {
			for _, rest := range s.files[i:] {
				rest.Close()
			}
			if errors.Is(err, io.EOF) {
				err = errSnapshotChanged
			}
			return s, false, err
		}
		kept = append(kept, f)
	}
	next := make([]generation, len(kept))
	for i, f := range kept {
		next[i] = f.generation
	}
	changed = len(next) != len(idx.Files)
	if !changed {
		for i, g := range next {
			if old := idx.Files[i]; g.Key != old.Key || g.Number != old.Number || g.Current != old.Current || old.Length == 0 && g.Length > 0 {
				changed = true
				break
			}
		}
	}
	idx.Files = next
	return s, changed, nil
}

func cursor(epoch string, g uint64, off int64) string { return fmt.Sprintf("%s.%x.%x", epoch, g, off) }
func parseCursor(s, epoch string) (uint64, int64, bool) {
	a := strings.Split(s, ".")
	if len(a) != 3 || a[0] != epoch {
		return 0, 0, false
	}
	g, e1 := strconv.ParseUint(a[1], 16, 64)
	off, e2 := strconv.ParseInt(a[2], 16, 64)
	return g, off, e1 == nil && e2 == nil && g > 0 && off >= 0
}
