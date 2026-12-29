package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"code-mode-mcp/bench"
)

func TestWriteJSONReport(t *testing.T) {
	t.Run("writes valid indented json", func(t *testing.T) {
		outPath := filepath.Join(t.TempDir(), "report.json")
		payload := struct {
			Name   string   `json:"name"`
			Passed int      `json:"passed"`
			Arms   []string `json:"arms"`
		}{
			Name:   "offline",
			Passed: 3,
			Arms:   []string{"native", "codemode"},
		}

		if err := writeJSONReport(outPath, payload); err != nil {
			t.Fatalf("writeJSONReport() unexpected error: %v", err)
		}

		got, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("os.ReadFile() unexpected error: %v", err)
		}

		want := "{\n  \"name\": \"offline\",\n  \"passed\": 3,\n  \"arms\": [\n    \"native\",\n    \"codemode\"\n  ]\n}"
		if string(got) != want {
			t.Errorf("written JSON mismatch:\ngot:\n%s\nwant:\n%s", string(got), want)
		}
	})

	t.Run("returns error on missing directory", func(t *testing.T) {
		outPath := filepath.Join(t.TempDir(), "nonexistent", "report.json")
		err := writeJSONReport(outPath, map[string]int{"ok": 1})
		if err == nil {
			t.Fatal("writeJSONReport() expected error for missing directory, got nil")
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("writeJSONReport() error = %v, want errors.Is(err, os.ErrNotExist)", err)
		}
	})

	t.Run("returns error on unmarshalable value without creating file", func(t *testing.T) {
		outPath := filepath.Join(t.TempDir(), "bad.json")
		err := writeJSONReport(outPath, make(chan int))
		if err == nil {
			t.Fatal("writeJSONReport() expected marshal error, got nil")
		}
		if _, statErr := os.Stat(outPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("expected no file to be created on marshal error, stat err = %v", statErr)
		}
	})
}

func TestParseDelimitedFlag(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		sep  string
		want []string
	}{
		{
			name: "empty string",
			raw:  "",
			sep:  ",",
			want: nil,
		},
		{
			name: "whitespace only",
			raw:  "   \t\n  ",
			sep:  ",",
			want: nil,
		},
		{
			name: "comma delimiters and blanks only",
			raw:  " , , \t , ",
			sep:  ",",
			want: nil,
		},
		{
			name: "comma list with spaces and blanks",
			raw:  " native, , codemode , ",
			sep:  ",",
			want: []string{"native", "codemode"},
		},
		{
			name: "pipe-delimited list with spaces and blanks",
			raw:  " first match ||  second match  || || third ",
			sep:  "||",
			want: []string{"first match", "second match", "third"},
		},
		{
			name: "pipe delimiters only",
			raw:  " ||  || ",
			sep:  "||",
			want: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseDelimitedFlag(tc.raw, tc.sep)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("parseDelimitedFlag(%q, %q) = %#v, want nil", tc.raw, tc.sep, got)
				}
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("parseDelimitedFlag(%q, %q) = %#v, want %#v", tc.raw, tc.sep, got, tc.want)
			}
		})
	}
}

func TestDefaultBenchDeps(t *testing.T) {
	deps := defaultBenchDeps()
	if deps.buildOrFindServer == nil ||
		deps.runOfflineBenchmark == nil ||
		deps.formatOfflineMarkdown == nil ||
		deps.serveMCP == nil ||
		deps.runLiveSuite == nil ||
		deps.formatLiveABMarkdown == nil ||
		deps.runWorktreeAB == nil ||
		deps.formatWorktreeABMarkdown == nil {
		t.Fatalf("expected all defaultBenchDeps hooks to be non-nil: %+v", deps)
	}
}

