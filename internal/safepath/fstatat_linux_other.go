//go:build linux && !(amd64 || arm64 || 386 || arm || mips || mipsle || ppc64 || ppc64le || riscv64 || s390x)

package safepath

import "syscall"

func fstatatNoFollowWithEINTR(dirfd int, leaf string, st *syscall.Stat_t) error {
	fd, err := openatWithEINTR(dirfd, leaf, linuxOPath|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = syscall.Close(fd) }()
	for {
		err = syscall.Fstat(fd, st)
		if err != syscall.EINTR {
			return err
		}
	}
}
