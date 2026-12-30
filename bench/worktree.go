package bench

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// WorktreeHandle manages an isolated detached temporary git worktree checked out
// at a pinned commit SHA so multiple benchmark arms run on byte-for-byte identical
// repository state without mutating the source checkout.
type WorktreeHandle struct {
	RepoRoot    string
	WorktreeDir string
	GitSHA      string

	tmpParent string
	once      sync.Once
}

// CreateTempWorktree creates a detached temporary git worktree for repoDir at ref
// (defaults to "HEAD"). Call Cleanup() when finished to remove and prune the worktree.
func CreateTempWorktree(repoDir, ref string) (*WorktreeHandle, error) {
	if strings.TrimSpace(repoDir) == "" {
		return nil, fmt.Errorf("repoDir is required")
	}
	absRepo, err := filepath.Abs(repoDir)
	if err != nil {
		return nil, fmt.Errorf("resolve repoDir: %w", err)
	}
	topOut, err := runGit(absRepo, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("repoDir %q is not a git repository: %w", absRepo, err)
	}
	repoRoot := strings.TrimSpace(topOut)

	if strings.TrimSpace(ref) == "" {
		ref = "HEAD"
	}
	shaOut, err := runGit(repoRoot, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return nil, fmt.Errorf("resolve git ref %q in %s: %w", ref, repoRoot, err)
	}
	sha := strings.TrimSpace(shaOut)

	tmpParent, err := os.MkdirTemp("", "code-mode-bench-wt-*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir for worktree: %w", err)
	}
	wtDir := filepath.Join(tmpParent, "repo")

	if _, err := runGit(repoRoot, "worktree", "add", "--detach", wtDir, sha); err != nil {
		_ = os.RemoveAll(tmpParent)
		return nil, fmt.Errorf("git worktree add --detach %s %s: %w", wtDir, sha, err)
	}

	return &WorktreeHandle{
		RepoRoot:    repoRoot,
		WorktreeDir: wtDir,
		GitSHA:      sha,
		tmpParent:   tmpParent,
	}, nil
}

// Cleanup forcibly removes the temporary worktree, deletes its temp directory,
// and prunes stale worktree metadata from the parent repository.
func (w *WorktreeHandle) Cleanup() {
	if w == nil {
		return
	}
	w.once.Do(func() {
		_, _ = runGit(w.RepoRoot, "worktree", "remove", "--force", w.WorktreeDir)
		if w.tmpParent != "" {
			_ = os.RemoveAll(w.tmpParent)
		} else if w.WorktreeDir != "" {
			_ = os.RemoveAll(w.WorktreeDir)
		}
		_, _ = runGit(w.RepoRoot, "worktree", "prune")
	})
}

// DiffStat returns `git diff --stat` inside the worktree.
func (w *WorktreeHandle) DiffStat() (string, error) {
	if w == nil || w.WorktreeDir == "" {
		return "", nil
	}
	out, err := runGit(w.WorktreeDir, "diff", "--stat")
	return strings.TrimSpace(out), err
}

// StatusShort returns `git status --short` inside the worktree.
func (w *WorktreeHandle) StatusShort() (string, error) {
	if w == nil || w.WorktreeDir == "" {
		return "", nil
	}
	out, err := runGit(w.WorktreeDir, "status", "--short")
	return strings.TrimSpace(out), err
}

// FullPatch returns a unified diff covering both modified tracked files and
// newly created untracked files inside the temporary worktree.
func (w *WorktreeHandle) FullPatch() (string, error) {
	if w == nil || w.WorktreeDir == "" {
		return "", nil
	}
	_, _ = runGit(w.WorktreeDir, "add", "--intent-to-add", "--all")
	return runGit(w.WorktreeDir, "diff", "HEAD")
}

func runGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = strings.TrimSpace(stdout.String())
		}
		return stdout.String(), fmt.Errorf("%w: %s", err, errMsg)
	}
	return stdout.String(), nil
}

// GradeWorktreeTask grades a real-repository worktree run using an optional shell
// verification command (executed inside worktreeDir) and optional case-insensitive
// expected substrings checked against finalAnswer.
func GradeWorktreeTask(worktreeDir, verifyCmd string, expectSubstrings []string, finalAnswer string) GradeResult {
	return GradeWorktreeTaskWithTimeout(worktreeDir, verifyCmd, expectSubstrings, finalAnswer, defaultWorktreeVerifyTimeout)
}

// GradeWorktreeTaskWithTimeout is like GradeWorktreeTask but bounds verifyCmd
// execution by verifyTimeout (defaults to 3m when <= 0).
func GradeWorktreeTaskWithTimeout(worktreeDir, verifyCmd string, expectSubstrings []string, finalAnswer string, verifyTimeout time.Duration) GradeResult {
	var checksTotal int
	var checksPassed int
	var details []string

	if verifyTimeout <= 0 {
		verifyTimeout = defaultWorktreeVerifyTimeout
	}

	verifyCmd = strings.TrimSpace(verifyCmd)
	if verifyCmd != "" {
		checksTotal++
		ctx, cancel := context.WithTimeout(context.Background(), verifyTimeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", "-c", verifyCmd)
		cmd.Dir = worktreeDir
		configureBenchProcessGroup(cmd)
		var out cappedOutputBuffer
		out.maxSize = maxNativeCommandOutputBytes
		cmd.Stdout = &out
		cmd.Stderr = &out
		err := cmd.Run()
		if err == nil {
			checksPassed++
			details = append(details, fmt.Sprintf("verify_cmd PASS (%s)", trimForGrade(verifyCmd, 80)))
		} else {
			details = append(details, fmt.Sprintf("verify_cmd FAIL (%v): %s", err, trimForGrade(out.String(), 220)))
		}
	}

	if len(expectSubstrings) > 0 {
		lowerAns := strings.ToLower(finalAnswer)
		var missing []string
		for _, want := range expectSubstrings {
			want = strings.TrimSpace(want)
			if want == "" {
				continue
			}
			checksTotal++
			if strings.Contains(lowerAns, strings.ToLower(want)) {
				checksPassed++
			} else {
				missing = append(missing, want)
			}
		}
		if len(missing) == 0 {
			details = append(details, fmt.Sprintf("answer matched all %d expected checks", len(expectSubstrings)))
		} else {
			details = append(details, fmt.Sprintf("missing in answer: %v", missing))
		}
	}

	if checksTotal == 0 {
		passed := strings.TrimSpace(finalAnswer) != ""
		score := 0.0
		if passed {
			score = 1.0
		}
		return GradeResult{
			Passed:  passed,
			Score:   score,
			Details: "no verifyCmd/expectSubstrings configured; checked non-empty answer",
		}
	}

	score := float64(checksPassed) / float64(checksTotal)
	return GradeResult{
		Passed:  checksPassed == checksTotal,
		Score:   score,
		Details: strings.Join(details, "; "),
	}
}
