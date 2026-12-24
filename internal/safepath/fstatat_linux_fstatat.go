//go:build linux && (arm64 || riscv64)

package safepath

import "syscall"

const sysFstatat = syscall.SYS_FSTATAT
