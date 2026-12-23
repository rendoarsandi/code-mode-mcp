package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
)

var (
	serverDefaultCwdMu   sync.RWMutex
	serverDefaultCwd     string
	serverReadDefaultCwd string
	serverConfiguredRoot string
	serverDefaultSession string
)

func getServerDefaultSession() string {
	serverDefaultCwdMu.RLock()
	defer serverDefaultCwdMu.RUnlock()
	return serverDefaultSession
}

func setServerDefaultSession(id string) {
	serverDefaultCwdMu.Lock()
	serverDefaultSession = strings.TrimSpace(id)
	serverDefaultCwdMu.Unlock()
}

func resolveEffectiveSessionID(raw string) string {
	if s := strings.TrimSpace(raw); s != "" {
		return s
	}
	return getServerDefaultSession()
}

func getServerDefaultCwd() string {
	serverDefaultCwdMu.RLock()
	defer serverDefaultCwdMu.RUnlock()
	return serverDefaultCwd
}

func setServerDefaultCwd(dir string) {
	serverDefaultCwdMu.Lock()
	serverDefaultCwd = dir
	if dir == "" {
		serverReadDefaultCwd = ""
	}
	serverDefaultCwdMu.Unlock()
}

func getServerReadDefaultCwd() string {
	serverDefaultCwdMu.RLock()
	defer serverDefaultCwdMu.RUnlock()
	if serverReadDefaultCwd != "" {
		return serverReadDefaultCwd
	}
	return serverDefaultCwd
}

func setServerReadDefaultCwd(dir string) {
	serverDefaultCwdMu.Lock()
	serverReadDefaultCwd = dir
	serverDefaultCwdMu.Unlock()
}

func getConfiguredRoot() string {
	serverDefaultCwdMu.RLock()
	defer serverDefaultCwdMu.RUnlock()
	return serverConfiguredRoot
}

func setConfiguredRoot(dir string) {
	serverDefaultCwdMu.Lock()
	serverConfiguredRoot = dir
	serverDefaultCwdMu.Unlock()
}

func resolveStdioWorkers(flagVal int, flagSet bool, envVal string) (int, error) {
	if flagSet {
		if flagVal < 1 {
			return 0, fmt.Errorf("invalid -workers: must be >= 1, got %d", flagVal)
		}
		return flagVal, nil
	}
	envTrim := strings.TrimSpace(envVal)
	if envTrim != "" {
		n, err := strconv.Atoi(envTrim)
		if err != nil || n < 1 {
			return 0, fmt.Errorf("invalid CODE_MODE_WORKERS: must be an integer >= 1, got %q", envTrim)
		}
		return n, nil
	}
	return defaultStdioWorkers, nil
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Getenv, serveStdioWithWorkers))
}

func run(
	args []string,
	stdin io.Reader,
	stdout io.Writer,
	stderr io.Writer,
	getenv func(string) string,
	serve func(io.Reader, io.Writer, int) error,
) int {
	fs := flag.NewFlagSet("code-mode-mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cwdFlag := fs.String("cwd", "", "workspace root directory (enforces containment when set)")
	workersFlag := fs.Int("workers", defaultStdioWorkers, "maximum concurrent stdio tool workers (env CODE_MODE_WORKERS)")
	defaultSessionFlag := fs.String("default-session", "", "default persistent sessionId when omitted (env CODE_MODE_DEFAULT_SESSION)")
	auditLogFlag := fs.String("audit-log", "", "optional JSONL audit log file path (env CODE_MODE_AUDIT_LOG)")
	allowFetchFlag := fs.Bool("allow-fetch", false, "enable opt-in SSRF-hardened net.fetch (env CODE_MODE_ALLOW_FETCH=1)")
	fetchHostsFlag := fs.String("fetch-allow-hosts", "", "comma-separated allowlist for net.fetch (env CODE_MODE_FETCH_ALLOW_HOSTS)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 1
	}

	workersFlagSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "workers" {
			workersFlagSet = true
		}
	})
	workers, err := resolveStdioWorkers(*workersFlag, workersFlagSet, getenv("CODE_MODE_WORKERS"))
	if err != nil {
		fmt.Fprintf(stderr, "code-mode-mcp %v\n", err)
		return 1
	}

	configuredCwd := strings.TrimSpace(*cwdFlag)
	cwdSource := "-cwd"
	if configuredCwd == "" {
		configuredCwd = strings.TrimSpace(getenv("CODE_MODE_CWD"))
		cwdSource = "CODE_MODE_CWD"
	}
	if configuredCwd != "" {
		resolved, err := resolveCanonicalDir(configuredCwd)
		if err != nil {
			fmt.Fprintf(stderr, "code-mode-mcp invalid %s: %v\n", cwdSource, err)
			return 1
		}
		setConfiguredRoot(resolved)
		setServerDefaultCwd(resolved)
	}
	defaultSession := strings.TrimSpace(*defaultSessionFlag)
	if defaultSession == "" {
		defaultSession = strings.TrimSpace(getenv("CODE_MODE_DEFAULT_SESSION"))
	}
	if defaultSession != "" {
		setServerDefaultSession(defaultSession)
	}

	auditPath := strings.TrimSpace(*auditLogFlag)
	if auditPath == "" {
		auditPath = strings.TrimSpace(getenv("CODE_MODE_AUDIT_LOG"))
	}
	if auditPath != "" {
		l, err := openAuditLogger(auditPath)
		if err != nil {
			fmt.Fprintf(stderr, "code-mode-mcp %v\n", err)
			return 1
		}
		setGlobalAuditLogger(l)
		defer closeGlobalAuditLogger()
	}

	allowFetch := *allowFetchFlag
	if !allowFetch {
		envFetch := strings.ToLower(strings.TrimSpace(getenv("CODE_MODE_ALLOW_FETCH")))
		allowFetch = envFetch == "1" || envFetch == "true" || envFetch == "yes"
	}
	if allowFetch {
		rawHosts := strings.TrimSpace(*fetchHostsFlag)
		if rawHosts == "" {
			rawHosts = strings.TrimSpace(getenv("CODE_MODE_FETCH_ALLOW_HOSTS"))
		}
		setGlobalNetPolicy(&netPolicy{
			Enabled:    true,
			AllowHosts: parseFetchAllowHosts(rawHosts),
		})
		defer closeGlobalNetPolicy()
	}

	defer globalSessionPool.closeAll()
	if err := serve(stdin, stdout, workers); err != nil {
		fmt.Fprintf(stderr, "code-mode-mcp fatal: %v\n", err)
		return 1
	}
	return 0
}
