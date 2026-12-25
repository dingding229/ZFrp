//go:build linux

package frplog

import (
	"encoding/hex"
	"errors"
	"os"
	"runtime"
	"strconv"
	"syscall"
)

const generationAttribute = "user.zfrp_log_identity"
const xattrCreate = 1 // Linux XATTR_CREATE: never overwrite another reader’s tag.

// Linux Stat_t does not expose creation time. Use a per-inode local tag when
// user xattrs are supported, so even identical content in a reused inode after
// agent restart gets a new generation. The open handle pins the actual inode;
// following the user-facing filename here would race file rotation.
func birthTag(f *os.File) string {
	path := "/proc/self/fd/" + strconv.FormatUint(uint64(f.Fd()), 10)
	defer runtime.KeepAlive(f)
	var raw [24]byte
	n, err := syscall.Getxattr(path, generationAttribute, raw[:])
	if errors.Is(err, syscall.ENODATA) {
		b := []byte(randomEpoch())
		err = syscall.Setxattr(path, generationAttribute, b, xattrCreate)
		if err == nil {
			return string(b)
		}
		if errors.Is(err, syscall.EEXIST) {
			n, err = syscall.Getxattr(path, generationAttribute, raw[:])
		}
	}
	if err != nil || n != len(raw) || !validTag(raw[:]) {
		return ""
	}
	return string(raw[:])
}
func validTag(raw []byte) bool { var b [12]byte; _, err := hex.Decode(b[:], raw); return err == nil }
