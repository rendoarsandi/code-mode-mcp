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

func checkEditedFileSyntax(rel string, data []byte) string {
	if len(data) == 0 || len(data) > maxSyntaxCheckFileBytes {
		return ""
	}
	ext := strings.ToLower(filepath.Ext(rel))
	switch ext {
	case ".go":
		fset := token.NewFileSet()
		_, err := parser.ParseFile(fset, rel, data, parser.SkipObjectResolution)
		if err == nil {
			return ""
		}
		msg := strings.TrimSpace(err.Error())
		if nl := strings.IndexByte(msg, '\n'); nl >= 0 {
			msg = msg[:nl]
		}
		if len(msg) > 180 {
			msg = trimUTF8Prefix(msg, 177) + "..."
		}
		lower := strings.ToLower(msg)
		if strings.Contains(lower, "string literal not terminated") || strings.Contains(lower, "newline in string") || strings.Contains(lower, "illegal character") {
			msg += " (hint: in JS template literals, escape \\n as \\\\n or use String.raw)"
		}
		return msg
	case ".json":
		if json.Valid(data) {
			return ""
		}
		var sink any
		if err := json.Unmarshal(data, &sink); err != nil {
			msg := strings.TrimSpace(err.Error())
			if len(msg) > 160 {
				msg = trimUTF8Prefix(msg, 157) + "..."
			}
			return fmt.Sprintf("%s: invalid JSON: %s", rel, msg)
		}
		return fmt.Sprintf("%s: invalid JSON", rel)
	default:
		return ""
	}
}

type syntaxCandidate struct {
	rel  string
	data []byte
}

func checkEditedFilesSyntaxParallel(candidates []syntaxCandidate) []string {
	if len(candidates) == 0 {
		return nil
	}
	workers := min(runtime.GOMAXPROCS(0), len(candidates), 8)
	if len(candidates) == 1 || workers <= 1 {
		var warnings []string
		for _, c := range candidates {
			if warn := checkEditedFileSyntax(c.rel, c.data); warn != "" {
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
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(candidates) {
					return
				}
				c := candidates[idx]
				results[idx] = checkEditedFileSyntax(c.rel, c.data)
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
