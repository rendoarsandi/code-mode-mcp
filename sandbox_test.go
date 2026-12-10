package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunCodeExecWorkspaceContainment(t *testing.T) {
	setConfiguredRoot("")
	setServerDefaultCwd("")
	t.Cleanup(func() {
		setConfiguredRoot("")
		setServerDefaultCwd("")
	})

	parent := t.TempDir()
	allowed := filepath.Join(parent, "allowed")
	sub := filepath.Join(allowed, "sub")
	outside := filepath.Join(parent, "outside")
	for _, d := range []string{allowed, sub, outside} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(allowed, "f.txt"), []byte("root"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "f.txt"), []byte("sub"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "f.txt"), []byte("outside"), 0644); err != nil {
		t.Fatal(err)
	}
	symlinkOutside := filepath.Join(allowed, "link-out")
	if err := os.Symlink(outside, symlinkOutside); err != nil {
		t.Fatal(err)
	}
	symlinkInside := filepath.Join(allowed, "link-sub")
	if err := os.Symlink(sub, symlinkInside); err != nil {
		t.Fatal(err)
	}

	traversal := filepath.Join(allowed, "..", "outside")

	// Verify both explicit ConfiguredRoot (-cwd) and CODE_MODE_CWD env var enforce containment.
	for _, mode := range []string{"configured_root", "env_code_mode_cwd"} {
		t.Run(mode, func(t *testing.T) {
			var cfgRoot string
			if mode == "configured_root" {
				cfgRoot = allowed
				t.Setenv("CODE_MODE_CWD", "")
			} else {
				t.Setenv("CODE_MODE_CWD", allowed)
			}

			// Allowed: root itself, subdirectory, and symlink pointing inside root
			for _, tc := range []struct {
				name string
				cwd  string
				want string
			}{
				{"default_root", "", "root"},
				{"explicit_root", allowed, "root"},
				{"subdirectory", sub, "sub"},
				{"symlink_inside", symlinkInside, "sub"},
			} {
				res := runCodeExec(ExecRequest{
					ConfiguredRoot: cfgRoot,
					Cwd:            tc.cwd,
					ReadOnly:       true,
					Code:           `fs.read("f.txt")`,
				})
				if res.Error != "" || res.Result != tc.want {
					t.Fatalf("%s: want %q without error, got err=%q res=%v", tc.name, tc.want, res.Error, res.Result)
				}
			}

			// Rejected: external directory, ../ traversal, symlink pointing outside
			for _, tc := range []struct {
				name string
				cwd  string
			}{
				{"external_dir", outside},
				{"dotdot_traversal", traversal},
				{"symlink_outside", symlinkOutside},
			} {
				for _, ro := range []bool{true, false} {
					res := runCodeExec(ExecRequest{
						ConfiguredRoot: cfgRoot,
						Cwd:            tc.cwd,
						ReadOnly:       ro,
						Code:           `fs.read("f.txt")`,
					})
					if res.Error == "" || !strings.Contains(res.Error, "escapes configured workspace root") {
						t.Fatalf("%s (readOnly=%v): expected containment error, got err=%q res=%v", tc.name, ro, res.Error, res.Result)
					}
					if res.resolvedCwd != "" {
						t.Fatalf("%s (readOnly=%v): expected empty resolvedCwd on rejection, got %q", tc.name, ro, res.resolvedCwd)
					}
				}
			}
		})
	}
}

func TestRunCodeExecSessionCwdContainment(t *testing.T) {
	setConfiguredRoot("")
	setServerDefaultCwd("")
	t.Cleanup(func() {
		setConfiguredRoot("")
		setServerDefaultCwd("")
	})

	parent := t.TempDir()
	allowed := filepath.Join(parent, "allowed")
	sub := filepath.Join(allowed, "sub")
	outside := filepath.Join(parent, "outside")
	for _, d := range []string{allowed, sub, outside} {
		if err := os.MkdirAll(d, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(sub, "f.txt"), []byte("sub"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "f.txt"), []byte("outside"), 0644); err != nil {
		t.Fatal(err)
	}

	sid := "sess-containment-test"

	// 1. Establish valid session cwd inside allowed root
	r1 := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		Cwd:            sub,
		ReadOnly:       true,
		SessionId:      sid,
		ResetSession:   true,
		Code:           `fs.read("f.txt")`,
	})
	if r1.Error != "" || r1.Result != "sub" {
		t.Fatalf("r1 failed: err=%q res=%v", r1.Error, r1.Result)
	}

	// 2. Attempt to switch session cwd outside root -> must fail and NOT mutate sess.cwd
	r2 := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		Cwd:            outside,
		ReadOnly:       true,
		SessionId:      sid,
		Code:           `fs.read("f.txt")`,
	})
	if r2.Error == "" || !strings.Contains(r2.Error, "escapes configured workspace root") {
		t.Fatalf("r2 expected containment error, got err=%q res=%v", r2.Error, r2.Result)
	}

	// 3. Subsequent call omitting cwd still uses previously valid sub directory
	r3 := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      sid,
		Code:           `fs.read("f.txt")`,
	})
	if r3.Error != "" || r3.Result != "sub" {
		t.Fatalf("r3 expected session cwd to remain sub, got err=%q res=%v", r3.Error, r3.Result)
	}

	// 4. If a session already cached an out-of-root cwd before containment was active, it is rejected
	sess := globalSessionPool.acquire(sid, true, false)
	sess.mu.Lock()
	sess.cwd = outside
	sess.mu.Unlock()

	r4 := runCodeExec(ExecRequest{
		ConfiguredRoot: allowed,
		ReadOnly:       true,
		SessionId:      sid,
		Code:           `fs.read("f.txt")`,
	})
	if r4.Error == "" || !strings.Contains(r4.Error, "escapes configured workspace root") {
		t.Fatalf("r4 expected cached outside sess.cwd to be rejected, got err=%q res=%v", r4.Error, r4.Result)
	}
}

func TestRunCodeExecUnconfinedBackwardCompat(t *testing.T) {
	setConfiguredRoot("")
	setServerDefaultCwd("")
	t.Setenv("CODE_MODE_CWD", "")

	dir1 := t.TempDir()
	dir2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir1, "f.txt"), []byte("one"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir2, "f.txt"), []byte("two"), 0644); err != nil {
		t.Fatal(err)
	}

	r1 := runCodeExec(ExecRequest{Cwd: dir1, ReadOnly: true, Code: `fs.read("f.txt")`})
	if r1.Error != "" || r1.Result != "one" {
		t.Fatalf("r1 failed: err=%q res=%v", r1.Error, r1.Result)
	}
	r2 := runCodeExec(ExecRequest{Cwd: dir2, ReadOnly: false, Code: `fs.read("f.txt")`})
	if r2.Error != "" || r2.Result != "two" {
		t.Fatalf("r2 failed: err=%q res=%v", r2.Error, r2.Result)
	}
}