func TestRunDispatch(t *testing.T) {
	tests := []struct {
		name         string
		args         []string
		wantCode     int
		wantStdout   string
		wantStderr   string
		wantNoStderr bool
	}{
		{
			name:         "missing subcommand",
			args:         nil,
			wantCode:     1,
			wantStdout:   "Subcommands:",
			wantNoStderr: true,
		},
		{
			name:         "help short flag",
			args:         []string{"-h"},
			wantCode:     0,
			wantStdout:   "code-mode-bench",
			wantNoStderr: true,
		},
		{
			name:         "help long flag",
			args:         []string{"--help"},
			wantCode:     0,
			wantStdout:   "code-mode-bench",
			wantNoStderr: true,
		},
		{
			name:         "help subcommand",
			args:         []string{"help"},
			wantCode:     0,
			wantStdout:   "code-mode-bench",
			wantNoStderr: true,
		},
		{
			name:       "unknown subcommand",
			args:       []string{"bogus"},
			wantCode:   1,
			wantStdout: "Subcommands:",
			wantStderr: `unknown subcommand "bogus"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			code := run(tc.args, strings.NewReader(""), &stdout, &stderr, benchDeps{})
			if code != tc.wantCode {
				t.Fatalf("run(%v) code = %d, want %d (stderr=%q)", tc.args, code, tc.wantCode, stderr.String())
			}
			if tc.wantStdout != "" && !strings.Contains(stdout.String(), tc.wantStdout) {
				t.Errorf("stdout = %q, want substring %q", stdout.String(), tc.wantStdout)
			}
			if tc.wantStderr != "" && !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Errorf("stderr = %q, want substring %q", stderr.String(), tc.wantStderr)
			}
			if tc.wantNoStderr && stderr.Len() != 0 {
				t.Errorf("expected empty stderr, got %q", stderr.String())
			}
		})
	}
}

func TestFindRepoRoot(t *testing.T) {
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("os.Getwd: %v", err)
	}
	t.Cleanup(func() {
		_ = os.Chdir(origWD)
	})

	t.Run("finds go.mod in ancestor directory", func(t *testing.T) {
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/test\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		nested := filepath.Join(root, "a", "b", "c")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chdir(nested); err != nil {
			t.Fatal(err)
		}
		wantRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			wantRoot = root
		}
		got := findRepoRoot()
		gotEval, err := filepath.EvalSymlinks(got)
		if err != nil {
			gotEval = got
		}
		if gotEval != wantRoot {
			t.Fatalf("findRepoRoot() = %q, want %q", gotEval, wantRoot)
		}
	})

	t.Run("falls back to working directory when no go.mod exists", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Chdir(dir); err != nil {
			t.Fatal(err)
		}
		wd, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		got := findRepoRoot()
		if got != wd {
			t.Fatalf("findRepoRoot() = %q, want %q", got, wd)
		}
	})
}

func TestRunOfflineCLI(t *testing.T) {
	tmp := t.TempDir()
	goodJSON := filepath.Join(tmp, "offline.json")
	badJSON := filepath.Join(tmp, "missing-dir", "offline.json")

	tests := []struct {
		name        string
		args        []string
		buildErr    error
		benchReport *bench.OfflineReport
		benchErr    error
		wantCode    int
		wantStdout  string
		wantStderr  string
		wantCleanup bool
		wantJSON    string
	}{
		{
			name:        "happy path passing with json report",
			args:        []string{"offline", "-server", "/fake/mcp", "-json", goodJSON},
			benchReport: &bench.OfflineReport{AccuracyPassed: 5, AccuracyTotal: 5},
			wantCode:    0,
			wantStdout:  "# Offline Report",
			wantStderr:  "Wrote JSON report to " + goodJSON,
			wantCleanup: true,
			wantJSON:    goodJSON,
		},
		{
			name:        "accuracy failure returns exit code 2",
			args:        []string{"offline"},
			benchReport: &bench.OfflineReport{AccuracyPassed: 4, AccuracyTotal: 5},
			wantCode:    2,
			wantStdout:  "# Offline Report",
			wantCleanup: true,
		},
		{
			name:       "flag parse error",
			args:       []string{"offline", "-unknown-flag"},
			wantCode:   2,
			wantStderr: "flag provided but not defined",
		},
		{
			name:       "help flag",
			args:       []string{"offline", "-h"},
			wantCode:   2,
			wantStderr: "Usage of offline:",
		},
		{
			name:       "build server error",
			args:       []string{"offline"},
			buildErr:   errors.New("build failed"),
			wantCode:   1,
			wantStderr: "error: build failed",
		},
		{
			name:        "benchmark runtime error",
			args:        []string{"offline"},
			benchErr:    errors.New("bench boom"),
			wantCode:    1,
			wantStderr:  "error: bench boom",
			wantCleanup: true,
		},
		{
			name:        "json report write error",
			args:        []string{"offline", "-json", badJSON},
			benchReport: &bench.OfflineReport{AccuracyPassed: 1, AccuracyTotal: 1},
			wantCode:    1,
			wantStdout:  "# Offline Report",
			wantStderr:  "failed writing json report:",
			wantCleanup: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cleanupCalled := false
			var gotServerFlag string
			var gotBin string
			deps := benchDeps{
				buildOrFindServer: func(repoRoot, serverBin string) (string, func(), error) {
					gotServerFlag = serverBin
					if tc.buildErr != nil {
						return "", nil, tc.buildErr
					}
					return "/resolved/code-mode-mcp", func() { cleanupCalled = true }, nil
				},
				runOfflineBenchmark: func(serverBin string) (*bench.OfflineReport, error) {
					gotBin = serverBin
					return tc.benchReport, tc.benchErr
				},
				formatOfflineMarkdown: func(r *bench.OfflineReport) string {
					return "# Offline Report\n"
				},
			}

			var stdout, stderr bytes.Buffer
			code := run(tc.args, strings.NewReader(""), &stdout, &stderr, deps)
			if code != tc.wantCode {
				t.Fatalf("code = %d, want %d (stdout=%q stderr=%q)", code, tc.wantCode, stdout.String(), stderr.String())
			}
			if tc.wantStdout != "" && !strings.Contains(stdout.String(), tc.wantStdout) {
				t.Errorf("stdout = %q, want substring %q", stdout.String(), tc.wantStdout)
			}
			if tc.wantStderr != "" && !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Errorf("stderr = %q, want substring %q", stderr.String(), tc.wantStderr)
			}
			if cleanupCalled != tc.wantCleanup {
				t.Errorf("cleanupCalled = %v, want %v", cleanupCalled, tc.wantCleanup)
			}
			if tc.wantCleanup && gotBin != "/resolved/code-mode-mcp" {
				t.Errorf("gotBin = %q, want /resolved/code-mode-mcp", gotBin)
			}
			if tc.name == "happy path passing with json report" && gotServerFlag != "/fake/mcp" {
				t.Errorf("gotServerFlag = %q, want /fake/mcp", gotServerFlag)
			}
			if tc.wantJSON != "" {
				raw, err := os.ReadFile(tc.wantJSON)
				if err != nil {
					t.Fatalf("expected JSON report at %s: %v", tc.wantJSON, err)
				}
				if !strings.Contains(string(raw), `"accuracyPassed": 5`) {
					t.Errorf("unexpected JSON content: %s", string(raw))
				}
			}
		})
	}
}

func TestRunMCPCLI(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		buildErr    error
		serveErr    error
		wantCode    int
		wantStderr  string
		wantResults string
		wantCleanup bool
	}{
		{
			name:        "happy path",
			args:        []string{"mcp", "-server", "/bin/mcp", "-results", "/tmp/res.json"},
			wantCode:    0,
			wantResults: "/tmp/res.json",
			wantCleanup: true,
		},
		{
			name:       "flag parse error",
			args:       []string{"mcp", "-nope"},
			wantCode:   2,
			wantStderr: "flag provided but not defined",
		},
		{
			name:       "help flag",
			args:       []string{"mcp", "-h"},
			wantCode:   2,
			wantStderr: "Usage of mcp:",
		},
		{
			name:       "build server error",
			args:       []string{"mcp"},
			buildErr:   errors.New("no server"),
			wantCode:   1,
			wantStderr: "error: no server",
		},
		{
			name:        "serve stdio error",
			args:        []string{"mcp"},
			serveErr:    errors.New("broken pipe"),
			wantCode:    1,
			wantStderr:  "mcp server error: broken pipe",
			wantResults: ".bench-results.json",
			wantCleanup: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cleanupCalled := false
			var gotResults, gotIn string
			deps := benchDeps{
				buildOrFindServer: func(repoRoot, serverBin string) (string, func(), error) {
					if tc.buildErr != nil {
						return "", nil, tc.buildErr
					}
					return "/resolved/mcp", func() { cleanupCalled = true }, nil
				},
				serveMCP: func(serverBin, resultsPath string, in io.Reader, out io.Writer) error {
					gotResults = resultsPath
					b, _ := io.ReadAll(in)
					gotIn = string(b)
					_, _ = io.WriteString(out, "mcp-ok")
					return tc.serveErr
				},
			}

			var stdout, stderr bytes.Buffer
			code := run(tc.args, strings.NewReader("rpc-req"), &stdout, &stderr, deps)
			if code != tc.wantCode {
				t.Fatalf("code = %d, want %d (stderr=%q)", code, tc.wantCode, stderr.String())
			}
			if tc.wantStderr != "" && !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Errorf("stderr = %q, want substring %q", stderr.String(), tc.wantStderr)
			}
			if cleanupCalled != tc.wantCleanup {
				t.Errorf("cleanupCalled = %v, want %v", cleanupCalled, tc.wantCleanup)
			}
			if tc.wantResults != "" {
				if gotResults != tc.wantResults {
					t.Errorf("resultsPath = %q, want %q", gotResults, tc.wantResults)
				}
				if gotIn != "rpc-req" || stdout.String() != "mcp-ok" {
					t.Errorf("io wiring mismatch: in=%q out=%q", gotIn, stdout.String())
				}
			}
		})
	}
}

func TestRunLiveCLI(t *testing.T) {
	tmp := t.TempDir()
	goodJSON := filepath.Join(tmp, "live.json")
	badJSON := filepath.Join(tmp, "missing-dir", "live.json")

	tests := []struct {
		name        string
		args        []string
		buildErr    error
		liveErr     error
		wantCode    int
		wantStdout  string
		wantStderr  string
		wantCleanup bool
		wantJSON    string
	}{
		{
			name: "happy path with custom flags and json",
			args: []string{
				"live",
				"-server", "/bin/mcp",
				"-provider", "mock",
				"-model", "mock-v2",
				"-arms", "native, codemode",
				"-tasks", "t1, t2",
				"-label", "exp1",
				"-max-turns", "7",
				"-json", goodJSON,
			},
			wantCode:    0,
			wantStdout:  "# Live Report",
			wantCleanup: true,
			wantJSON:    goodJSON,
		},
		{
			name:       "flag parse error",
			args:       []string{"live", "-max-turns", "not-an-int"},
			wantCode:   2,
			wantStderr: "invalid value",
		},
		{
			name:       "help flag",
			args:       []string{"live", "-h"},
			wantCode:   2,
			wantStderr: "Usage of live:",
		},
		{
			name:       "build server error",
			args:       []string{"live"},
			buildErr:   errors.New("build fail"),
			wantCode:   1,
			wantStderr: "error: build fail",
		},
		{
			name:        "live suite runtime error",
			args:        []string{"live"},
			liveErr:     errors.New("suite fail"),
			wantCode:    1,
			wantStderr:  "live benchmark error: suite fail",
			wantCleanup: true,
		},
		{
			name:        "json report write error",
			args:        []string{"live", "-json", badJSON},
			wantCode:    1,
			wantStdout:  "# Live Report",
			wantStderr:  "failed writing json report:",
			wantCleanup: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cleanupCalled := false
			var gotCfg bench.LiveConfig
			deps := benchDeps{
				buildOrFindServer: func(repoRoot, serverBin string) (string, func(), error) {
					if tc.buildErr != nil {
						return "", nil, tc.buildErr
					}
					return "/resolved/mcp", func() { cleanupCalled = true }, nil
				},
				runLiveSuite: func(ctx context.Context, cfg bench.LiveConfig) ([]bench.LiveRunRecord, error) {
					gotCfg = cfg
					if tc.liveErr != nil {
						return nil, tc.liveErr
					}
					return []bench.LiveRunRecord{{TaskID: "t1", Arm: "native"}}, nil
				},
				formatLiveABMarkdown: func(records []bench.LiveRunRecord) string {
					return "# Live Report\n"
				},
			}

			var stdout, stderr bytes.Buffer
			code := run(tc.args, strings.NewReader(""), &stdout, &stderr, deps)
			if code != tc.wantCode {
				t.Fatalf("code = %d, want %d (stderr=%q)", code, tc.wantCode, stderr.String())
			}
			if tc.wantStdout != "" && !strings.Contains(stdout.String(), tc.wantStdout) {
				t.Errorf("stdout = %q, want substring %q", stdout.String(), tc.wantStdout)
			}
			if tc.wantStderr != "" && !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Errorf("stderr = %q, want substring %q", stderr.String(), tc.wantStderr)
			}
			if cleanupCalled != tc.wantCleanup {
				t.Errorf("cleanupCalled = %v, want %v", cleanupCalled, tc.wantCleanup)
			}
			if tc.name == "happy path with custom flags and json" {
				if gotCfg.ServerBin != "/resolved/mcp" ||
					gotCfg.Provider != "mock" ||
					gotCfg.Model != "mock-v2" ||
					gotCfg.Label != "exp1" ||
					gotCfg.MaxTurns != 7 ||
					!reflect.DeepEqual(gotCfg.Arms, []string{"native", "codemode"}) ||
					!reflect.DeepEqual(gotCfg.TaskIDs, []string{"t1", "t2"}) {
					t.Errorf("unexpected LiveConfig: %+v", gotCfg)
				}
			}
			if tc.wantJSON != "" {
				raw, err := os.ReadFile(tc.wantJSON)
				if err != nil {
					t.Fatalf("expected JSON report at %s: %v", tc.wantJSON, err)
				}
				if !strings.Contains(string(raw), `"taskId": "t1"`) {
					t.Errorf("unexpected JSON content: %s", string(raw))
				}
			}
		})
	}
}

func TestRunWorktreeCLI(t *testing.T) {
	tmp := t.TempDir()
	promptFile := filepath.Join(tmp, "prompt.txt")
	if err := os.WriteFile(promptFile, []byte("  fix the bug from file  \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	missingPromptFile := filepath.Join(tmp, "missing.txt")
	goodJSON := filepath.Join(tmp, "worktree.json")
	badJSON := filepath.Join(tmp, "missing-dir", "worktree.json")

	tests := []struct {
		name       string
		args       []string
		runErr     error
		wantCode   int
		wantStdout string
		wantStderr string
		wantPrompt string
		wantJSON   string
	}{
		{
			name: "happy path with inline prompt and json",
			args: []string{
				"worktree",
				"-repo", "/repo",
				"-ref", "main",
				"-model", "m1",
				"-effort", "high",
				"-arms", "native,codemode",
				"-task-id", "wt-1",
				"-task-title", "Title",
				"-prompt", "  inline prompt  ",
				"-verify", "go test ./...",
				"-expect", "alpha || beta",
				"-label", "run1",
				"-agy", "/bin/agy",
				"-timeout", "2m",
				"-save-patches", "/patches",
				"-json", goodJSON,
			},
			wantCode:   0,
			wantStdout: "# Worktree Report",
			wantStderr: "Wrote JSON report to " + goodJSON,
			wantPrompt: "inline prompt",
			wantJSON:   goodJSON,
		},
		{
			name: "happy path with prompt file",
			args: []string{
				"worktree",
				"-repo", "/repo",
				"-prompt-file", promptFile,
			},
			wantCode:   0,
			wantStdout: "# Worktree Report",
			wantPrompt: "fix the bug from file",
		},
		{
			name:       "missing repo flag",
			args:       []string{"worktree", "-prompt", "hello"},
			wantCode:   1,
			wantStderr: "error: -repo is required",
		},
		{
			name:       "missing prompt and prompt-file",
			args:       []string{"worktree", "-repo", "/repo"},
			wantCode:   1,
			wantStderr: "error: -prompt or -prompt-file is required",
		},
		{
			name:       "unreadable prompt-file",
			args:       []string{"worktree", "-repo", "/repo", "-prompt-file", missingPromptFile},
			wantCode:   1,
			wantStderr: "error reading -prompt-file:",
		},
		{
			name:       "flag parse error",
			args:       []string{"worktree", "-timeout", "not-a-duration"},
			wantCode:   2,
			wantStderr: "invalid value",
		},
		{
			name:       "help flag",
			args:       []string{"worktree", "-h"},
			wantCode:   2,
			wantStderr: "Usage of worktree:",
		},
		{
			name:       "worktree runtime error",
			args:       []string{"worktree", "-repo", "/repo", "-prompt", "do work"},
			runErr:     errors.New("worktree failed"),
			wantCode:   1,
			wantStderr: "worktree benchmark error: worktree failed",
		},
		{
			name:       "json report write error",
			args:       []string{"worktree", "-repo", "/repo", "-prompt", "do work", "-json", badJSON},
			wantCode:   1,
			wantStdout: "# Worktree Report",
			wantStderr: "failed writing json report:",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotCfg bench.WorktreeBenchConfig
			deps := benchDeps{
				runWorktreeAB: func(ctx context.Context, cfg bench.WorktreeBenchConfig) ([]bench.WorktreeRunResult, error) {
					gotCfg = cfg
					if cfg.Progress != nil {
						_, _ = io.WriteString(cfg.Progress, "progress-tick\n")
					}
					if tc.runErr != nil {
						return nil, tc.runErr
					}
					return []bench.WorktreeRunResult{{Arm: "native", TaskID: cfg.TaskID}}, nil
				},
				formatWorktreeABMarkdown: func(results []bench.WorktreeRunResult) string {
					return "# Worktree Report\n"
				},
			}

			var stdout, stderr bytes.Buffer
			code := run(tc.args, strings.NewReader(""), &stdout, &stderr, deps)
			if code != tc.wantCode {
				t.Fatalf("code = %d, want %d (stderr=%q)", code, tc.wantCode, stderr.String())
			}
			if tc.wantStdout != "" && !strings.Contains(stdout.String(), tc.wantStdout) {
				t.Errorf("stdout = %q, want substring %q", stdout.String(), tc.wantStdout)
			}
			if tc.wantStderr != "" && !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Errorf("stderr = %q, want substring %q", stderr.String(), tc.wantStderr)
			}
			if tc.wantPrompt != "" && gotCfg.Prompt != tc.wantPrompt {
				t.Errorf("cfg.Prompt = %q, want %q", gotCfg.Prompt, tc.wantPrompt)
			}
			if tc.name == "happy path with inline prompt and json" {
				if gotCfg.RepoPath != "/repo" ||
					gotCfg.GitRef != "main" ||
					gotCfg.Model != "m1" ||
					gotCfg.Effort != "high" ||
					gotCfg.TaskID != "wt-1" ||
					gotCfg.TaskTitle != "Title" ||
					gotCfg.VerifyCmd != "go test ./..." ||
					gotCfg.Label != "run1" ||
					gotCfg.AgyBin != "/bin/agy" ||
					gotCfg.Timeout != 2*time.Minute ||
					gotCfg.PatchDir != "/patches" ||
					!reflect.DeepEqual(gotCfg.Arms, []string{"native", "codemode"}) ||
					!reflect.DeepEqual(gotCfg.ExpectSubstrings, []string{"alpha", "beta"}) ||
					!strings.Contains(stderr.String(), "progress-tick") {
					t.Errorf("unexpected WorktreeBenchConfig: %+v (stderr=%q)", gotCfg, stderr.String())
				}
			}
			if tc.wantJSON != "" {
				raw, err := os.ReadFile(tc.wantJSON)
				if err != nil {
					t.Fatalf("expected JSON report at %s: %v", tc.wantJSON, err)
				}
				if !strings.Contains(string(raw), `"taskId": "wt-1"`) {
					t.Errorf("unexpected JSON content: %s", string(raw))
				}
			}
		})
	}
}

func TestRunWorktreeCLISuiteAndVerifyTimeout(t *testing.T) {
	tmp := t.TempDir()
	suiteFile := filepath.Join(tmp, "suite.json")
	if err := os.WriteFile(suiteFile, []byte(`{"repoPath":"/suite-repo","tasks":[{"id":"t1","prompt":"do it"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	jsonOut := filepath.Join(tmp, "suite-out.json")

	t.Run("suite flag forwards overrides and writes json", func(t *testing.T) {
		var gotBaseDir string
		var gotOpts bench.WorktreeSuiteOptions
		var gotCfg bench.WorktreeSuiteConfig
		deps := benchDeps{
			loadWorktreeSuite: func(path string) (bench.WorktreeSuiteConfig, error) {
				if path != suiteFile {
					t.Errorf("suite path = %q, want %q", path, suiteFile)
				}
				return bench.WorktreeSuiteConfig{
					RepoPath: "/suite-repo",
					Model:    "suite-model",
					Repeats:  2,
					Tasks:    []bench.WorktreeSuiteTask{{ID: "t1", Prompt: "do it"}},
				}, nil
			},
			runWorktreeSuite: func(ctx context.Context, cfg bench.WorktreeSuiteConfig, baseDir string, opts bench.WorktreeSuiteOptions) (*bench.WorktreeSuiteReport, error) {
				gotCfg = cfg
				gotBaseDir = baseDir
				gotOpts = opts
				return &bench.WorktreeSuiteReport{
					Label:     opts.Label,
					TaskCount: len(cfg.Tasks),
					Repeats:   opts.Repeats,
				}, nil
			},
			formatWorktreeSuiteMarkdown: func(r *bench.WorktreeSuiteReport) string {
				return "# Suite Report\n"
			},
		}

		var stdout, stderr bytes.Buffer
		code := run([]string{
			"worktree",
			"-suite", suiteFile,
			"-effort", "high",
			"-repeats", "3",
			"-timeout", "15m",
			"-verify-timeout", "6m",
			"-label", "mega",
			"-json", jsonOut,
		}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != 0 {
			t.Fatalf("code = %d, stderr=%q", code, stderr.String())
		}
		if gotBaseDir != tmp || gotCfg.RepoPath != "/suite-repo" {
			t.Fatalf("unexpected suite load: baseDir=%q cfg=%+v", gotBaseDir, gotCfg)
		}
		if gotOpts.RepoPath != "" || gotOpts.Model != "" || gotOpts.Effort != "high" || gotOpts.Repeats != 3 || gotOpts.Timeout != 15*time.Minute || gotOpts.VerifyTimeout != 6*time.Minute || gotOpts.Label != "mega" {
			t.Fatalf("unexpected suite overrides: %+v", gotOpts)
		}
		if !strings.Contains(stdout.String(), "# Suite Report") {
			t.Fatalf("unexpected stdout: %q", stdout.String())
		}
		raw, err := os.ReadFile(jsonOut)
		if err != nil {
			t.Fatalf("expected JSON report at %s: %v", jsonOut, err)
		}
		if !strings.Contains(string(raw), `"label": "mega"`) {
			t.Fatalf("unexpected JSON content: %s", string(raw))
		}
	})

	t.Run("single task with repeats uses suite runner", func(t *testing.T) {
		var gotCfg bench.WorktreeSuiteConfig
		var gotOpts bench.WorktreeSuiteOptions
		deps := benchDeps{
			runWorktreeSuite: func(ctx context.Context, cfg bench.WorktreeSuiteConfig, baseDir string, opts bench.WorktreeSuiteOptions) (*bench.WorktreeSuiteReport, error) {
				gotCfg = cfg
				gotOpts = opts
				return &bench.WorktreeSuiteReport{TaskCount: 1, Repeats: opts.Repeats}, nil
			},
			formatWorktreeSuiteMarkdown: func(r *bench.WorktreeSuiteReport) string {
				return "# Repeat Suite Report\n"
			},
		}
		var stdout, stderr bytes.Buffer
		code := run([]string{
			"worktree",
			"-repo", "/repo",
			"-task-id", "t-rep",
			"-prompt", "refactor",
			"-repeats", "2",
			"-verify-timeout", "4m",
		}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != 0 {
			t.Fatalf("code = %d, stderr=%q", code, stderr.String())
		}
		if len(gotCfg.Tasks) != 1 || gotCfg.Tasks[0].ID != "t-rep" || gotOpts.Repeats != 2 || gotOpts.VerifyTimeout != 4*time.Minute {
			t.Fatalf("unexpected synthetic suite: cfg=%+v opts=%+v", gotCfg, gotOpts)
		}
		if !strings.Contains(stdout.String(), "# Repeat Suite Report") {
			t.Fatalf("unexpected stdout: %q", stdout.String())
		}
	})

	t.Run("suite load error and invalid repeats", func(t *testing.T) {
		deps := benchDeps{
			loadWorktreeSuite: func(path string) (bench.WorktreeSuiteConfig, error) {
				return bench.WorktreeSuiteConfig{}, errors.New("bad json")
			},
		}
		var stdout, stderr bytes.Buffer
		if code := run([]string{"worktree", "-suite", suiteFile}, strings.NewReader(""), &stdout, &stderr, deps); code != 1 || !strings.Contains(stderr.String(), "bad json") {
			t.Fatalf("expected load error, code=%d stderr=%q", code, stderr.String())
		}
		stdout.Reset()
		stderr.Reset()
		if code := run([]string{"worktree", "-repo", "/repo", "-prompt", "hi", "-repeats", "0"}, strings.NewReader(""), &stdout, &stderr, deps); code != 1 || !strings.Contains(stderr.String(), "-repeats must be >= 1") {
			t.Fatalf("expected repeats error, code=%d stderr=%q", code, stderr.String())
		}
	})

	t.Run("single task passes verify-timeout", func(t *testing.T) {
		var gotCfg bench.WorktreeBenchConfig
		deps := benchDeps{
			runWorktreeAB: func(ctx context.Context, cfg bench.WorktreeBenchConfig) ([]bench.WorktreeRunResult, error) {
				gotCfg = cfg
				return []bench.WorktreeRunResult{{Arm: "native", TaskID: cfg.TaskID}}, nil
			},
			formatWorktreeABMarkdown: func(results []bench.WorktreeRunResult) string {
				return "# Worktree Report\n"
			},
		}
		var stdout, stderr bytes.Buffer
		code := run([]string{"worktree", "-repo", "/repo", "-prompt", "hi", "-verify-timeout", "8m"}, strings.NewReader(""), &stdout, &stderr, deps)
		if code != 0 || gotCfg.VerifyTimeout != 8*time.Minute {
			t.Fatalf("code=%d verifyTimeout=%v stderr=%q", code, gotCfg.VerifyTimeout, stderr.String())
		}
	})
}
