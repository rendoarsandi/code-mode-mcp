package main

import (
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	maxSyntaxCheckWarnings   = 10
	maxSyntaxCheckFiles      = 20
	maxSyntaxCheckFileBytes  = 1024 * 1024     // 1 MiB per file
	maxSyntaxCheckTotalBytes = 2 * 1024 * 1024 // 2 MiB per turn
)

// syntaxCheckCandidateHook is an optional test hook invoked when a worker starts
// checking a candidate in checkEditedFilesSyntaxParallel. Nil in production.
var syntaxCheckCandidateHook atomic.Pointer[func(rel string)]

func isSyntaxCheckEligible(rel string, data []byte) bool {
	if len(data) == 0 || len(data) > maxSyntaxCheckFileBytes {
		return false
	}
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".go", ".json":
		return true
	default:
		return false
	}
}

func checkEditedFileSyntaxCandidate(c syntaxCandidate) string {
	if len(c.data) == 0 || len(c.data) > maxSyntaxCheckFileBytes {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(c.rel))
	switch ext {
	case ".go":
		return parseAndFormatGoSyntaxError(c.rel, c.data)
	case ".json":
		if json.Valid(c.data) {
			return ""
		}
		var sink any
		if err := json.Unmarshal(c.data, &sink); err != nil {
			msg := strings.TrimSpace(err.Error())
			if len(msg) > 160 {
				msg = trimUTF8Prefix(msg, 157) + "..."
			}
			return fmt.Sprintf("%s: invalid JSON: %s", c.rel, msg)
		}
		return fmt.Sprintf("%s: invalid JSON", c.rel)
	default:
		return ""
	}
}

func formatGoSyntaxError(err error) string {
	msg := strings.TrimSpace(err.Error())
	if nl := strings.IndexByte(msg, '\n'); nl >= 0 {
		msg = msg[:nl]
	}
	if len(msg) > 180 {
		msg = trimUTF8Prefix(msg, 177) + "..."
	}
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "string literal not terminated") || strings.Contains(lower, "newline in string") || strings.Contains(lower, "illegal character") {
		msg += " (hint: pass raw Go/backtick text via files: [{path,content}] or vars + fs.write — JS template literals unescape \\n and String.raw breaks on backticks)"
	}
	return msg
}

func parseAndFormatGoSyntaxError(rel string, src []byte) string {
	fset := token.NewFileSet()
	_, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
	if err == nil {
		return ""
	}
	return formatGoSyntaxError(err)
}

type syntaxCandidate struct {
	rel         string
	orig        []byte
	origExisted bool
	data        []byte
}

func checkEditedFilesSyntaxParallel(candidates []syntaxCandidate) []string {
	if len(candidates) == 0 {
		return nil
	}
	workers := min(runtime.GOMAXPROCS(0), len(candidates), 8)
	if len(candidates) == 1 || workers <= 1 {
		var warnings []string
		for _, c := range candidates {
			if hook := syntaxCheckCandidateHook.Load(); hook != nil {
				(*hook)(c.rel)
			}
			if warn := checkEditedFileSyntaxCandidate(c); warn != "" {
				warnings = append(warnings, warn)
				if len(warnings) >= maxSyntaxCheckWarnings {
					break
				}
			}
		}
		return warnings
	}

	results := make([]string, len(candidates))
	var nextIdx atomic.Int64
	var warnCount atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				if warnCount.Load() >= maxSyntaxCheckWarnings {
					return
				}
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(candidates) {
					return
				}
				c := candidates[idx]
				if hook := syntaxCheckCandidateHook.Load(); hook != nil {
					(*hook)(c.rel)
				}
				if warn := checkEditedFileSyntaxCandidate(c); warn != "" {
					results[idx] = warn
					warnCount.Add(1)
				}
			}
		}()
	}
	wg.Wait()

	var warnings []string
	for _, warn := range results {
		if warn == "" {
			continue
		}
		warnings = append(warnings, warn)
		if len(warnings) >= maxSyntaxCheckWarnings {
			break
		}
	}
	return warnings
}
