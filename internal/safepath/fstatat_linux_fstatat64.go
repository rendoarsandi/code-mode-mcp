//go:build linux && (386 || arm || mips || mipsle)

package safepath

import "syscall"

const sysFstatat = syscall.SYS_FSTATAT64
