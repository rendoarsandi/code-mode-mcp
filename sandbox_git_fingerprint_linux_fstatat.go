//go:build linux && (arm64 || riscv64)

package main

import "syscall"

const sysGitFingerprintFstatat = syscall.SYS_FSTATAT
