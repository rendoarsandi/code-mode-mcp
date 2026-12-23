//go:build linux && (386 || arm)

package main

import "syscall"

const sysGitFingerprintFstatat = syscall.SYS_FSTATAT64
