// zfrp-start is the container entrypoint, not part of the downloaded agent.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"syscall"
	"unsafe"
)

const (
	app        = "/usr/local/bin/zfrp"
	uid        = 10001
	capVersion = 0x20080522 // Linux capability ABI v3 (two 32-bit words)
	chownBit   = 1 << 0
	setpcapBit = 1 << 8
)

type capHeader struct{ version, pid uint32 }
type capData struct{ effective, permitted, inheritable uint32 }

func capabilities(syscallNumber uintptr, data *[2]capData) error {
	header := capHeader{version: capVersion}
	_, _, errno := syscall.RawSyscall(syscallNumber, uintptr(unsafe.Pointer(&header)), uintptr(unsafe.Pointer(data)), 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func prctl(option, arg, arg2 uintptr) (uintptr, error) {
	result, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, option, arg, arg2, 0, 0, 0)
	if errno != 0 {
		return 0, errno
	}
	return result, nil
}

func main() {
	// Linux capabilities and no_new_privs belong to this thread. Exec discards
	// the other Go runtime threads and keeps only these credentials.
	runtime.LockOSThread()
	if err := start(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "容器启动失败：", err)
		os.Exit(1)
	}
}

func start(args []string) error {
	if os.Geteuid() != uid || os.Getegid() != uid {
		// An explicit Docker user override predates this entrypoint. Do not
		// take ownership or change that user's runtime security policy.
		return syscall.Exec(app, append([]string{app}, args...), os.Environ())
	}
	var caps [2]capData
	if err := capabilities(syscall.SYS_CAPGET, &caps); err != nil {
		return err
	}
	if dir := defaultDir(args); dir != "" {
		if err := prepare(dir, caps); err != nil {
			return fmt.Errorf("数据目录 %s：%w", dir, err)
		}
	}
	if err := drop(caps); err != nil {
		return fmt.Errorf("无法放弃容器初始化权限：%w", err)
	}
	return syscall.Exec(app, append([]string{app}, args...), os.Environ())
}

// Do not use file capabilities on arbitrary paths supplied via the environment.
func defaultDir(args []string) string {
	if len(args) == 0 {
		return ""
	}
	var name, dir string
	switch args[0] {
	case "server", "restore-offline":
		name, dir = "ZFRP_DATA_DIR", "/data"
	case "agent":
		name, dir = "ZFRP_AGENT_DIR", "/var/lib/zfrp-agent"
	default:
		return ""
	}
	if value := os.Getenv(name); value != "" && value != dir {
		return ""
	}
	return dir
}

func prepare(dir string, caps [2]capData) error {
	// Inspect metadata without requiring read access: the legacy image can
	// already have a 0700 directory and does not need any startup capabilities.
	var st syscall.Stat_t
	if err := syscall.Lstat(dir, &st); err != nil {
		return err
	}
	if st.Mode&syscall.S_IFMT != syscall.S_IFDIR {
		return errors.New("不是实际目录，未修改数据")
	}
	if st.Uid == uid && st.Gid == uid {
		return nil
	}
	fd, err := syscall.Open(dir, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("无法检查目录是否为空，未修改数据：%w", err)
	}
	file := os.NewFile(uintptr(fd), dir)
	defer file.Close()
	var actual syscall.Stat_t
	if err := syscall.Fstat(fd, &actual); err != nil {
		return err
	}
	if actual.Ino != st.Ino || actual.Dev != st.Dev || actual.Uid != st.Uid || actual.Gid != st.Gid || actual.Mode != st.Mode {
		return errors.New("目录在检查期间发生变化，未修改数据")
	}
	if names, err := file.Readdirnames(1); len(names) != 0 {
		return errors.New("目录非空且属主不是 10001:10001；请先备份并迁移，未修改数据")
	} else if err != io.EOF {
		return fmt.Errorf("无法确定目录为空，未修改数据：%w", err)
	}
	if caps[0].permitted&chownBit == 0 {
		return errors.New("空目录未初始化且无 CHOWN 能力；请先将其设为 10001:10001、0700，未修改数据")
	}
	caps[0].effective = chownBit
	if err := capabilities(syscall.SYS_CAPSET, &caps); err != nil {
		return err
	}
	// Operate on this directory only; never follow links or alter its contents.
	if err := syscall.Fchown(fd, uid, uid); err != nil {
		return err
	}
	if err := syscall.Fchmod(fd, 0700); err != nil {
		return errors.Join(err, syscall.Fchown(fd, int(st.Uid), int(st.Gid)))
	}
	return nil
}

func drop(caps [2]capData) error {
	if caps[0].permitted&setpcapBit != 0 {
		caps[0].effective = setpcapBit
		if err := capabilities(syscall.SYS_CAPSET, &caps); err != nil {
			return err
		}
		for cap := uintptr(0); ; cap++ {
			present, err := prctl(syscall.PR_CAPBSET_READ, cap, 0)
			if errors.Is(err, syscall.EINVAL) {
				break // the kernel's last capability, not the build headers'
			}
			if err != nil {
				return err
			}
			if present != 0 {
				if _, err := prctl(syscall.PR_CAPBSET_DROP, cap, 0); err != nil {
					return err
				}
			}
		}
	}
	// Clearing inheritable/permitted clears ambient capabilities too. Prevent
	// future exec from regaining privileges even if SETPCAP was unavailable.
	if err := capabilities(syscall.SYS_CAPSET, &[2]capData{}); err != nil {
		return err
	}
	_, err := prctl(38 /* PR_SET_NO_NEW_PRIVS */, 1, 0)
	return err
}
