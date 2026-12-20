package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxAuditCodeBytes   = 16 * 1024
	maxAuditErrorBytes  = 2048
	maxAuditShellCmds   = 64
	maxAuditShellCmdLen = 512
	maxAuditNetEvents   = 64
	maxAuditNetURLLen   = 512
)

type auditNetEvent struct {
	Method     string `json:"method"`
	URL        string `json:"url"`
	Status     int    `json:"status,omitempty"`
	Bytes      int    `json:"bytes,omitempty"`
	DurationMs int64  `json:"durationMs"`
	Error      string `json:"error,omitempty"`
}

type auditEntry struct {
	TS            string          `json:"ts"`
	Tool          string          `json:"tool"`
	Cwd           string          `json:"cwd,omitempty"`
	SessionID     string          `json:"sessionId,omitempty"`
	OutputID      string          `json:"outputId,omitempty"`
	OutputOffset  int             `json:"outputOffset,omitempty"`
	CodeHash      string          `json:"codeHash,omitempty"`
	CodeBytes     int             `json:"codeBytes"`
	Code          string          `json:"code,omitempty"`
	CodeTruncated bool            `json:"codeTruncated,omitempty"`
	DryRun        bool            `json:"dryRun,omitempty"`
	Atomic        bool            `json:"atomic"`
	AllowShell    bool            `json:"allowShell"`
	DiffMode      string          `json:"diffMode,omitempty"`
	EditedFiles   []string        `json:"editedFiles,omitempty"`
	ShellCommands []string        `json:"shellCommands,omitempty"`
	NetRequests   []auditNetEvent `json:"netRequests,omitempty"`
	DurationMs    int64           `json:"durationMs"`
	StdoutBytes   int             `json:"stdoutBytes"`
	Truncated     bool            `json:"truncated,omitempty"`
	RolledBack    bool            `json:"rolledBack,omitempty"`
	Error         string          `json:"error,omitempty"`
}

type auditLogger struct {
	mu   sync.Mutex
	file *os.File
}

var globalAuditLogger atomic.Pointer[auditLogger]

func openAuditLogger(path string) (*auditLogger, error) {
	clean := strings.TrimSpace(path)
	if clean == "" {
		return nil, nil
	}
	if dir := filepath.Dir(clean); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("create audit log dir %q: %w", dir, err)
		}
	}
	f, err := os.OpenFile(clean, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open audit log %q: %w", clean, err)
	}
	return &auditLogger{file: f}, nil
}

func setGlobalAuditLogger(l *auditLogger) *auditLogger {
	return globalAuditLogger.Swap(l)
}

func getGlobalAuditLogger() *auditLogger {
	return globalAuditLogger.Load()
}

func closeGlobalAuditLogger() {
	if prev := globalAuditLogger.Swap(nil); prev != nil {
		_ = prev.Close()
	}
}

func (l *auditLogger) Close() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

func (l *auditLogger) Write(entry auditEntry) error {
	if l == nil {
		return nil
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	_, err = l.file.Write(data)
	return err
}

func truncateAuditUTF8(s string, maxBytes int) (string, bool) {
	if len(s) <= maxBytes {
		return s, false
	}
	return trimUTF8Prefix(s, maxBytes), true
}

func (s *sandbox) recordAuditShellCmd(cmdStr string) {
	if getGlobalAuditLogger() == nil {
		return
	}
	cmd, _ := truncateAuditUTF8(cmdStr, maxAuditShellCmdLen)
	s.auditMu.Lock()
	if len(s.shellCommands) < maxAuditShellCmds {
		s.shellCommands = append(s.shellCommands, cmd)
	}
	s.auditMu.Unlock()
}

func sanitizeAuditURL(raw string) string {
	if raw == "" {
		return ""
	}
	if u, err := url.Parse(raw); err == nil {
		u.User = nil
		u.RawQuery = ""
		u.ForceQuery = false
		u.Fragment = ""
		u.RawFragment = ""
		return u.String()
	}
	if idx := strings.IndexAny(raw, "?#"); idx >= 0 {
		raw = raw[:idx]
	}
	if schemeEnd := strings.Index(raw, "://"); schemeEnd >= 0 {
		rest := raw[schemeEnd+3:]
		authority := rest
		if slashIdx := strings.IndexByte(rest, '/'); slashIdx >= 0 {
			authority = rest[:slashIdx]
		}
		if atIdx := strings.LastIndexByte(authority, '@'); atIdx >= 0 {
			raw = raw[:schemeEnd+3] + rest[atIdx+1:]
		}
	}
	return raw
}

func (s *sandbox) recordAuditNetEvent(ev auditNetEvent) {
	if getGlobalAuditLogger() == nil {
		return
	}
	ev.URL = sanitizeAuditURL(ev.URL)
	ev.URL, _ = truncateAuditUTF8(ev.URL, maxAuditNetURLLen)
	ev.Error, _ = truncateAuditUTF8(ev.Error, 512)
	s.auditMu.Lock()
	if len(s.netRequests) < maxAuditNetEvents {
		s.netRequests = append(s.netRequests, ev)
	}
	s.auditMu.Unlock()
}

func (s *sandbox) snapshotAuditEvents() ([]string, []auditNetEvent) {
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	return slices.Clone(s.shellCommands), slices.Clone(s.netRequests)
}

func writeAuditRecord(req ExecRequest, cfg execConfig, sb *sandbox, res ExecResult) {
	l := getGlobalAuditLogger()
	if l == nil {
		return
	}
	tool := "code_exec"
	if req.ReadOnly {
		tool = "code_read"
	}
	sum := sha256.Sum256([]byte(req.Code))
	codeText, codeTrunc := truncateAuditUTF8(req.Code, maxAuditCodeBytes)
	errText, _ := truncateAuditUTF8(res.Error, maxAuditErrorBytes)
	cwd := res.resolvedCwd
	if cwd == "" {
		cwd = req.Cwd
	}
	outputID := strings.TrimSpace(req.OutputId)
	outputOffset := 0
	if outputID != "" {
		outputOffset = req.OutputOffset
	}
	entry := auditEntry{
		TS:            time.Now().UTC().Format(time.RFC3339Nano),
		Tool:          tool,
		Cwd:           cwd,
		SessionID:     res.SessionId,
		OutputID:      outputID,
		OutputOffset:  outputOffset,
		CodeHash:      hex.EncodeToString(sum[:8]),
		CodeBytes:     len(req.Code),
		Code:          codeText,
		CodeTruncated: codeTrunc,
		DryRun:        res.DryRun,
		Atomic:        cfg.atomic,
		AllowShell:    cfg.allowShell,
		DiffMode:      req.DiffMode,
		EditedFiles:   res.EditedFiles,
		DurationMs:    res.DurationMs,
		StdoutBytes:   res.TotalBytes,
		Truncated:     res.Truncated,
		RolledBack:    res.RolledBack,
		Error:         errText,
	}
	if sb != nil {
		entry.ShellCommands, entry.NetRequests = sb.snapshotAuditEvents()
	}
	_ = l.Write(entry)
}
