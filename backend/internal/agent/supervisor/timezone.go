package supervisor

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	agentstate "github.com/dingding229/ZFrp/backend/internal/agent/state"
)

type frpsZone struct {
	location *time.Location
	data     []byte // nil for UTC
}

// Read again for every frps start: time.Local is cached by Go after first use.
// Follow the Linux Go runtime's TZ lookup; absolute names (with or without a
// leading colon) and /etc/localtime can be regular files or symlinks.
func readFrpsZone() (frpsZone, error) {
	var paths []string
	name, set := os.LookupEnv("TZ")
	name = strings.TrimPrefix(name, ":")
	switch {
	case !set:
		name, paths = "Local", []string{"/etc/localtime"}
	case name == "" || name == "UTC":
		return frpsZone{location: time.UTC}, nil
	case filepath.IsAbs(name):
		paths = []string{name}
	case filepath.IsLocal(name) && !strings.Contains(name, ".."):
		for _, dir := range []string{"/usr/share/zoneinfo", "/usr/share/lib/zoneinfo", "/usr/lib/locale/TZ", "/etc/zoneinfo"} {
			paths = append(paths, filepath.Join(dir, name))
		}
	default:
		return frpsZone{}, errors.New("无效的系统时区")
	}
	var last error
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err == nil {
			var loc *time.Location
			loc, err = time.LoadLocationFromTZData(name, raw)
			if err == nil {
				return frpsZone{location: loc, data: raw}, nil
			}
		}
		if last == nil || errors.Is(last, os.ErrNotExist) {
			last = err
		}
	}
	// The runtime may also know named zones from embedded TZ data. Export
	// those rules explicitly rather than depending on frps having that data.
	if set && !filepath.IsAbs(name) {
		if loc, err := time.LoadLocation(name); err == nil {
			return frpsZone{location: loc, data: localTimezoneData(loc, time.Now())}, nil
		}
	}
	return frpsZone{}, last
}

func (s *Supervisor) frpsTimezone(dir string) (string, *time.Location, error) {
	z, err := readFrpsZone()
	if err != nil {
		z = frpsZone{location: time.Local}
		utc := fixedUTC(z.location, time.Now())
		if !missingSystemUTC(err, utc) {
			s.Log.Warn("无法读取 frps 系统时区，沿用 agent 本地时区", "error", err)
		}
		if !utc {
			z.data = localTimezoneData(z.location, time.Now())
		}
	}
	if z.data == nil {
		return "UTC", z.location, nil
	}
	// Keep the exact same TZif rules in both processes even if the system file
	// is replaced before frps first reads it. This runtime file is replaced
	// at each start, not consulted to restore state after an agent restart.
	path, err := filepath.Abs(filepath.Join(dir, ".frps-localtime"))
	if err == nil {
		err = agentstate.WriteFile(path, z.data)
	}
	if err != nil {
		return "", nil, fmt.Errorf("固定 frps 进程时区: %w", err)
	}
	return path, z.location, nil
}

func fixedUTC(loc *time.Location, at time.Time) bool {
	local := at.In(loc)
	_, offset := local.Zone()
	start, end := local.ZoneBounds()
	return offset == 0 && start.IsZero() && end.IsZero()
}

func missingSystemUTC(err error, utc bool) bool {
	var pathErr *os.PathError
	return utc && errors.Is(err, os.ErrNotExist) && errors.As(err, &pathErr) && pathErr.Path == "/etc/localtime"
}

// localTimezoneData is only needed when no readable TZif is available
// (e.g. a cached or embedded timezone). Export its offsets and transitions around the
// present and for the next century; an frps lifetime only uses current dates.
// Use two TZif v2 blocks, with a UTC compatibility block for 32-bit readers.
func localTimezoneData(loc *time.Location, now time.Time) []byte {
	type zone struct {
		name string
		off  int
		dst  bool
	}
	var zones []zone
	var times []int64
	var indexes []byte
	start := now.UTC().AddDate(-1, 0, 0)
	until := now.UTC().AddDate(100, 0, 0)
	for at := start; at.Before(until); {
		local := at.In(loc)
		name, off := local.Zone()
		z := zone{name, off, local.IsDST()}
		j := slices.Index(zones, z)
		if j < 0 {
			j = len(zones)
			zones = append(zones, z)
		}
		if !at.Equal(start) {
			times = append(times, at.Unix())
			indexes = append(indexes, byte(j))
		}
		_, next := local.ZoneBounds()
		if next.IsZero() || !next.After(at) {
			break
		}
		at = next
	}
	header := func(transitionCount, typeCount, charCount int) []byte {
		h := make([]byte, 44)
		copy(h, "TZif2")
		binary.BigEndian.PutUint32(h[32:], uint32(transitionCount))
		binary.BigEndian.PutUint32(h[36:], uint32(typeCount))
		binary.BigEndian.PutUint32(h[40:], uint32(charCount))
		return h
	}
	var names, types []byte
	for _, z := range zones {
		types = binary.BigEndian.AppendUint32(types, uint32(int32(z.off)))
		var dst byte
		if z.dst {
			dst = 1
		}
		types = append(types, dst, byte(len(names)))
		names = append(append(names, z.name...), 0)
	}
	raw := append(header(0, 1, 4), 0, 0, 0, 0, 0, 0, 'U', 'T', 'C', 0)
	raw = append(raw, header(len(times), len(zones), len(names))...)
	for _, seconds := range times {
		raw = binary.BigEndian.AppendUint64(raw, uint64(seconds))
	}
	raw = append(raw, indexes...)
	raw = append(raw, types...)
	raw = append(raw, names...)
	return append(raw, '\n', '\n')
}
