package main

import (
	"os"
	"os/exec"
	"testing"
)

func mustMkdirAll(tb testing.TB, path string) {
	tb.Helper()
	if err := os.MkdirAll(path, 0755); err != nil {
		tb.Fatalf("mkdir %s: %v", path, err)
	}
}

func mustWriteFile(tb testing.TB, path, content string) {
	tb.Helper()
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		tb.Fatalf("write %s: %v", path, err)
	}
}

func mustWriteBytes(tb testing.TB, path string, data []byte) {
	tb.Helper()
	if err := os.WriteFile(path, data, 0644); err != nil {
		tb.Fatalf("write %s: %v", path, err)
	}
}

func mustReadFile(tb testing.TB, path string) []byte {
	tb.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		tb.Fatalf("read %s: %v", path, err)
	}
	return data
}

func mustSymlink(tb testing.TB, target, link string) {
	tb.Helper()
	if err := os.Symlink(target, link); err != nil {
		tb.Fatalf("symlink %s -> %s: %v", link, target, err)
	}
}

func execNoShell(cwd, code string) ExecResult {
	noShell := false
	return runCodeExec(ExecRequest{
		Cwd:        cwd,
		AllowShell: &noShell,
		Code:       code,
	})
}

func runGitHelper(tb testing.TB, dir string, args ...string) {
	tb.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Tester",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Tester",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		tb.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
}
