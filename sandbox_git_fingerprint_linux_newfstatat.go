//go:build linux && (amd64 || ppc64 || ppc64le || s390x)

package main

import "syscall"

const sysGitFingerprintFstatat = syscall.SYS_NEWFSTATAT
