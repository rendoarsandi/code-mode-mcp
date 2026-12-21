//go:build linux && (arm64 || riscv64)

package main

import "syscall"

const sysGitFstatat = syscall.SYS_FSTATAT
