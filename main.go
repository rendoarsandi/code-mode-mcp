package main

import (
	"flag"
	"fmt"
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
	cwdFlag := flag.String("cwd", "", "workspace root directory (enforces containment when set)")
	workersFlag := flag.Int("workers", defaultStdioWorkers, "maximum concurrent stdio tool workers (env CODE_MODE_WORKERS)")
	defaultSessionFlag := flag.String("default-session", "", "default persistent sessionId when omitted (env CODE_MODE_DEFAULT_SESSION)")
	auditLogFlag := flag.String("audit-log", "", "optional JSONL audit log file path (env CODE_MODE_AUDIT_LOG)")
	allowFetchFlag := flag.Bool("allow-fetch", false, "enable opt-in SSRF-hardened net.fetch (env CODE_MODE_ALLOW_FETCH=1)")
	fetchHostsFlag := flag.String("fetch-allow-hosts", "", "comma-separated allowlist for net.fetch (env CODE_MODE_FETCH_ALLOW_HOSTS)")
	flag.Parse()

	workersFlagSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "workers" {
			workersFlagSet = true
		}
	})
	workers, err := resolveStdioWorkers(*workersFlag, workersFlagSet, os.Getenv("CODE_MODE_WORKERS"))
	if err != nil {
		fmt.Fprintf(os.Stderr, "code-mode-mcp %v\n", err)
		os.Exit(1)
	}

	configuredCwd := strings.TrimSpace(*cwdFlag)
	cwdSource := "-cwd"
	if configuredCwd == "" {
		configuredCwd = strings.TrimSpace(os.Getenv("CODE_MODE_CWD"))
		cwdSource = "CODE_MODE_CWD"
	}
	if configuredCwd != "" {
		resolved, err := resolveCanonicalDir(configuredCwd)
		if err != nil {
			fmt.Fprintf(os.Stderr, "code-mode-mcp invalid %s: %v\n", cwdSource, err)
			os.Exit(1)
		}
		setConfiguredRoot(resolved)
		setServerDefaultCwd(resolved)
	}
	defaultSession := strings.TrimSpace(*defaultSessionFlag)
	if defaultSession == "" {
		defaultSession = strings.TrimSpace(os.Getenv("CODE_MODE_DEFAULT_SESSION"))
	}
	if defaultSession != "" {
		setServerDefaultSession(defaultSession)
	}

	auditPath := strings.TrimSpace(*auditLogFlag)
	if auditPath == "" {
		auditPath = strings.TrimSpace(os.Getenv("CODE_MODE_AUDIT_LOG"))
	}
	if auditPath != "" {
		l, err := openAuditLogger(auditPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "code-mode-mcp %v\n", err)
			os.Exit(1)
		}
		setGlobalAuditLogger(l)
		defer closeGlobalAuditLogger()
	}

	allowFetch := *allowFetchFlag
	if !allowFetch {
		envFetch := strings.ToLower(strings.TrimSpace(os.Getenv("CODE_MODE_ALLOW_FETCH")))
		allowFetch = envFetch == "1" || envFetch == "true" || envFetch == "yes"
	}
	if allowFetch {
		rawHosts := strings.TrimSpace(*fetchHostsFlag)
		if rawHosts == "" {
			rawHosts = strings.TrimSpace(os.Getenv("CODE_MODE_FETCH_ALLOW_HOSTS"))
		}
		setGlobalNetPolicy(&netPolicy{
			Enabled:    true,
			AllowHosts: parseFetchAllowHosts(rawHosts),
		})
		defer closeGlobalNetPolicy()
	}

	defer globalSessionPool.closeAll()
	if err := serveStdioWithWorkers(os.Stdin, os.Stdout, workers); err != nil {
		fmt.Fprintf(os.Stderr, "code-mode-mcp fatal: %v\n", err)
		os.Exit(1)
	}
}
